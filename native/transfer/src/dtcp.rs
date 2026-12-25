//! Huawei / HONOR DTCP command channel. The data socket transports a binary
//! preview, while file content travels over DFile UDP.
use crate::{dfile, next_id, preview, Preview};
use anyhow::{anyhow, bail, ensure, Result};
use hshare_common::{File, Host};
use ring::rand::{SecureRandom, SystemRandom};
use serde_json::json;
use std::{
    io::{self, BufRead, BufReader, Read, Write},
    net::{Shutdown, SocketAddr, TcpStream},
    path::Path,
    sync::{
        mpsc::{self, Receiver, TryRecvError},
        Arc,
    },
    thread,
    time::{Duration, Instant},
};

const DFILE_PORT: u16 = 63127;
struct Commands {
    stream: TcpStream,
    lines: Receiver<io::Result<String>>,
    finish_pending: bool,
    peer_version: u32,
}

impl Drop for Commands {
    fn drop(&mut self) {
        let _ = self.stream.shutdown(Shutdown::Both);
    }
}

impl Commands {
    fn start(stream: TcpStream) -> Result<Self> {
        stream.set_nonblocking(false)?;
        stream.set_nodelay(true)?;
        stream.set_write_timeout(Some(Duration::from_secs(10)))?;
        stream.set_read_timeout(None)?;
        let mut reader = BufReader::new(stream.try_clone()?);
        let (tx, lines) = mpsc::sync_channel(8);
        thread::Builder::new()
            .name("DTCP commands".into())
            .spawn(move || loop {
                let mut s = String::new();
                let next = match reader.by_ref().take(1025).read_line(&mut s) {
                    Ok(0) => break,
                    Ok(n) if n > 1024 => Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "DTCP line too long",
                    )),
                    Ok(_) => Ok(s.trim_end_matches(['\n', '\r']).to_owned()),
                    Err(e) => Err(e),
                };
                let failed = next.is_err();
                if tx.send(next).is_err() || failed {
                    break;
                }
            })?;
        let mut cmd = Self {
            stream,
            lines,
            finish_pending: false,
            peer_version: 0,
        };
        cmd.send("Huawei.DTCP.Version:700")?;
        let deadline = Instant::now() + Duration::from_secs(15);
        loop {
            let line = cmd.read(deadline.saturating_duration_since(Instant::now()))?;
            if let Some(v) = line.strip_prefix("Huawei.DTCP.Version:") {
                // HONOR appends optional colon-separated capabilities after
                // the numeric version. Do not claim unsupported capabilities.
                let version = v.split(':').next().unwrap_or_default();
                cmd.peer_version = version
                    .parse::<u32>()
                    .map_err(|_| anyhow!("invalid DTCP version"))?;
                break;
            }
            cmd.handle(&line)?;
            ensure!(Instant::now() < deadline, "DTCP version timeout");
        }
        Ok(cmd)
    }

    fn send(&mut self, line: &str) -> Result<()> {
        self.stream.write_all(format!("{line}\n").as_bytes())?;
        Ok(())
    }

    fn read(&self, timeout: Duration) -> Result<String> {
        Ok(self
            .lines
            .recv_timeout(timeout)
            .map_err(|e| anyhow!("DTCP command: {e}"))??)
    }

    // Newer peers acknowledge terminal commands. Older peers can close
    // immediately after the last datagram, so never require a trailing ACK.
    fn terminal(&mut self, request: &str, expected: &str) {
        if self.send(request).is_err() {
            return;
        }
        let deadline = Instant::now() + Duration::from_millis(1500);
        while Instant::now() < deadline {
            let Ok(line) = self.read(deadline.saturating_duration_since(Instant::now())) else {
                break;
            };
            if command(&line) == expected {
                if expected == "cancelOK" {
                    let _ = self.send("cancelACK");
                }
                break;
            }
            if self.handle(&line).is_err() {
                break;
            }
        }
    }

    fn handle(&mut self, line: &str) -> Result<()> {
        match command(line) {
            "KeepAlive" => self.send("KeepAliveACK")?,
            "cancel" | "cancelOK" => {
                let _ = self.send(if command(line) == "cancel" {
                    "cancelOK"
                } else {
                    "cancelACK"
                });
                bail!("dtcp: transfer canceled by peer")
            }
            "cancelACK" => bail!("dtcp: transfer canceled by peer"),
            "reject" => {
                let _ = self.send("rejectOK");
                bail!("dtcp: receiver rejected transfer")
            }
            "rejectOK" => bail!("dtcp: receiver rejected transfer"),
            "finish" => self.finish_pending = true,
            "notEnoughSpace" => {
                let _ = self.send("spaceOK");
                bail!("dtcp: receiver has insufficient storage space")
            }
            "dftpCreateNativeSocketRequest"
            | "dftpCreateNativeServerSocket"
            | "dftpCreateNativeClientSocket" => {
                self.send("dftpCreateNativeSocketResponseNone")?;
            }
            // Negotiate, SendPreviewRest, DfilePercent and dftptransPcs do
            // not change state. HShare sends the full preview on first write.
            _ => (),
        }
        Ok(())
    }

    // The command reader already runs independently. Drain at most one channel
    // capacity per UDP burst so control traffic cannot starve file data.
    fn poll(&mut self) -> Result<()> {
        for _ in 0..8 {
            match self.lines.try_recv() {
                Ok(line) => self.handle(&line?)?,
                Err(TryRecvError::Empty) => break,
                Err(TryRecvError::Disconnected) => bail!("dtcp: command channel closed"),
            }
        }
        Ok(())
    }

    fn decide(&mut self, host: &Host, request: serde_json::Value) -> Result<bool> {
        let decide = host.decide.clone();
        let (tx, rx) = mpsc::sync_channel(1);
        thread::Builder::new()
            .name("DTCP decision".into())
            .spawn(move || {
                let _ = tx.send(decide(request));
            })?;
        let deadline = Instant::now() + Duration::from_secs(60);
        loop {
            match rx.try_recv() {
                Ok(accepted) => return Ok(accepted),
                Err(TryRecvError::Disconnected) => return Ok(false),
                _ => (),
            }
            if Instant::now() >= deadline {
                return Ok(false);
            }
            match self.lines.recv_timeout(Duration::from_millis(35)) {
                Ok(line) => self.handle(&line?)?,
                Err(mpsc::RecvTimeoutError::Disconnected) => {
                    bail!("dtcp: transfer canceled by peer")
                }
                Err(mpsc::RecvTimeoutError::Timeout) => (),
            }
        }
    }
}

