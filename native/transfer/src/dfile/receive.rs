use super::{send::timeout, wire::*, Permit, Routes};
use crate::storage;
use anyhow::{ensure, Result};
use byteorder::{BigEndian as BE, ReadBytesExt};
use hshare_common::Host;
use std::{
    collections::{BTreeMap, HashMap},
    io::{self, Seek, SeekFrom, Write},
    net::{SocketAddr, UdpSocket},
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
    time::{Duration, Instant},
};
use tempfile::NamedTempFile;

const WRITE_BUF_CAP: usize = 512 << 10;
const REORDER_LIMIT: usize = 256;
const MAX_SEQ: usize = (MAX_FILE_SIZE / (MIN_MTU as u64 - 14)) as usize + 1;
const RESPOND_INTERVAL: Duration = Duration::from_millis(500);

#[derive(Default)]
struct BitSet {
    words: Vec<u64>,
}

impl BitSet {
    #[inline]
    fn get(&self, idx: usize) -> bool {
        self.words
            .get(idx >> 6)
            .is_some_and(|w| (w >> (idx & 63)) & 1 != 0)
    }

    #[inline]
    fn set(&mut self, idx: usize) {
        let word = idx >> 6;
        if word >= self.words.len() {
            self.words.resize(word + 1, 0);
        }
        self.words[word] |= 1u64 << (idx & 63);
    }

    fn advance_prefix(&self, prefix: &mut usize) {
        loop {
            let word_idx = *prefix >> 6;
            let Some(&word) = self.words.get(word_idx) else {
                break;
            };
            let bit = *prefix & 63;
            let shifted = word >> bit;
            let ones = shifted.trailing_ones() as usize;
            *prefix += ones;
            if bit + ones < 64 {
                break;
            }
        }
    }

    fn clear(&mut self) {
        self.words = Vec::new();
    }
}

enum BlockOutcome {
    Duplicate,
    Progress(usize),
    Completed,
}

struct Incoming {
    entry: Entry,
    file: Option<NamedTempFile>,
    stride: Option<usize>,
    filled: BitSet,
    prefix: usize,
    bytes: u64,
    cursor: u64,
    write_buf: Vec<u8>,
    write_start: u64,
    pending: BTreeMap<usize, Vec<u8>>,
    saved: bool,
}

impl Incoming {
    fn new(entry: Entry) -> Self {
        Self {
            entry,
            file: None,
            stride: None,
            filled: BitSet::default(),
            prefix: 0,
            bytes: 0,
            cursor: 0,
            write_buf: Vec::new(),
            write_start: 0,
            pending: BTreeMap::new(),
            saved: false,
        }
    }

    fn ensure_file(&mut self, dir: &Path) -> Result<()> {
        if self.file.is_none() {
            self.file = Some(storage::partial(dir)?);
            self.cursor = 0;
        }
        Ok(())
    }

    fn flush_write_buf(&mut self) -> Result<()> {
        if self.write_buf.is_empty() {
            return Ok(());
        }
        let file = self.file.as_mut().unwrap();
        if self.cursor != self.write_start {
            file.seek(SeekFrom::Start(self.write_start))?;
        }
        file.write_all(&self.write_buf)?;
        self.cursor = self.write_start + self.write_buf.len() as u64;
        self.write_buf.clear();
        Ok(())
    }

    fn write_contiguous(&mut self, offset: u64, data: &[u8]) -> Result<()> {
        if self.write_buf.is_empty() {
            self.write_start = offset;
            self.write_buf.extend_from_slice(data);
        } else if self.write_start + self.write_buf.len() as u64 == offset {
            self.write_buf.extend_from_slice(data);
        } else {
            self.flush_write_buf()?;
            self.write_start = offset;
            self.write_buf.extend_from_slice(data);
        }
        if self.write_buf.len() >= WRITE_BUF_CAP {
            self.flush_write_buf()?;
        }
        Ok(())
    }

