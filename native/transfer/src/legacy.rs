//! Original honshare peer-to-peer protocol. Control messages and data frames
//! are separate streams. The data receiver connects back to the sender.
use crate::{control::*, next_id, storage};
use anyhow::{anyhow, bail, ensure, Result};
use byteorder::{LittleEndian as LE, ReadBytesExt, WriteBytesExt};
use hshare_common::{File, Host};
use ring::digest::{digest, SHA256};
use serde_json::{json, Value};
use std::{
    fs,
    io::{self, BufWriter, Read, Write},
    net::{SocketAddr, TcpListener, TcpStream},
    path::Path,
    thread,
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};

const PROGRESS_INTERVAL: Duration = Duration::from_millis(50);

const META: u16 = 1;
const CHUNK: u16 = 2;
const ACK: u16 = 3;
const FIN: u16 = 4;
const DONE: u16 = 5;
const CANCEL: u16 = 6;

fn kind(name: &str) -> &'static str {
    match name
        .rsplit('.')
        .next()
        .unwrap_or("")
        .to_ascii_lowercase()
        .as_str()
    {
        "jpg" | "jpeg" | "png" | "gif" | "bmp" | "webp" | "heic" => "image",
        "mp4" | "mov" | "avi" | "mkv" | "3gp" => "video",
        "mp3" | "wav" | "flac" | "aac" | "m4a" => "audio",
        "doc" | "docx" | "pdf" | "txt" | "md" => "doc",
        "xls" | "xlsx" | "ppt" | "pptx" => "office",
        "zip" | "rar" | "7z" | "tar" | "gz" => "archive",
        "apk" => "apk",
        _ => "file",
    }
}

fn millis(time: SystemTime) -> u64 {
    time.duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis() as u64
}

struct Data {
    stream: TcpStream,
    tx: u32,
}
impl Data {
    fn new(stream: TcpStream) -> Result<Self> {
        stream.set_nonblocking(false)?;
        stream.set_nodelay(true)?;
        stream.set_read_timeout(Some(Duration::from_secs(90)))?;
        stream.set_write_timeout(Some(Duration::from_secs(90)))?;
        Ok(Self { stream, tx: 0 })
    }

    fn write(&mut self, kind: u16, payload: &[u8]) -> Result<()> {
        ensure!(payload.len() <= 64 << 20, "frame too large");
        let mut header = [0u8; 16];
        let mut h = header.as_mut_slice();
        self.tx = self.tx.wrapping_add(1);
        for v in [0x4454, 2, kind, 0] {
            h.write_u16::<LE>(v)?;
        }
        h.write_u32::<LE>(payload.len() as u32)?;
        h.write_u32::<LE>(self.tx)?;
        self.stream.write_all(&header)?;
        self.stream.write_all(payload)?;
        Ok(())
    }

    fn read(&mut self, expected: u16, buf: &mut Vec<u8>) -> Result<()> {
        let mut header = [0; 16];
        self.stream.read_exact(&mut header)?;
        let mut h = header.as_slice();
        ensure!(
            h.read_u16::<LE>()? == 0x4454 && h.read_u16::<LE>()? == 2,
            "invalid DTCP LAN header"
        );
        let kind = h.read_u16::<LE>()?;
        ensure!(kind != CANCEL, "sender canceled transfer");
        ensure!(
            kind == expected,
            "expected DTCP LAN frame {expected}, got {kind}"
        );
        h.read_u16::<LE>()?;
        let len = h.read_u32::<LE>()? as usize;
        ensure!(len <= 64 << 20, "frame too large");
        buf.resize(len, 0);
        self.stream.read_exact(buf)?;
        Ok(())
    }

    fn json(&mut self, kind: u16, value: Value) -> Result<()> {
        self.write(kind, &serde_json::to_vec(&value)?)
    }
}

pub fn send_legacy(
    cmd: TcpStream,
    host: &Host,
    id: &str,
    target: &str,
    files: &[File],
    text: Option<&str>,
) -> Result<(), String> {
    send(cmd, host, id, target, files, text).map_err(|e| e.to_string())
}