fn command(line: &str) -> &str {
    line.split(['#', ':']).next().unwrap_or("")
}

fn parse_dfile_port(line: &str) -> Option<u16> {
    if let Some(fields) = line.strip_prefix("commonCmd#") {
        return fields.split('#').find_map(|field| {
            let digits = field.strip_prefix("dfilePort:")?;
            digits.parse::<u16>().ok().filter(|p| *p != 0)
        });
    }
    let rest = line
        .strip_prefix("DfileStartServerOk")
        .or_else(|| line.strip_prefix("dfilePort"))?;
    let val = rest.strip_prefix('#').or_else(|| rest.strip_prefix(':'))?;
    let port = val.trim().parse::<u16>().ok()?;
    (port != 0).then_some(port)
}

fn stage(host: &Host, zh: &str, en: &str) {
    (host.event)(
        "stage",
        json!(if (host.config)()["english"] == true {
            en
        } else {
            zh
        }),
    );
}

fn sender(
    cmd: TcpStream,
    port: u16,
    files: &[File],
    preview: impl FnOnce(&str, u32) -> Result<Option<TcpStream>>,
    mut notify: impl FnMut(&str),
    progress: impl FnMut(u64, u64),
) -> Result<()> {
    let local = cmd.local_addr()?.ip();
    let peer_ip = cmd.peer_addr()?.ip();
    let mut target_port = if port == 0 { DFILE_PORT } else { port };
    let mut cmd = Commands::start(cmd)?;
    let deadline = Instant::now() + Duration::from_secs(15);
    let session = loop {
        let line = cmd.read(deadline.saturating_duration_since(Instant::now()))?;
        if line
            .strip_prefix('-')
            .unwrap_or(&line)
            .parse::<u64>()
            .is_ok()
        {
            break line;
        }
        cmd.handle(&line)?;
        ensure!(Instant::now() < deadline, "DTCP missing session ID");
    };
    let data = preview(&session, cmd.peer_version)?;
    let mut preview_ok = false;
    loop {
        let line = cmd.read(Duration::from_secs(75))?;
        match command(&line) {
            "previewOK" => {
                preview_ok = true;
                notify("preview");
            }
            "reject" | "rejectOK" => {
                if command(&line) == "reject" {
                    let _ = cmd.send("rejectOK");
                }
                bail!("dtcp: receiver rejected transfer (previewOK={preview_ok})")
            }
            "confirm" => {
                notify("accepted");
                break;
            }
            "commonCmd" | "dfilePort" => {
                if let Some(p) = parse_dfile_port(&line) {
                    target_port = p;
                }
            }
            _ => cmd.handle(&line)?,
        }
    }
    cmd.send("dfileCreateSocketServerReq")?;
    loop {
        let line = cmd.read(Duration::from_secs(30))?;
        if let Some(p) = parse_dfile_port(&line) {
            target_port = p;
        }
        if command(&line) == "DfileStartServerOk" {
            break;
        }
        cmd.handle(&line)?;
    }
    let remote = SocketAddr::new(peer_ip, target_port);
    notify("sending");
    let mut peer_aborted = false;
    let control = |event| {
        let result = match event {
            dfile::Event::Poll => cmd.poll(),
            dfile::Event::BatchFinished => cmd.send("DfileBatchFinishOk"),
        };
        peer_aborted = result.is_err();
        result
    };
    if let Err(e) = dfile::send(local, remote, files, control, progress) {
        if !peer_aborted {
            cmd.terminal("cancel", "cancelOK");
        }
        return Err(e);
    }
    cmd.send("DfileFinishOk")?;
    // Some peers close after the UDP exchange. Others send finish before
    // or after DfileFinishOk. A progress report is not a finish request.
    let grace = if data.is_some() { 1500 } else { 100 };
    let deadline = Instant::now() + Duration::from_millis(grace);
    while !cmd.finish_pending && Instant::now() < deadline {
        let Ok(line) = cmd.read(deadline.saturating_duration_since(Instant::now())) else {
            break;
        };
        if matches!(command(&line), "finishOK" | "DfileFinishOk") {
            break;
        }
        cmd.handle(&line)?;
    }
    if cmd.finish_pending {
        let _ = cmd.send("finishOK");
    }
    Ok(())
}

