use super::wire::*;
use anyhow::{bail, ensure, Result};
use hshare_common::File;
use socket2::SockRef;
use std::{
    fs,
    io::{self, Read, Seek, SeekFrom},
    net::{IpAddr, SocketAddr, UdpSocket},
    thread,
    time::{Duration, Instant},
};

fn last(size: u64) -> u32 {
    (size.saturating_sub(1) / BLOCK as u64) as u32
}

/// Only one open input and one 256-block sliding window, also during retries.
struct Sender<'a> {
    socket: UdpSocket,
    files: &'a [File],
    current: Option<(usize, fs::File)>,
    window: Vec<u8>,
    base: u64,
}

impl Sender<'_> {
    fn exchange(&self, kind: u8, payload: &[u8], expected: u8) -> Result<()> {
        let session = u16::from(kind == LIST);
        let frame = packet(kind, session, payload);
        let deadline = Instant::now() + Duration::from_secs(5);
        let mut buf = [0; 4096];
        while Instant::now() < deadline {
            self.socket.send(&frame)?;
            let until = deadline.min(Instant::now() + Duration::from_millis(400));
            while Instant::now() < until {
                self.socket.set_read_timeout(Some(
                    until
                        .saturating_duration_since(Instant::now())
                        .max(Duration::from_millis(1)),
                ))?;
                match self.socket.recv(&mut buf) {
                    Ok(n) => {
                        if let Ok(p) = decode(&buf[..n]) {
                            if p.kind == expected && (session == 0 || p.session == session) {
                                return Ok(());
                            }
                        }
                    }
                    Err(e) if timeout(&e) => break,
                    Err(e) => return Err(e.into()),
                }
            }
        }
        bail!("DFile timeout waiting for response {expected}")
    }

    fn block(&mut self, index: usize, seq: u32) -> Result<usize> {
        let spec = &self.files[index];
        let start = seq as u64 * BLOCK as u64;
        let len = (spec.size - start).min(BLOCK as u64) as usize;
        let data = if let Some(bytes) = &spec.inline {
            &bytes[start as usize..start as usize + len]
        } else {
            if self.current.as_ref().is_none_or(|(idx, _)| *idx != index) {
                self.current = Some((index, fs::File::open(&spec.path)?));
                self.base = 0;
                self.window.clear();
            }
            if self.base > start || start + len as u64 > self.base + self.window.len() as u64 {
                let (_, f) = self.current.as_mut().unwrap();
                if self.base + self.window.len() as u64 != start {
                    f.seek(SeekFrom::Start(start))?;
                }
                self.window
                    .resize((spec.size - start).min((256 * BLOCK) as u64) as usize, 0);
                f.read_exact(&mut self.window)?;
                self.base = start;
            }
            let off = (start - self.base) as usize;
            &self.window[off..off + len]
        };
        let flags = if seq == last(spec.size) {
            3
        } else {
            u8::from(seq != 0)
        };
        let mut buf = [0u8; 1472];
        buf[..6].copy_from_slice(&[DATA, flags, 0, 0, 0, 1]);
        buf[6..8].copy_from_slice(&((6 + len) as u16).to_be_bytes());
        buf[8..10].copy_from_slice(&((index + 1) as u16).to_be_bytes());
        buf[10..14].copy_from_slice(&seq.to_be_bytes());
        buf[14..14 + len].copy_from_slice(data);
        self.socket.send(&buf[..14 + len])?;
        Ok(len)
    }

    fn finish(&mut self) -> Result<()> {
        let mut buf = [0; 4096];
        let mut complete = vec![false; self.files.len()];
        let mut deadline = Instant::now() + Duration::from_secs(15);
        self.socket
            .set_read_timeout(Some(Duration::from_millis(350)))?;
        while Instant::now() < deadline {
            let n = match self.socket.recv(&mut buf) {
                Ok(n) => n,
                Err(e) if timeout(&e) => {
                    // The last block or the final acknowledgement may have vanished.
                    for (i, done) in complete.iter().enumerate() {
                        if !done {
                            self.block(i, last(self.files[i].size))?;
                        }
                    }
                    continue;
                }
                Err(e) => return Err(e.into()),
            };
            let Ok(p) = decode(&buf[..n]) else { continue };
            if p.session != 1 {
                continue;
            }
            match p.kind {
                RETRY if p.payload.len() >= 6 => {
                    for (i, b) in p.payload[6..].as_chunks::<6>().0.iter().enumerate() {
                        let fid = usize::from(u16::from_be_bytes([b[0], b[1]]));
                        let seq = u32::from_be_bytes(b[2..].try_into()?);
                        if fid > 0
                            && fid <= self.files.len()
                            && seq <= last(self.files[fid - 1].size)
                        {
                            self.block(fid - 1, seq)?;
                            deadline = Instant::now() + Duration::from_secs(15);
                            if i % 32 == 31 {
                                thread::sleep(Duration::from_micros(200));
                            }
                        }
                    }
                }
                DONE => {
                    for b in p.payload.as_chunks::<2>().0 {
                        let id = usize::from(u16::from_be_bytes(*b));
                        if id > 0 && id <= complete.len() && !complete[id - 1] {
                            complete[id - 1] = true;
                            deadline = Instant::now() + Duration::from_secs(15);
                        }
                    }
                    if p.payload.is_empty() || complete.iter().all(|v| *v) {
                        for i in 0..3 {
                            if i > 0 {
                                thread::sleep(Duration::from_millis(2));
                            }
                            self.socket.send(&packet(FINISH, 1, &[]))?;
                        }
                        return Ok(());
                    }
                }
                _ => (),
            }
        }
        bail!("DFile timeout waiting for transfer completion")
    }
}

pub(super) fn timeout(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
    )
}

pub(crate) fn send(
    local: IpAddr,
    remote: SocketAddr,
    files: &[File],
    mut progress: impl FnMut(u64, u64),
) -> Result<()> {
    ensure!((1..=1024).contains(&files.len()), "invalid DFile count");
    let mut entries = Vec::new();
    for (i, spec) in files.iter().enumerate() {
        let size = if let Some(data) = &spec.inline {
            data.len() as u64
        } else {
            let meta = fs::metadata(&spec.path)?;
            ensure!(meta.is_file(), "invalid file: {}", spec.name);
            meta.len()
        };
        ensure!(
            size == spec.size && spec.size <= (1u64 << 32) * BLOCK as u64,
            "invalid file size: {}",
            spec.name
        );
        entries.push(Entry {
            id: (i + 1) as u16,
            size: spec.size,
            name: spec.name.clone(),
        });
    }
    let header = list(&entries)?;
    let socket = UdpSocket::bind((local, 0))?;
    socket.connect(remote)?;
    let _ = SockRef::from(&socket).set_send_buffer_size(4 << 20);
    let _ = SockRef::from(&socket).set_recv_buffer_size(2 << 20);
    let mut sender = Sender {
        socket,
        files,
        current: None,
        base: 0,
        window: Vec::with_capacity(256 * BLOCK),
    };
    sender.exchange(SETTING, &setting(1472), SETTING)?;
    sender.exchange(LIST, &header, ACK)?;
    let total = files.iter().map(|f| f.size).sum();
    let (mut sent, mut packets) = (0u64, 0u64);
    for (i, f) in files.iter().enumerate() {
        let end = last(f.size);
        for seq in 0..=end {
            sent += sender.block(i, seq)? as u64;
            packets += 1;
            if packets % 16 == 0 || seq == end {
                progress(sent, total);
            }
            if packets % 32 == 0 {
                thread::sleep(Duration::from_micros(200));
            }
        }
    }
    sender.finish()
}