fn send(
    cmd: TcpStream,
    host: &Host,
    id: &str,
    target: &str,
    files: &[File],
    text: Option<&str>,
) -> Result<()> {
    let cfg = (host.config)();
    let listener = TcpListener::bind((cmd.local_addr()?.ip(), 0))?;
    let peer = cmd.peer_addr()?.ip();
    let mut ctrl = Channel::handshake(cmd, true)?;
    ctrl.send(CHECK, &abilities(&cfg, false))?;
    let (_, _, err) = capability(&ctrl.expect(CHECK, 65)?)?;
    ensure!(err == 0, "peer refused checkability");
    let transfer_kind = if text.is_some() { "text" } else { "file" };
    ctrl.json(CONNECT,json!({"target":target,"summary":cfg["summary"],"nickname":cfg["nickname"],"btname":cfg["device"],
        "deviceType":3,"dataPort":listener.local_addr()?.port(),"shareType":u8::from(text.is_some()),"version":2,"taskId":id,"kind":transfer_kind}))?;
    let reply: Value = serde_json::from_slice(&ctrl.expect(ACCEPT, 65)?)?;
    ensure!(
        reply["result"] == 0,
        "receiver rejected the transfer: {}",
        reply["reason"]
    );
    ctrl.send(DATA, &[])?;
    listener.set_nonblocking(true)?;
    let deadline = Instant::now() + Duration::from_secs(10);
    let mut data = loop {
        ensure!(
            Instant::now() < deadline,
            "timeout waiting for data connection"
        );
        match listener.accept() {
            Ok((socket, addr)) if addr.ip() == peer => break Data::new(socket)?,
            Ok(_) => continue,
            Err(e) if e.kind() == io::ErrorKind::WouldBlock => {
                thread::sleep(Duration::from_millis(10))
            }
            Err(e) => return Err(e.into()),
        }
    };
    ctrl.expect(DATA_OK, 10)?;
    (host.event)("task", json!({"id":id,"state":"running"}));
    let seed = format!(
        "honshare-summary:{}|{}",
        cfg["summary"].as_str().unwrap_or(""),
        id
    );
    let summary: String = digest(&SHA256, seed.as_bytes()).as_ref()[..8]
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    let mut meta = json!({"version":2,"summary":summary,"kind":transfer_kind,"device":cfg["nickname"],"btname":cfg["device"],
        "time":millis(SystemTime::now()),"totalSize":0});
    if let Some(text) = text {
        meta["text"] = json!({"task_taskId":id,"text":text});
    } else {
        let mut specs = Vec::new();
        let mut total = 0u64;
        for f in files {
            let info = fs::metadata(&f.path)?;
            ensure!(
                info.is_file() && info.len() == f.size,
                "invalid file: {}",
                f.name
            );
            total = total
                .checked_add(f.size)
                .ok_or_else(|| anyhow!("file size overflow"))?;
            specs.push(json!({"task_taskId":id,"task_summary":summary,"task_fileName":f.name,"task_fileType":kind(&f.name),
                "task_fileNum":files.len(),"task_fileSize":f.size,"task_mtime":millis(info.modified()?)}));
        }
        meta["tasksinfo"] = Value::Array(specs);
        meta["totalSize"] = json!(total);
    }
    data.json(META, meta)?;
    let mut done = 0u64;
    let mut last_emit = Instant::now() - PROGRESS_INTERVAL;
    let mut payload = Vec::new();
    let mut buf = vec![0; 256 << 10];
    if text.is_none() {
        for (i, f) in files.iter().enumerate() {
            let mut file = fs::File::open(&f.path)?;
            let mut left = f.size;
            while left > 0 {
                let n = left.min(buf.len() as u64) as usize;
                file.read_exact(&mut buf[..n])?;
                data.write(CHUNK, &buf[..n])?;
                done += n as u64;
                left -= n as u64;
                if last_emit.elapsed() >= PROGRESS_INTERVAL || left == 0 {
                    (host.event)("task", json!({"id":id,"done":done}));
                    last_emit = Instant::now();
                }
            }
            ensure!(
                file.metadata()?.len() == f.size,
                "file size changed: {}",
                f.name
            );
            data.read(ACK, &mut payload)?;
            let ack: Value = serde_json::from_slice(&payload)?;
            ensure!(
                ack["index"] == i && ack["ok"] == true,
                "receiver rejected file {i}: {}",
                ack["error"]
            );
        }
    }
    data.write(FIN, &[])?;
    data.read(DONE, &mut payload)
}

pub fn receive_legacy(cmd: TcpStream, host: &Host) -> Result<(), String> {
    receive(cmd, host).map_err(|e| e.to_string())
}