    // A phone can negotiate smaller blocks. If END arrives first, infer the
    // stride from the declared total and its last sequence number.
    fn block(&mut self, dir: &Path, seq: usize, last: bool, data: &[u8]) -> Result<BlockOutcome> {
        if self.saved || self.filled.get(seq) {
            return Ok(BlockOutcome::Duplicate);
        }
        let size = self.entry.size;
        ensure!(
            data.len() <= BLOCK && data.len() as u64 <= size,
            "oversized DFile block"
        );
        let stride = if let Some(stride) = self.stride {
            stride
        } else if last && seq > 0 {
            ((size - data.len() as u64) / seq as u64) as usize
        } else {
            data.len().max(1)
        };
        ensure!(
            stride > 0 && stride <= BLOCK && seq <= MAX_SEQ,
            "invalid DFile sequence or stride"
        );
        let offset = seq as u64 * stride as u64;
        ensure!(
            (offset < size || size == 0 && seq == 0)
                && data.len() as u64 == (size - offset).min(stride as u64)
                && (!last || offset + data.len() as u64 == size),
            "DFile data outside declared size"
        );
        self.ensure_file(dir)?;
        self.stride = Some(stride);
        self.filled.set(seq);
        self.bytes += data.len() as u64;

        if seq == self.prefix {
            self.write_contiguous(offset, data)?;
            self.filled.advance_prefix(&mut self.prefix);
            // Prefix tracks received blocks, not the disk cursor. A buffer
            // flush or a block written directly must not strand queued data.
            while let Some((&next, _)) = self.pending.first_key_value() {
                if next >= self.prefix {
                    break;
                }
                let (_, chunk) = self.pending.pop_first().unwrap();
                self.write_contiguous(next as u64 * stride as u64, &chunk)?;
            }
        } else if self.pending.len() < REORDER_LIMIT {
            self.pending.insert(seq, data.to_vec());
        } else {
            self.flush_write_buf()?;
            let file = self.file.as_mut().unwrap();
            if self.cursor != offset {
                file.seek(SeekFrom::Start(offset))?;
            }
            file.write_all(data)?;
            self.cursor = offset + data.len() as u64;
        }

        if self.bytes == size && self.prefix == size.max(1).div_ceil(stride as u64) as usize {
            debug_assert!(self.pending.is_empty());
            self.flush_write_buf()?;
            let tmp = self.file.take().unwrap();
            storage::commit(tmp, &storage::safe_name(&self.entry.name, true))?;
            self.saved = true;
            self.filled.clear();
            self.write_buf = Vec::new();
            return Ok(BlockOutcome::Completed);
        }
        Ok(BlockOutcome::Progress(data.len()))
    }

    fn holes(&self, missing: &mut Vec<[u8; 6]>) {
        if self.saved {
            return;
        }
        let blocks = self
            .entry
            .size
            .max(1)
            .div_ceil(self.stride.unwrap_or(BLOCK) as u64);
        for seq in self.prefix..blocks as usize {
            if missing.len() == 400 {
                return;
            }
            if self.filled.get(seq) {
                continue;
            }
            let mut entry = [0; 6];
            entry[..2].copy_from_slice(&self.entry.id.to_be_bytes());
            entry[2..].copy_from_slice(&(seq as u32).to_be_bytes());
            missing.push(entry);
        }
    }
}

struct Batch {
    addr: SocketAddr,
    session: u16,
    permit: Arc<Permit>,
    files: Vec<Incoming>,
    ids: Vec<u8>,
    dir: PathBuf,
    last_data: Instant,
    last_retry: Instant,
    last_respond: Instant,
    started: bool,
    reacked: bool,
    done: bool,
    repeats: u8,
}

impl Batch {
    fn reply(&self, socket: &UdpSocket, kind: u8, payload: &[u8]) {
        let _ = socket.send_to(&packet(kind, self.session, payload), self.addr);
    }

    fn maybe_respond(&mut self, socket: &UdpSocket) {
        if self.last_respond.elapsed() >= RESPOND_INTERVAL {
            let _ = socket.send_to(&packet(RESPOND, 0, &PRESSURE), self.addr);
            self.last_respond = Instant::now();
        }
    }

    fn finish(&mut self, socket: &UdpSocket) {
        self.reply(socket, RETRY, &[0; 6]);
        self.reply(socket, DONE, &self.ids);
        self.done = true;
        self.last_retry = Instant::now();
    }

