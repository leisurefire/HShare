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
        let mut cmd = Self { stream, lines };
        cmd.send("Huawei.DTCP.Version:700")?;
        let deadline = Instant::now() + Duration::from_secs(15);
        loop {
            let line = cmd.read(deadline.saturating_duration_since(Instant::now()))?;
            if let Some(v) = line.strip_prefix("Huawei.DTCP.Version:") {
                ensure!(v.parse::<u32>().is_ok(), "invalid DTCP version");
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

    fn handle(&mut self, line: &str) -> Result<()> {
        match command(line) {
            "KeepAlive" => self.send("KeepAliveACK")?,
            "cancel" => {
                let _ = self.send("cancelACK");
                bail!("dtcp: transfer canceled by peer")
            }
            "cancelACK" | "cancelOK" => bail!("dtcp: transfer canceled by peer"),
            "reject" | "rejectOK" => bail!("dtcp: receiver rejected transfer"),
            "notEnoughSpace" => bail!("dtcp: receiver has insufficient storage space"),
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
    preview: impl FnOnce(&str) -> Result<Option<TcpStream>>,
    mut notify: impl FnMut(&str),
    progress: impl FnMut(u64, u64),
) -> Result<()> {
    let local = cmd.local_addr()?.ip();
    let remote = SocketAddr::new(
        cmd.peer_addr()?.ip(),
        if port == 0 { DFILE_PORT } else { port },
    );
    let mut cmd = Commands::start(cmd)?;
    let session = cmd.read(Duration::from_secs(15))?;
    ensure!(session.starts_with('-'), "DTCP missing session ID");
    let data = preview(&session)?;
    let mut preview_ok = false;
    loop {
        let line = cmd.read(Duration::from_secs(75))?;
        match command(&line) {
            "previewOK" => {
                preview_ok = true;
                notify("preview");
            }
            "reject" | "rejectOK" => {
                bail!("dtcp: receiver rejected transfer (previewOK={preview_ok})")
            }
            "confirm" => {
                notify("accepted");
                break;
            }
            _ => cmd.handle(&line)?,
        }
    }
    cmd.send("dfileCreateSocketServerReq")?;
    loop {
        let line = cmd.read(Duration::from_secs(30))?;
        if command(&line) == "DfileStartServerOk" {
            break;
        }
        cmd.handle(&line)?;
    }
    notify("sending");
    if let Err(e) = dfile::send(local, remote, files, progress) {
        let _ = cmd.send("cancel");
        return Err(e);
    }
    cmd.send("DfileFinishOk")?;
    if data.is_some() {
        for _ in 0..4 {
            let Ok(line) = cmd.read(Duration::from_millis(1500)) else {
                break;
            };
            if matches!(
                line.as_str(),
                "DfilePercent#100" | "finishOK" | "finish" | "DfileFinishOk"
            ) {
                break;
            }
            cmd.handle(&line)?;
        }
    }
    Ok(())
}

pub fn send_lan(
    cmd: TcpStream,
    dfile_port: u16,
    files: &[File],
    progress: impl FnMut(u64, u64),
) -> Result<(), String> {
    sender(cmd, dfile_port, files, |_| Ok(None), |_| {}, progress).map_err(|e| e.to_string())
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
        |session| {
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

fn receive(
    cmd: TcpStream,
    preview_rx: Option<Receiver<Preview>>,
    host: &Host,
    peer: &str,
    mut socket: Option<Arc<dfile::Receiver>>,
) -> Result<()> {
    let ip = cmd.peer_addr()?.ip();
    let mut cmd = Commands::start(cmd)?;
    let mut digits = [0; 4];
    SystemRandom::new()
        .fill(&mut digits)
        .map_err(|_| anyhow!("session ID generation failed"))?;
    let session = format!("-{}", (u32::from_be_bytes(digits) & 0x7fff_ffff).max(1));
    cmd.send(&session)?;
    let preview = match preview_rx {
        Some(rx) => {
            let preview = rx.recv_timeout(Duration::from_secs(25))?;
            ensure!(preview.session == session, "DTCP preview session mismatch");
            stage(
                host,
                "接收 · 已收到文件预览",
                "Receiving · File preview received",
            );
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
    let sizes: Vec<_> = preview
        .iter()
        .flat_map(|p| p.files.iter().map(|(_, size)| *size))
        .collect();
    if preview.is_some() {
        (host.event)(
            "task",
            json!({"id":id,"direction":"recv","peer":peer,"peerName":name,"kind":"file","files":names,"bytes":total,"done":0,"state":"pending"}),
        );
    }
    let mut run = || -> Result<()> {
        if !cmd.decide(
            host,
            json!({"id":id,"peer":name,"files":names,"sizes":sizes,"size":total,"kind":"file"}),
        )? {
            let _ = cmd.send("reject");
            bail!("dtcp: transfer rejected by user")
        }
        if preview.is_some() {
            (host.event)("task", json!({"id":id,"state":"running"}));
            thread::sleep(Duration::from_millis(500).saturating_sub(at.elapsed()));
        }
        cmd.send("confirm")?;
        let mut admission = None;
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
                        if socket.is_none() {
                            let port = (host.config)()["dfile_port"]
                                .as_u64()
                                .and_then(|n| u16::try_from(n).ok())
                                .filter(|n| *n != 0)
                                .unwrap_or(DFILE_PORT);
                            socket = Some(dfile::Receiver::bind(host, port)?);
                        }
                        admission = Some(socket.as_ref().unwrap().allow(
                            ip,
                            host,
                            &id,
                            preview.as_ref(),
                        )?);
                    }
                    cmd.send("DfileStartServerOk")?;
                }
                "DfileFinishOk" | "DfileBatchFinishOk" | "finish" | "finishOK"
                | "DFTP_SEND_OVER" | "dftpsendOK" => break,
                _ => cmd.handle(&line)?,
            }
        }
        if let Some(p) = &preview {
            admission
                .ok_or_else(|| anyhow!("DFile session missing"))?
                .completed(p)?;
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
    receive(cmd, Some(preview_rx), host, peer_summary, None).map_err(|e| e.to_string())
}

pub(crate) fn receive_lan(cmd: TcpStream, host: &Host, rx: Arc<dfile::Receiver>) -> Result<()> {
    let peer = cmd.peer_addr()?.ip().to_string();
    receive(cmd, None, host, &peer, Some(rx))
}