pub fn send_lan(
    cmd: TcpStream,
    dfile_port: u16,
    files: &[File],
    progress: impl FnMut(u64, u64),
) -> Result<(), String> {
    sender(cmd, dfile_port, files, |_, _| Ok(None), |_| {}, progress).map_err(|e| e.to_string())
}

pub fn send_p2p(
    cmd: TcpStream,
    open_data: impl FnOnce() -> Result<TcpStream, String>,
    dfile_port: u16,
    host: &Host,
    id: &str,
    files: &[File],
) -> Result<(), String> {
    sender(
        cmd,
        dfile_port,
        files,
        |session, version| {
            let mut data = open_data().map_err(anyhow::Error::msg)?;
            let mut avatar = data.try_clone()?;
            avatar.set_read_timeout(Some(Duration::from_secs(8)))?;
            let (tx, rx) = mpsc::sync_channel(1);
            thread::Builder::new()
                .name("DTCP avatar".into())
                .spawn(move || {
                    let _ = preview::skip_blob(&mut avatar);
                    let _ = tx.send(());
                })?;
            stage(
                host,
                "发送 · 正在发送文件预览",
                "Sending · Sending file preview",
            );
            let config = (host.config)();
            let preview = preview::encode(
                session,
                config["device"].as_str().unwrap_or("HShare"),
                files,
                version,
            )?;
            data.set_write_timeout(Some(Duration::from_secs(10)))?;
            data.write_all(&preview)?;
            let _ = rx.recv_timeout(Duration::from_secs(3));
            Ok(Some(data))
        },
        |status| match status {
            "preview" => stage(
                host,
                "发送 · 手机已确认预览，等待接收",
                "Sending · Preview confirmed, waiting for acceptance",
            ),
            "accepted" => (host.event)("task", json!({"id":id,"state":"running"})),
            _ => stage(
                host,
                "发送 · 手机已接受，正在传输文件",
                "Sending · Accepted, transferring files",
            ),
        },
        |done, total| (host.event)("task", json!({"id":id,"done":done,"bytes":total})),
    )
    .map_err(|e| e.to_string())
}

