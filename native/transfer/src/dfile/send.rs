use super::wire::*;
use anyhow::{bail, ensure, Result};
use hshare_common::File;
use socket2::SockRef;
use std::{
    collections::VecDeque,
    fs,
    io::{self, Read, Seek, SeekFrom},
    net::{IpAddr, SocketAddr, UdpSocket},
    thread,
    time::{Duration, Instant},
};

const WINDOW_BLOCKS: usize = 4096; // ~5.97 MiB sequential read & retry window
const INITIAL_RATE_BPS: f64 = 72.0 * 1024.0 * 1024.0;
const MIN_RATE_BPS: f64 = 4.0 * 1024.0 * 1024.0;
const MAX_RATE_BPS: f64 = 300.0 * 1024.0 * 1024.0;
const BURST_BYTES: f64 = 128.0 * 1024.0;
const PROGRESS_INTERVAL: Duration = Duration::from_millis(50);

fn last(size: u64, stride: usize) -> u32 {
    (size.saturating_sub(1) / stride as u64) as u32
}

/// Temporarily raises Windows timer resolution to 1 ms while a UDP transfer is
/// active so short pacer waits do not hit the default 15.6 ms timer cliff.
struct HighResTimer;

impl HighResTimer {
    fn acquire() -> Option<Self> {
        #[cfg(windows)]
        {
            #[link(name = "winmm")]
            extern "system" {
                fn timeBeginPeriod(u_period: u32) -> u32;
            }
            if unsafe { timeBeginPeriod(1) } != 0 {
                return None;
            }
        }
        Some(Self)
    }
}

impl Drop for HighResTimer {
    fn drop(&mut self) {
        #[cfg(windows)]
        {
            #[link(name = "winmm")]
            extern "system" {
                fn timeEndPeriod(u_period: u32) -> u32;
            }
            unsafe {
                timeEndPeriod(1);
            }
        }
    }
}

/// Adaptive token-bucket rate controller (inspired by nstackx_dfile PIDCC).
/// Avoids fixed per-packet sleeps and reacts smoothly to RETRY bursts and
/// socket backpressure.
struct Pacer {
    rate_bps: f64,
    tokens: f64,
    last_refill: Instant,
    last_increase: Instant,
    last_decrease: Instant,
}

impl Pacer {
    fn new() -> Self {
        let now = Instant::now();
        Self {
            rate_bps: INITIAL_RATE_BPS,
            tokens: BURST_BYTES,
            last_refill: now,
            last_increase: now,
            last_decrease: now - Duration::from_secs(1),
        }
    }

    fn refill(&mut self, now: Instant) {
        let dt = now
            .saturating_duration_since(self.last_refill)
            .as_secs_f64();
        if dt > 0.0 {
            self.tokens = (self.tokens + dt * self.rate_bps).min(BURST_BYTES);
            self.last_refill = now;
        }
    }

    fn on_sent(&mut self, bytes: usize) -> Option<Duration> {
        self.tokens -= bytes as f64;
        if self.tokens >= 0.0 {
            let now = Instant::now();
            if now.saturating_duration_since(self.last_increase) >= Duration::from_millis(120) {
                self.rate_bps = (self.rate_bps * 1.08 + 2.0 * 1024.0 * 1024.0).min(MAX_RATE_BPS);
                self.last_increase = now;
            }
            return None;
        }
        let now = Instant::now();
        self.refill(now);
        if self.tokens >= 0.0 {
            return None;
        }
        let secs = (-self.tokens) / self.rate_bps;
        if secs >= 0.001 {
            Some(Duration::from_secs_f64(secs.min(0.015)))
        } else {
            None
        }
    }

    fn on_retry(&mut self, count: usize) {
        let now = Instant::now();
        if now.saturating_duration_since(self.last_decrease) < Duration::from_millis(35) {
            return;
        }
        let factor = if count >= 64 {
            0.62
        } else if count >= 16 {
            0.75
        } else {
            0.86
        };
        self.rate_bps = (self.rate_bps * factor).max(MIN_RATE_BPS);
        self.tokens = self.tokens.min(BURST_BYTES * 0.5);
        self.last_decrease = now;
        self.last_increase = now;
    }

    fn on_would_block(&mut self) {
        let now = Instant::now();
        if now.saturating_duration_since(self.last_decrease) >= Duration::from_millis(25) {
            self.rate_bps = (self.rate_bps * 0.88).max(MIN_RATE_BPS);
            self.last_decrease = now;
            self.last_increase = now;
        }
    }
}

