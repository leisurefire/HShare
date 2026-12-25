use super::{send::timeout, wire::*, Permit, Routes};
use crate::storage;
use anyhow::{ensure, Result};
use byteorder::{BigEndian as BE, ReadBytesExt};
use hshare_common::Host;
use std::{
    collections::HashMap,
    io::{self, BufWriter, Seek, SeekFrom, Write},
    net::{SocketAddr, UdpSocket},
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
    time::{Duration, Instant},
};
use tempfile::NamedTempFile;

struct Incoming {
    entry: Entry,
    file: Option<BufWriter<NamedTempFile>>,
    stride: Option<usize>,
    filled: Vec<bool>,
    prefix: usize,
    bytes: u64,
    cursor: u64,
    saved: bool,
}

impl Incoming {
    fn new(entry: Entry) -> Self {
        Self {
            entry,
            file: None,
            stride: None,
            filled: Vec::new(),
            prefix: 0,
            bytes: 0,
            cursor: 0,
            saved: false,
        }
    }

    // A phone can negotiate smaller blocks. If END arrives first, infer the
    // stride from the declared total and its last sequence number.
    fn block(&mut self, dir: &Path, seq: usize, last: bool, data: &[u8]) -> Result<bool> {
        if self.saved || self.filled.get(seq) == Some(&true) {
            return Ok(false);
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
            stride > 0 && stride <= BLOCK && seq <= (1 << 24),
            "invalid DFile sequence or stride"
        );
        let offset = seq as u64 * stride as u64;
        ensure!(
            (offset < size || size == 0 && seq == 0)
                && data.len() as u64 == (size - offset).min(stride as u64)
                && (!last || offset + data.len() as u64 == size),
            "DFile data outside declared size"
        );
        if self.file.is_none() {
            self.file = Some(BufWriter::with_capacity(256 << 10, storage::partial(dir)?));
        }
        let writer = self.file.as_mut().unwrap();
        if self.cursor != offset {
            writer.seek(SeekFrom::Start(offset))?;
        }
        writer.write_all(data)?;
        self.cursor = offset + data.len() as u64;
        self.stride = Some(stride);
        self.bytes += data.len() as u64;
        if seq >= self.filled.len() {
            self.filled.resize(seq + 1, false);
        }
        self.filled[seq] = true;
        while self.filled.get(self.prefix) == Some(&true) {
            self.prefix += 1;
        }
        if self.bytes == size && self.prefix == self.filled.len() {
            let tmp = self
                .file
                .take()
                .unwrap()
                .into_inner()
                .map_err(|e| e.into_error())?;
            storage::commit(tmp, &storage::safe_name(&self.entry.name, true))?;
            self.saved = true;
            self.filled = Vec::new();
            return Ok(true);
        }
        Ok(false)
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
            if self.filled.get(seq) == Some(&true) {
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
    started: bool,
    reacked: bool,
    done: bool,
    repeats: u8,
}

impl Batch {
    fn reply(&self, socket: &UdpSocket, kind: u8, payload: &[u8]) {
        let _ = socket.send_to(&packet(kind, self.session, payload), self.addr);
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
        } else if self.started
            && idle >= Duration::from_millis(120)
            && self.last_retry.elapsed() >= Duration::from_millis(120)
        {
            self.retry(socket, self.files.len());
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
        if file.block(&self.dir, seq, last, b)? {
            self.permit.delivered(&file.entry);
            if self.files.iter().all(|f| f.saved) {
                self.finish(socket);
            }
        } else if last && !file.saved && self.last_retry.elapsed() >= Duration::from_millis(40) {
            self.retry(socket, idx);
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
                    Ok(m) if m > 0 => m,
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
                let batch = Batch {
                    addr,
                    session: p.session,
                    permit,
                    files: entries.into_iter().map(Incoming::new).collect(),
                    ids,
                    dir,
                    last_data: Instant::now(),
                    last_retry: Instant::now() - Duration::from_secs(1),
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
            assert!(!incoming.block(dir.path(), 2, true, b"g").unwrap());
            assert!(!incoming.block(dir.path(), 0, false, b"abc").unwrap());
            assert!(!incoming.block(dir.path(), 0, false, b"abc").unwrap());
            let mut holes = vec![];
            incoming.holes(&mut holes);
            assert_eq!(holes, [[0, 1, 0, 0, 0, 1]]);
            assert!(incoming.block(dir.path(), 1, false, b"def").unwrap());
        }
        assert_eq!(
            std::fs::read(dir.path().join("test (1).zip")).unwrap(),
            b"abcdefg"
        );
    }
}