    fn retry(&mut self, socket: &UdpSocket, through: usize) {
        let mut missing = Vec::new();
        let mut earlier_done = true;
        for file in self.files.iter().take(through + 1) {
            if file.saved {
                continue;
            }
            if earlier_done || file.stride.is_some() {
                file.holes(&mut missing);
            }
            earlier_done = false;
            if missing.len() == 400 {
                break;
            }
        }
        for chunk in missing.chunks(200) {
            let mut payload = Vec::with_capacity(6 + chunk.len() * 6);
            payload.extend_from_slice(&200u16.to_be_bytes());
            payload.extend_from_slice(&(chunk.len() as u32).to_be_bytes());
            for entry in chunk {
                payload.extend_from_slice(entry);
            }
            self.reply(socket, RETRY, &payload);
        }
        self.last_retry = Instant::now();
    }

    fn tick(&mut self, socket: &UdpSocket) -> bool {
        if !self.permit.active.load(Ordering::Acquire) {
            return false;
        }
        if self.done {
            if self.repeats < 5 && self.last_retry.elapsed() >= Duration::from_millis(350) {
                self.finish(socket);
                self.repeats += 1;
            }
            return self.last_retry.elapsed() < Duration::from_secs(15);
        }
        let idle = self.last_data.elapsed();
        if idle >= Duration::from_secs(30) {
            return false;
        }
        if !self.started && !self.reacked && idle >= Duration::from_millis(300) {
            self.reply(socket, ACK, &self.ids);
            self.reacked = true;
        } else if self.started {
            self.maybe_respond(socket);
            if idle >= Duration::from_millis(120)
                && self.last_retry.elapsed() >= Duration::from_millis(120)
            {
                self.retry(socket, self.files.len());
            }
        }
        true
    }

    fn data(&mut self, socket: &UdpSocket, p: Packet<'_>) -> Result<()> {
        let mut b = p.payload;
        let id = b.read_u16::<BE>()?;
        let seq = b.read_u32::<BE>()? as usize;
        if self.done {
            if self.last_retry.elapsed() >= Duration::from_millis(200) {
                self.finish(socket);
            }
            return Ok(());
        }
        let idx = if self.files.len() == 1 {
            0
        } else {
            self.files
                .iter()
                .position(|f| f.entry.id == id)
                .ok_or_else(|| anyhow::anyhow!("unknown DFile ID"))?
        };
        self.last_data = Instant::now();
        self.started = true;
        let last = p.flags & 2 != 0;
        let file = &mut self.files[idx];
        match file.block(&self.dir, seq, last, b)? {
            BlockOutcome::Completed => {
                self.permit.delivered(&file.entry, b.len() as u64);
                if self.files.iter().all(|f| f.saved) {
                    self.finish(socket);
                }
            }
            BlockOutcome::Progress(len) => {
                self.permit.progress(len as u64);
                self.maybe_respond(socket);
                if last && self.last_retry.elapsed() >= Duration::from_millis(40) {
                    self.retry(socket, idx);
                }
            }
            BlockOutcome::Duplicate => {
                if last && !file.saved && self.last_retry.elapsed() >= Duration::from_millis(40) {
                    self.retry(socket, idx);
                }
            }
        }
        Ok(())
    }
}