enum PreviewInput {
    Decoded(Receiver<Preview>),
    Negotiated(Receiver<Result<Preview, String>>, mpsc::Sender<u32>),
}

fn receive(
    cmd: TcpStream,
    preview_rx: Option<PreviewInput>,
    host: &Host,
    peer: &str,
    socket: Option<Arc<dfile::Receiver>>,
) -> Result<()> {
    let ip = cmd.peer_addr()?.ip();
    let mut cmd = Commands::start(cmd)?;
    if let Some(PreviewInput::Negotiated(_, tx)) = &preview_rx {
        tx.send(cmd.peer_version)?;
    }
    let mut digits = [0; 4];
    SystemRandom::new()
        .fill(&mut digits)
        .map_err(|_| anyhow!("session ID generation failed"))?;
    let session = format!("-{}", (u32::from_be_bytes(digits) & 0x7fff_ffff).max(1));
    cmd.send(&session)?;
    let preview = match preview_rx {
        Some(rx) => {
            let deadline = Instant::now() + Duration::from_secs(25);
            let preview = loop {
                let wait = Duration::from_millis(50);
                let next = match &rx {
                    PreviewInput::Decoded(rx) => rx.recv_timeout(wait).map(Ok),
                    PreviewInput::Negotiated(rx, _) => rx.recv_timeout(wait),
                };
                match next {
                    Ok(preview) => break preview.map_err(anyhow::Error::msg)?,

                    Err(mpsc::RecvTimeoutError::Disconnected) => bail!("DTCP preview disconnected"),
                    Err(mpsc::RecvTimeoutError::Timeout) => cmd.poll()?,
                }
                ensure!(Instant::now() < deadline, "DTCP preview timeout");
            };
            ensure!(preview.session == session, "DTCP preview session mismatch");
            if preview.text.is_none() {
                stage(
                    host,
                    "接收 · 已收到文件预览",
                    "Receiving · File preview received",
                );
            }
            thread::sleep(Duration::from_millis(60));
            Some(preview)
        }
        None => None,
    };
    cmd.send("previewOK")?;
    let at = Instant::now();
    let id = next_id();
    let name = preview
        .as_ref()
        .map(|p| p.sender.as_str())
        .filter(|s| !s.is_empty())
        .unwrap_or(peer);
    let names: Vec<_> = preview
        .iter()
        .flat_map(|p| p.files.iter().map(|(name, _)| name))
        .collect();
    let total = preview.as_ref().map_or(0, |p| p.total);
    let message = preview.as_ref().and_then(|p| p.text.as_deref());
    let kind = if message.is_some() { "text" } else { "file" };
    let sizes: Vec<_> = preview
        .iter()
        .flat_map(|p| p.files.iter().map(|(_, size)| *size))
        .collect();
    if preview.is_some() {
        (host.event)(
            "task",
            json!({"id":id,"direction":"recv","peer":peer,"peerName":name,"kind":kind,"files":names,"bytes":total,"done":0,"state":"pending"}),
        );
    }
    let run = || -> Result<()> {
        if total > 0 && message.is_none() {
            let folder = (host.config)()["folder"].as_str().unwrap_or("").to_owned();
            if !folder.is_empty() {
                if let Some(free) = hshare_common::available_space(Path::new(&folder)) {
                    if free < total.saturating_add(4 << 20) {
                        cmd.terminal("notEnoughSpace", "spaceOK");
                        bail!("dtcp: insufficient storage space");
                    }
                }
            }
        }
        let mut request = json!({"id":id,"peer":name,"files":names,"sizes":sizes,"size":total,"kind":kind,"count":names.len()});
        if let Some(p) = &preview {
            request["media"] = p.media.counts();
            request["thumbnail"] = json!(p.media.thumbnail);
        }
        if !cmd.decide(host, request)? {
            cmd.terminal("reject", "rejectOK");
            bail!("dtcp: transfer rejected by user")
        }
        if preview.is_some() {
            (host.event)("task", json!({"id":id,"state":"running"}));
            let until = at + Duration::from_millis(500);
            while Instant::now() < until {
                let wait = until.saturating_duration_since(Instant::now());
                match cmd.lines.recv_timeout(wait) {
                    Ok(line) => cmd.handle(&line?)?,
                    Err(mpsc::RecvTimeoutError::Disconnected) => {
                        bail!("dtcp: transfer canceled by peer")
                    }
                    Err(mpsc::RecvTimeoutError::Timeout) => break,
                }
            }
        }
        if let Some(message) = message {
            cmd.send("confirm")?;
            (host.event)("text", json!(message));
            (host.event)("task", json!({"id":id,"done":total}));
            cmd.terminal("finish", "finishOK");
            return Ok(());
        }
        // Only advertise a port after acceptance and a successful bind.
        // Fixed-port clients keep the plain previewOK / confirm exchange.
        let receiver = match socket {
            Some(receiver) => receiver,
            None => {
                let port = (host.config)()["dfile_port"]
                    .as_u64()
                    .and_then(|n| u16::try_from(n).ok())
                    .filter(|n| *n != 0)
                    .unwrap_or(DFILE_PORT);
                match dfile::Receiver::bind(host, port) {
                    Err(err)
                        if err
                            .downcast_ref::<io::Error>()
                            .is_some_and(|e| e.kind() == io::ErrorKind::AddrInUse) =>
                    {
                        dfile::Receiver::bind(host, 0)?
                    }
                    result => result?,
                }
            }
        };
        if preview.is_some() && receiver.port() != DFILE_PORT {
            cmd.send(&format!("commonCmd#dfilePort:{}", receiver.port()))?;
        }
        cmd.send("confirm")?;
        let mut admission = None;
        let mut reply = None;
        loop {
            // Some senders close the command channel immediately after
            // DFile. EOF can finish a preview only if all files were saved.
            let line = match cmd.lines.recv_timeout(Duration::from_secs(180)) {
                Ok(line) => line?,
                Err(mpsc::RecvTimeoutError::Disconnected) => break,
                Err(e) => return Err(e.into()),
            };
            match command(&line) {
                "dfileCreateSocketServerReq" | "dfileCreateSocketServerPortReq" => {
                    if admission.is_none() {
                        admission = Some(receiver.allow(ip, host, &id, preview.as_ref())?);
                    }
                    cmd.send("DfileStartServerOk")?;
                }
                // A batch boundary is not the end of the DTCP session.
                "DfileBatchFinishOk" => continue,
                "DfileFinishOk" => {
                    reply = Some("finish");
                    break;
                }
                "finish" => {
                    reply = Some("finishOK");
                    break;
                }
                "finishOK" | "DFTP_SEND_OVER" | "dftpsendOK" => break,
                _ => cmd.handle(&line)?,
            }
        }
        if let Some(p) = &preview {
            admission
                .ok_or_else(|| anyhow!("DFile session missing"))?
                .completed(p)?;
        }
        if reply == Some("finish") {
            cmd.terminal("finish", "finishOK");
        } else if let Some(response) = reply {
            let _ = cmd.send(response);
        }
        Ok(())
    };
    let result = run();
    if preview.is_some() || result.is_err() {
        let error = result
            .as_ref()
            .err()
            .map(ToString::to_string)
            .unwrap_or_default();
        let state = if result.is_ok() {
            "done"
        } else if error.contains("canceled") {
            "canceled"
        } else if error.contains("rejected") {
            "rejected"
        } else {
            "error"
        };
        (host.event)("task", json!({"id":id,"state":state,"error":error}));
    }
    result
}