fn receive(cmd: TcpStream, host: &Host) -> Result<()> {
    let cfg = (host.config)();
    ensure!(cfg["hidden"] != true, "device hidden");
    let peer = cmd.peer_addr()?.ip();
    let mut ctrl = Channel::handshake(cmd, false)?;
    let (_, channels, _) = capability(&ctrl.expect(CHECK, 15)?)?;
    ctrl.send(CHECK, &abilities(&cfg, channels & 7 == 0))?;
    ensure!(channels & 7 != 0, "unsupported channel");
    let cb: Value = serde_json::from_slice(&ctrl.expect(CONNECT, 15)?)?;
    if cb["version"] != 2 {
        ctrl.json(ACCEPT, json!({"result":2,"reason":"version mismatch"}))?;
        bail!("version mismatch")
    }
    if cb["target"]
        .as_str()
        .is_some_and(|s| !s.is_empty() && s != cfg["summary"])
    {
        ctrl.json(ACCEPT, json!({"result":1,"reason":"wrong target"}))?;
        bail!("wrong target")
    }
    let port = cb["dataPort"]
        .as_u64()
        .and_then(|n| u16::try_from(n).ok())
        .filter(|v| *v != 0);
    let Some(port) = port else {
        ctrl.json(ACCEPT, json!({"result":1,"reason":"no data port"}))?;
        bail!("missing data port")
    };
    let id = next_id();
    let peer_name = cb["nickname"]
        .as_str()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| cb["summary"].as_str().unwrap_or("honshare"));
    let kind = cb["kind"].as_str().unwrap_or("file");
    (host.event)(
        "peer",
        json!({"summary":cb["summary"],"nickname":peer_name,"btname":cb["btname"],"deviceType":cb["deviceType"],
        "shareProto":"honorshare","protoVersion":2,"ip":peer.to_string()}),
    );
    if !(host.decide)(json!({"id":id,"peer":peer_name,"kind":kind,"files":[],"size":0})) {
        ctrl.json(REJECT, json!({"result":1,"reason":"rejected"}))?;
        return Ok(());
    }
    ctrl.json(ACCEPT, json!({"result":0,"version":2}))?;
    ctrl.expect(DATA, 15)?;
    let socket =
        match TcpStream::connect_timeout(&SocketAddr::new(peer, port), Duration::from_secs(8)) {
            Ok(stream) => stream,
            Err(e) => {
                let _ = ctrl.json(CLOSE, json!({"reason":"data dial failed"}));
                return Err(e.into());
            }
        };
    ctrl.json(DATA_OK, json!({"connected":true}))?;
    (host.event)(
        "task",
        json!({"id":id,"direction":"recv","peer":cb["summary"],"peerName":peer_name,"kind":kind,"files":[],"bytes":0,"done":0,"state":"running"}),
    );
    let result = receive_data(Data::new(socket)?, host, &id, kind);
    if let Err(e) = &result {
        (host.event)(
            "task",
            json!({"id":id,"state":"error","error":e.to_string()}),
        );
    }
    let _ = ctrl.send(READY, &[]);
    let _ = ctrl.send(CLOSE, &[]);
    result
}

fn receive_data(mut data: Data, host: &Host, id: &str, kind: &str) -> Result<()> {
    let mut buf = Vec::new();
    data.read(META, &mut buf)?;
    let meta: Value = serde_json::from_slice(&buf)?;
    ensure!(
        meta["kind"] == kind,
        "DTCP LAN kind changed after acceptance"
    );
    if kind == "text" {
        let text = meta["text"]["text"]
            .as_str()
            .ok_or_else(|| anyhow!("missing text"))?;
        data.read(FIN, &mut buf)?;
        data.write(DONE, &[])?;
        (host.event)("text", json!(text));
        (host.event)("task", json!({"id":id,"state":"done"}));
        return Ok(());
    }
    let cfg = (host.config)();
    let dir = Path::new(
        cfg["folder"]
            .as_str()
            .ok_or_else(|| anyhow!("no receive folder"))?,
    );
    ensure!(!dir.as_os_str().is_empty(), "no receive folder");
    let files = meta["tasksinfo"]
        .as_array()
        .ok_or_else(|| anyhow!("missing file metadata"))?;
    let mut names = Vec::new();
    let mut total = 0u64;
    for f in files {
        names.push(
            f["task_fileName"]
                .as_str()
                .ok_or_else(|| anyhow!("missing filename"))?,
        );
        let size = f["task_fileSize"]
            .as_u64()
            .ok_or_else(|| anyhow!("invalid size"))?;
        total = total
            .checked_add(size)
            .ok_or_else(|| anyhow!("file size overflow"))?;
    }
    (host.event)("task", json!({"id":id,"files":names,"bytes":total}));
    let mut done = 0u64;
    let mut last_emit = Instant::now() - PROGRESS_INTERVAL;
    for (i, f) in files.iter().enumerate() {
        let size = f["task_fileSize"].as_u64().unwrap();
        let result = (|| -> Result<()> {
            let tmp = storage::partial(dir)?;
            if size > 0 {
                let _ = tmp.as_file().set_len(size);
            }
            let mut out = BufWriter::with_capacity(256 << 10, tmp);
            let mut left = size;
            while left > 0 {
                data.read(CHUNK, &mut buf)?;
                ensure!(
                    !buf.is_empty() && buf.len() as u64 <= left,
                    "invalid DTCP LAN chunk length"
                );
                out.write_all(&buf)?;
                left -= buf.len() as u64;
                done += buf.len() as u64;
                if last_emit.elapsed() >= PROGRESS_INTERVAL || left == 0 {
                    (host.event)("task", json!({"id":id,"done":done}));
                    last_emit = Instant::now();
                }
            }
            let out = out.into_inner().map_err(|e| e.into_error())?;
            if let Some(t) = f["task_mtime"]
                .as_u64()
                .filter(|n| *n > 0)
                .and_then(|t| UNIX_EPOCH.checked_add(Duration::from_millis(t)))
            {
                let _ = out.as_file().set_modified(t);
            }
            out.as_file().sync_all()?;
            storage::commit(out, &storage::safe_name(names[i], false))?;
            Ok(())
        })();
        if let Err(e) = result {
            let _ = data.json(ACK, json!({"index":i,"ok":false,"error":e.to_string()}));
            return Err(e);
        }
        data.json(ACK, json!({"index":i,"ok":true,"bytes":size}))?;
    }
    data.read(FIN, &mut buf)?;
    data.write(DONE, &[])?;
    (host.event)("task", json!({"id":id,"state":"done","done":total}));
    Ok(())
}