/// Streams files with a 4096-block (~6 MiB) sliding window and an auxiliary
/// retry file handle so out-of-order retransmissions for earlier files do not
/// evict the sequential streaming window.
struct Sender<'a> {
    socket: UdpSocket,
    session: u16,
    files: &'a [File],
    current: Option<(usize, fs::File)>,
    retry_file: Option<(usize, fs::File)>,
    window: Vec<u8>,
    base: u64,
    tx_buf: [u8; 1472],
    rx_buf: [u8; 4096],
    pacer: Pacer,
    stride: usize,
}

impl Sender<'_> {
    fn exchange(
        &mut self,
        kind: u8,
        payload: &[u8],
        expected: u8,
        control: &mut impl FnMut() -> Result<()>,
    ) -> Result<()> {
        let session = if kind == LIST { self.session } else { 0 };
        let frame = packet(kind, session, payload);
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            control()?;
            self.socket.send(&frame)?;
            let until = deadline.min(Instant::now() + Duration::from_millis(400));
            while Instant::now() < until {
                control()?;
                self.socket.set_read_timeout(Some(
                    until
                        .saturating_duration_since(Instant::now())
                        .clamp(Duration::from_millis(1), Duration::from_millis(50)),
                ))?;
                match self.socket.recv(&mut self.rx_buf) {
                    Ok(n) => {
                        if let Ok(p) = decode(&self.rx_buf[..n]) {
                            if p.kind == expected && (session == 0 || p.session == session) {
                                if p.kind == SETTING && p.payload.len() >= 2 {
                                    let mtu = u16::from_be_bytes([p.payload[0], p.payload[1]]);
                                    self.stride = negotiated_stride(mtu)?;
                                }
                                return Ok(());
                            }
                        }
                    }
                    Err(e) if timeout(&e) => continue,
                    Err(e) => return Err(e.into()),
                }
            }
        }
        bail!("DFile timeout waiting for response {expected}")
    }

    fn send_datagram(&mut self, len: usize) -> Result<()> {
        let mut attempts = 0u32;
        loop {
            match self.socket.send(&self.tx_buf[..len]) {
                Ok(_) => return Ok(()),
                Err(e) if e.kind() == io::ErrorKind::WouldBlock && attempts < 20 => {
                    attempts += 1;
                    self.pacer.on_would_block();
                    thread::sleep(Duration::from_millis(1));
                }
                Err(e) => return Err(e.into()),
            }
        }
    }

    fn block(&mut self, index: usize, seq: u32, is_retry: bool) -> Result<usize> {
        let spec = &self.files[index];
        let start = seq as u64 * self.stride as u64;
        let len = (spec.size - start).min(self.stride as u64) as usize;
        let mut flags = if seq == last(spec.size, self.stride) {
            3
        } else {
            u8::from(seq != 0)
        };
        if is_retry {
            flags |= 0x04;
        }
        self.tx_buf[..4].copy_from_slice(&[DATA, flags, 0, 0]);
        self.tx_buf[4..6].copy_from_slice(&self.session.to_be_bytes());
        self.tx_buf[6..8].copy_from_slice(&((6 + len) as u16).to_be_bytes());
        self.tx_buf[8..10].copy_from_slice(&((index + 1) as u16).to_be_bytes());
        self.tx_buf[10..14].copy_from_slice(&seq.to_be_bytes());

        if let Some(bytes) = &spec.inline {
            self.tx_buf[14..14 + len].copy_from_slice(&bytes[start as usize..start as usize + len]);
        } else {
            let in_window = self.current.as_ref().is_some_and(|(idx, _)| *idx == index)
                && self.base <= start
                && start + len as u64 <= self.base + self.window.len() as u64;
            if in_window {
                let off = (start - self.base) as usize;
                self.tx_buf[14..14 + len].copy_from_slice(&self.window[off..off + len]);
            } else if is_retry {
                // Preserve the active streaming file's 6 MiB window while servicing
                // any out-of-window retransmission.
                if self
                    .retry_file
                    .as_ref()
                    .is_none_or(|(idx, _)| *idx != index)
                {
                    self.retry_file = Some((index, fs::File::open(&spec.path)?));
                }
                let (_, f) = self.retry_file.as_mut().unwrap();
                f.seek(SeekFrom::Start(start))?;
                f.read_exact(&mut self.tx_buf[14..14 + len])?;
            } else {
                if self.current.as_ref().is_none_or(|(idx, _)| *idx != index) {
                    self.current = Some((index, fs::File::open(&spec.path)?));
                    self.base = 0;
                    self.window.clear();
                }
                let (_, f) = self.current.as_mut().unwrap();
                if self.base + self.window.len() as u64 != start {
                    f.seek(SeekFrom::Start(start))?;
                }
                let chunk = (spec.size - start).min((WINDOW_BLOCKS * self.stride) as u64) as usize;
                self.window.resize(chunk, 0);
                f.read_exact(&mut self.window)?;
                self.base = start;
                self.tx_buf[14..14 + len].copy_from_slice(&self.window[..len]);
            }
        }

        self.send_datagram(14 + len)?;
        Ok(len)
    }

    fn handle_incoming(
        &mut self,
        n: usize,
        complete: &mut [bool],
        retries: &mut VecDeque<(usize, u32)>,
    ) -> bool {
        let Ok(p) = decode(&self.rx_buf[..n]) else {
            return false;
        };
        if p.session != self.session {
            return false;
        }
        match p.kind {
            RETRY if p.payload.len() >= 6 => {
                let mut added = 0usize;
                for b in p.payload[6..].as_chunks::<6>().0 {
                    let fid = usize::from(u16::from_be_bytes([b[0], b[1]]));
                    let seq = u32::from_be_bytes([b[2], b[3], b[4], b[5]]);
                    if fid > 0
                        && fid <= self.files.len()
                        && !complete[fid - 1]
                        && seq <= last(self.files[fid - 1].size, self.stride)
                    {
                        if retries.len() < 4096 {
                            retries.push_back((fid - 1, seq));
                        }
                        added += 1;
                    }
                }
                if added > 0 {
                    self.pacer.on_retry(added);
                }
                added > 0
            }
            DONE if p.payload.len().is_multiple_of(2) => {
                let mut progress = false;
                for b in p.payload.as_chunks::<2>().0 {
                    let id = usize::from(u16::from_be_bytes(*b));
                    if id > 0 && id <= complete.len() && !complete[id - 1] {
                        complete[id - 1] = true;
                        progress = true;
                    }
                }
                if p.payload.is_empty() {
                    complete.fill(true);
                    progress = true;
                }
                progress
            }
            _ => false,
        }
    }

    fn poll_nonblocking(&mut self, complete: &mut [bool], retries: &mut VecDeque<(usize, u32)>) {
        for _ in 0..32 {
            match self.socket.recv(&mut self.rx_buf) {
                Ok(n) => {
                    self.handle_incoming(n, complete, retries);
                }
                Err(e) if timeout(&e) || e.kind() == io::ErrorKind::ConnectionReset => break,
                Err(_) => break,
            }
        }
    }

    fn drain_retries(
        &mut self,
        complete: &mut [bool],
        retries: &mut VecDeque<(usize, u32)>,
        control: &mut impl FnMut() -> Result<()>,
    ) -> Result<()> {
        let mut sent_in_burst = 0usize;
        while let Some((idx, seq)) = retries.pop_front() {
            control()?;
            if complete[idx] {
                continue;
            }
            let bytes = self.block(idx, seq, true)?;
            sent_in_burst += 1;
            if let Some(wait) = self.pacer.on_sent(bytes + 14) {
                thread::sleep(wait);
            }
            if sent_in_burst.is_multiple_of(32) {
                self.poll_nonblocking(complete, retries);
            }
        }
        Ok(())
    }

    fn finish(
        &mut self,
        complete: &mut [bool],
        retries: &mut VecDeque<(usize, u32)>,
        control: &mut impl FnMut() -> Result<()>,
    ) -> Result<()> {
        self.drain_retries(complete, retries, control)?;
        self.socket.set_nonblocking(false)?;
        let mut deadline = Instant::now() + Duration::from_secs(15);
        let mut last_probe = Instant::now();
        self.socket
            .set_read_timeout(Some(Duration::from_millis(80)))?;
        while !complete.iter().all(|v| *v) {
            ensure!(
                Instant::now() < deadline,
                "DFile timeout waiting for transfer completion"
            );
            control()?;
            match self.socket.recv(&mut self.rx_buf) {
                Ok(n) => {
                    if self.handle_incoming(n, complete, retries) {
                        deadline = Instant::now() + Duration::from_secs(15);
                    }
                    if !retries.is_empty() {
                        self.socket.set_nonblocking(true)?;
                        let res = self.drain_retries(complete, retries, control);
                        self.socket.set_nonblocking(false)?;
                        self.socket
                            .set_read_timeout(Some(Duration::from_millis(80)))?;
                        res?;
                        deadline = Instant::now() + Duration::from_secs(15);
                    }
                }
                Err(e) if timeout(&e) => {
                    if last_probe.elapsed() >= Duration::from_millis(300) {
                        // The last block or the final acknowledgement may have vanished.
                        for (i, done) in complete.iter().enumerate() {
                            if !done {
                                self.block(i, last(self.files[i].size, self.stride), true)?;
                            }
                        }
                        last_probe = Instant::now();
                    }
                }
                Err(e) => return Err(e.into()),
            }
        }
        let ack = packet(FINISH, self.session, &[]);
        self.socket.send(&ack)?;
        for _ in 0..2 {
            thread::sleep(Duration::from_millis(2));
            let _ = self.socket.send(&ack);
        }
        Ok(())
    }
}