pub(super) fn run(socket: UdpSocket, routes: Routes, host: Host, stop: Arc<AtomicBool>) {
    let mut batches: HashMap<(SocketAddr, u16), Batch> = HashMap::new();
    let mut last = Instant::now();
    let mut buf = vec![0; 65536];
    while !stop.load(Ordering::Acquire) {
        if last.elapsed() >= Duration::from_millis(55) {
            batches.retain(|_, b| b.tick(&socket));
            last = Instant::now();
        }
        let (n, addr) = match socket.recv_from(&mut buf) {
            Ok(rx) => rx,
            Err(e) if timeout(&e) || e.kind() == io::ErrorKind::ConnectionReset => continue,
            Err(_) => break,
        };
        let Ok(p) = decode(&buf[..n]) else { continue };
        let key = (addr, p.session);
        match p.kind {
            SETTING => {
                let mtu = match (&p.payload[..]).read_u16::<BE>() {
                    Ok(m) if m >= MIN_MTU => m.min(1472),
                    _ => 1472,
                };
                let _ = socket.send_to(&packet(RESPOND, 0, &PRESSURE), addr);
                let _ = socket.send_to(&packet(SETTING, 0, &setting(mtu)), addr);
            }
            LIST => {
                let Ok(entries) = parse_list(p.payload) else {
                    continue;
                };
                if let Some(b) = batches.get(&key) {
                    if b.permit.active.load(Ordering::Acquire)
                        && b.files.iter().map(|f| &f.entry).eq(&entries)
                    {
                        b.reply(&socket, ACK, &b.ids);
                        continue;
                    }
                }
                if batches.len() >= 64 {
                    continue;
                }
                let permit = routes.lock().unwrap().get(&addr.ip()).cloned();
                let permit = match permit {
                    Some(permit) => permit,
                    None => {
                        let cfg = (host.config)();
                        if cfg["hidden"] == true
                            || cfg["require_session"] == true
                            || cfg["auto_accept"] != true
                        {
                            continue;
                        }
                        Arc::new(Permit::anonymous(&host))
                    }
                };
                if !permit.claim(&entries) {
                    continue;
                }
                let dir = permit.folder.clone();
                let ids = entries.iter().flat_map(|e| e.id.to_be_bytes()).collect();
                let now = Instant::now();
                let batch = Batch {
                    addr,
                    session: p.session,
                    permit,
                    files: entries.into_iter().map(Incoming::new).collect(),
                    ids,
                    dir,
                    last_data: now,
                    last_retry: now - Duration::from_secs(1),
                    last_respond: now,
                    started: false,
                    reacked: false,
                    done: false,
                    repeats: 0,
                };
                batch.reply(&socket, ACK, &batch.ids);
                batches.insert(key, batch);
            }
            DATA => {
                if let Some(batch) = batches.get_mut(&key) {
                    if !batch.permit.active.load(Ordering::Acquire) {
                        batches.remove(&key);
                        continue;
                    }
                    if let Err(e) = batch.data(&socket, p) {
                        batch.permit.fail(e.to_string());
                        batches.remove(&key);
                    }
                }
            }
            FINISH => {
                batches.remove(&key);
            }
            _ => (),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn tail_first_retransmit_and_collision() {
        let dir = tempfile::tempdir().unwrap();
        let entry = Entry {
            id: 1,
            name: "../test.zip".to_string(),
            size: 7,
        };
        for _ in 0..2 {
            let mut incoming = Incoming::new(entry.clone());
            assert!(matches!(
                incoming.block(dir.path(), 2, true, b"g").unwrap(),
                BlockOutcome::Progress(1)
            ));
            assert!(matches!(
                incoming.block(dir.path(), 0, false, b"abc").unwrap(),
                BlockOutcome::Progress(3)
            ));
            assert!(matches!(
                incoming.block(dir.path(), 0, false, b"abc").unwrap(),
                BlockOutcome::Duplicate
            ));
            let mut holes = vec![];
            incoming.holes(&mut holes);
            assert_eq!(holes, [[0, 1, 0, 0, 0, 1]]);
            assert!(matches!(
                incoming.block(dir.path(), 1, false, b"def").unwrap(),
                BlockOutcome::Completed
            ));
        }
        assert_eq!(
            std::fs::read(dir.path().join("test (1).zip")).unwrap(),
            b"abcdefg"
        );
    }

    #[test]
    fn out_of_order_and_reorder_overflow_reassembles_cleanly() {
        let dir = tempfile::tempdir().unwrap();
        let blocks = REORDER_LIMIT + WRITE_BUF_CAP / BLOCK + 40;
        let payload: Vec<u8> = (0..blocks * BLOCK)
            .map(|i| ((i * 31 + 7) & 0xff) as u8)
            .collect();
        let entry = Entry {
            id: 1,
            name: "big.bin".into(),
            size: payload.len() as u64,
        };
        let mut incoming = Incoming::new(entry);
        // Deliver blocks 1..blocks first (overflows REORDER_LIMIT), then block 0 last.
        for seq in (1..blocks).rev() {
            let start = seq * BLOCK;
            let last = seq + 1 == blocks;
            assert!(matches!(
                incoming
                    .block(dir.path(), seq, last, &payload[start..start + BLOCK])
                    .unwrap(),
                BlockOutcome::Progress(_)
            ));
        }
        assert!(matches!(
            incoming
                .block(dir.path(), 0, false, &payload[..BLOCK])
                .unwrap(),
            BlockOutcome::Completed
        ));
        assert_eq!(std::fs::read(dir.path().join("big.bin")).unwrap(), payload);
    }
}