pub fn receive_p2p(
    cmd: TcpStream,
    preview_rx: Receiver<Preview>,
    host: &Host,
    peer_summary: &str,
) -> Result<(), String> {
    receive(
        cmd,
        Some(PreviewInput::Decoded(preview_rx)),
        host,
        peer_summary,
        None,
    )
    .map_err(|e| e.to_string())
}

/// Publish the negotiated peer version before the data worker parses its preview.
pub fn receive_p2p_negotiated(
    cmd: TcpStream,
    preview_rx: Receiver<Result<Preview, String>>,
    host: &Host,
    peer_summary: &str,
    version_tx: mpsc::Sender<u32>,
) -> Result<(), String> {
    receive(
        cmd,
        Some(PreviewInput::Negotiated(preview_rx, version_tx)),
        host,
        peer_summary,
        None,
    )
    .map_err(|e| e.to_string())
}

pub(crate) fn receive_lan(cmd: TcpStream, host: &Host, rx: Arc<dfile::Receiver>) -> Result<()> {
    let peer = cmd.peer_addr()?.ip().to_string();
    receive(cmd, None, host, &peer, Some(rx))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::{Ipv4Addr, TcpListener};

    #[test]
    fn parses_optional_dfile_port() {
        assert_eq!(parse_dfile_port("DfileStartServerOk"), None);
        assert_eq!(parse_dfile_port("DfileStartServerOk#63128"), Some(63128));
        assert_eq!(parse_dfile_port("DfileStartServerOk:63129"), Some(63129));
        assert_eq!(parse_dfile_port("dfilePort:63130"), Some(63130));
        assert_eq!(parse_dfile_port("dfilePort#0"), None);
        assert_eq!(parse_dfile_port("confirm"), None);
        assert_eq!(
            parse_dfile_port("commonCmd#other:1#dfilePort:60123"),
            Some(60123)
        );
        for bad in [
            "commonCmd#dfilePort:0",
            "commonCmd#dfilePort:65536",
            "commonCmd#xdfilePort:22",
            "commonCmd#dfilePort:2x",
        ] {
            assert_eq!(parse_dfile_port(bad), None);
        }
    }

    #[test]
    fn not_enough_space_acknowledges_with_space_ok() {
        let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0)).unwrap();
        let addr = listener.local_addr().unwrap();
        let peer = thread::spawn(move || {
            let (mut s, _) = listener.accept().unwrap();
            let mut r = BufReader::new(s.try_clone().unwrap());
            let mut line = String::new();
            r.read_line(&mut line).unwrap();
            assert_eq!(line.trim(), "Huawei.DTCP.Version:700");
            s.write_all(b"Huawei.DTCP.Version:700\nnotEnoughSpace\n")
                .unwrap();
            line.clear();
            r.read_line(&mut line).unwrap();
            assert_eq!(line.trim(), "spaceOK");
        });
        let stream = TcpStream::connect(addr).unwrap();
        let mut cmd = Commands::start(stream).unwrap();
        let line = cmd.read(Duration::from_secs(2)).unwrap();
        assert!(cmd.handle(&line).is_err());
        peer.join().unwrap();
    }
}