pub(super) fn timeout(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
    )
}

pub(crate) enum Event {
    Poll,
    BatchFinished,
}

// One LIST fits one datagram. Validate all names before sending the first batch.
fn batches(files: &[File], mtu: usize) -> Result<Vec<&[File]>> {
    let mut result = Vec::new();
    let mut start = 0;
    let mut used = 10; // datagram header + file count
    for (i, file) in files.iter().enumerate() {
        let len = 12 + file.name.len();
        ensure!(
            !file.name.is_empty() && len + 10 <= mtu,
            "DFile name empty or too long for MTU: {}",
            file.name
        );
        if used + len > mtu {
            result.push(&files[start..i]);
            start = i;
            used = 10;
        }
        used += len;
    }
    result.push(&files[start..]);
    Ok(result)
}

pub(crate) fn send(
    local: IpAddr,
    remote: SocketAddr,
    files: &[File],
    mut event: impl FnMut(Event) -> Result<()>,
    mut progress: impl FnMut(u64, u64),
) -> Result<()> {
    ensure!((1..=10_000).contains(&files.len()), "invalid DFile count");
    for spec in files {
        let size = if let Some(data) = &spec.inline {
            data.len() as u64
        } else {
            let meta = fs::metadata(&spec.path)?;
            ensure!(meta.is_file(), "invalid file: {}", spec.name);
            meta.len()
        };
        ensure!(
            size == spec.size && spec.size <= MAX_FILE_SIZE,
            "invalid file size: {}",
            spec.name
        );
    }
    let _timer = HighResTimer::acquire();
    let socket = UdpSocket::bind((local, 0))?;
    socket.connect(remote)?;
    let _ = SockRef::from(&socket).set_send_buffer_size(8 << 20);
    let _ = SockRef::from(&socket).set_recv_buffer_size(4 << 20);
    let mut sender = Sender {
        socket,
        session: 1,
        files,
        current: None,
        retry_file: None,
        base: 0,
        window: Vec::new(),
        stride: BLOCK,
        tx_buf: [0u8; 1472],
        rx_buf: [0u8; 4096],
        pacer: Pacer::new(),
    };
    sender.exchange(SETTING, &setting(1472), SETTING, &mut || event(Event::Poll))?;
    let batches = batches(files, sender.stride + 14)?;
    let total = files.iter().map(|f| f.size).sum();
    let (mut sent, mut packets) = (0u64, 0u64);
    let mut last_progress = Instant::now() - PROGRESS_INTERVAL;

    for (index, &files) in batches.iter().enumerate() {
        let final_batch = index + 1 == batches.len();
        sender.session = (index + 1) as u16;
        sender.files = files;
        sender.current = None;
        sender.retry_file = None;
        sender.base = 0;
        sender.window.clear();
        let entries = files
            .iter()
            .enumerate()
            .map(|(i, spec)| Entry {
                id: (i + 1) as u16,
                size: spec.size,
                name: spec.name.clone(),
            })
            .collect::<Vec<_>>();
        let mut control = || event(Event::Poll);
        sender.exchange(LIST, &list(&entries)?, ACK, &mut control)?;
        let mut complete = vec![false; files.len()];
        let mut retries = VecDeque::new();
        sender.socket.set_nonblocking(true)?;
        for (i, f) in files.iter().enumerate() {
            let end = last(f.size, sender.stride);
            for seq in 0..=end {
                if packets % 32 == 0 {
                    control()?;
                }
                let n = sender.block(i, seq, false)?;
                sent += n as u64;
                packets += 1;

                if last_progress.elapsed() >= PROGRESS_INTERVAL
                    || (final_batch && i + 1 == files.len() && seq == end)
                {
                    progress(sent, total);
                    last_progress = Instant::now();
                }

                if packets % 32 == 0 || seq == end {
                    sender.poll_nonblocking(&mut complete, &mut retries);
                    if !retries.is_empty() {
                        sender.drain_retries(&mut complete, &mut retries, &mut control)?;
                    }
                }

                if let Some(wait) = sender.pacer.on_sent(n + 14) {
                    sender.poll_nonblocking(&mut complete, &mut retries);
                    if !retries.is_empty() {
                        sender.drain_retries(&mut complete, &mut retries, &mut control)?;
                    } else {
                        thread::sleep(wait);
                    }
                }
            }
        }
        sender.finish(&mut complete, &mut retries, &mut control)?;
        if !final_batch {
            event(Event::BatchFinished)?;
        }
    }
    Ok(())
}
