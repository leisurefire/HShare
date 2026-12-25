// SPDX-License-Identifier: GPL-3.0-only
//! Negotiate a Wi-Fi Direct group over GATT, then open the DTCP command
//! and preview sockets on the negotiated local interface.
use crate::{
    ccmp::{Channel, RESOURCE, WIFI},
    commands::{Ability, Credentials, SocketRequest},
    discovery::Ui,
    text,
    wire::{first, tlv},
    Session,
};
use anyhow::{bail, ensure, Context, Result};
use hshare_common::{File, Host};
use hshare_lan::identity::key_hash;
use hshare_radio::{Bridge, GattStream, P2pInfo};
use serde_json::Value;
use socket2::{Domain, Protocol, SockAddr, SockRef, Socket, TcpKeepalive, Type};
use std::{
    io::{self, Read, Write},
    net::{Ipv4Addr, Shutdown, SocketAddr, SocketAddrV4, TcpListener, TcpStream},
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc, Arc,
    },
    thread,
    time::{Duration, Instant},
};

fn seconds(s: u64) -> Duration {
    Duration::from_secs(s)
}

fn keepalive(stream: &TcpStream) {
    let _ = SockRef::from(stream).set_tcp_keepalive(&TcpKeepalive::new().with_time(seconds(5)));
}

fn dial(local: Ipv4Addr, remote: Ipv4Addr, port: u16, timeout: Duration) -> Result<TcpStream> {
    let s = Socket::new(Domain::IPV4, Type::STREAM, Some(Protocol::TCP))?;
    s.bind(&SockAddr::from(SocketAddrV4::new(local, 0)))?;
    s.connect_timeout(&SockAddr::from(SocketAddrV4::new(remote, port)), timeout)?;
    let stream: TcpStream = s.into();
    keepalive(&stream);
    Ok(stream)
}

fn listen(ip: Ipv4Addr) -> io::Result<TcpListener> {
    TcpListener::bind((Ipv4Addr::UNSPECIFIED, 0)).or_else(|_| TcpListener::bind((ip, 0)))
}

fn accept(
    listener: TcpListener,
    seconds_limit: u64,
    peer: Option<Ipv4Addr>,
    cancelled: impl Fn() -> bool,
) -> Result<TcpStream> {
    let end = Instant::now() + seconds(seconds_limit);
    listener.set_nonblocking(true)?;
    loop {
        ensure!(!cancelled(), "connection canceled");
        ensure!(Instant::now() < end, "Wi-Fi Direct connection timed out");
        match listener.accept() {
            Ok((s, addr)) => {
                if peer.is_some_and(|ip| addr.ip() != ip) {
                    continue;
                }
                s.set_nonblocking(false)?;
                keepalive(&s);
                return Ok(s);
            }
            Err(e) if e.kind() == io::ErrorKind::WouldBlock => {
                thread::sleep(Duration::from_millis(20))
            }
            Err(e) => return Err(e.into()),
        }
    }
}

fn on_network(local: Ipv4Addr, remote: Ipv4Addr, networks: &[Value]) -> bool {
    if local.is_loopback() {
        return remote.is_loopback();
    }
    if remote == local
        || remote.is_loopback()
        || remote.is_link_local()
        || remote.is_unspecified()
        || remote.is_broadcast()
        || remote.is_multicast()
    {
        return false;
    }
    networks.iter().any(|net| {
        let Some(prefix @ 1..=30) = net["Prefix"].as_u64() else {
            return false;
        };
        let mask = u32::MAX << (32 - prefix);
        net["Address"] == local.to_string() && u32::from(local) & mask == u32::from(remote) & mask
    })
}

fn wait_command<S: Read + Write>(
    channel: &mut Channel<S>,
    module: u32,
    tag: u32,
    tries: usize,
) -> Result<Vec<u8>> {
    for _ in 0..tries {
        let (m, payload) = channel.recv()?;
        if m == module {
            if let Ok((t, v)) = first(&payload) {
                if t == tag {
                    return Ok(v.to_vec());
                }
            }
        }
    }
    bail!("ccmp: missing command {module}/{tag}")
}

fn open_channel(control: &mut Channel<TcpStream>, tag: &str) -> Result<TcpStream> {
    let socket = &control.stream;
    let (SocketAddr::V4(local), SocketAddr::V4(remote)) =
        (socket.local_addr()?, socket.peer_addr()?)
    else {
        bail!("Wi-Fi Direct requires IPv4")
    };
    socket.set_read_timeout(Some(seconds(15)))?;
    socket.set_write_timeout(Some(seconds(15)))?;
    control.send(RESOURCE, SocketRequest::request(tag))?;
    let port = SocketRequest::port(&wait_command(control, RESOURCE, 4, 8)?, tag)?;
    dial(*local.ip(), *remote.ip(), port, seconds(10)).with_context(|| format!("dial {tag}"))
}

// Drops on every return path, including errors between creating a group
// and completing the second CCMP handshake.
struct Group<'a> {
    bridge: &'a Bridge,
    owner: Option<P2pInfo>,
}
impl Drop for Group<'_> {
    fn drop(&mut self) {
        let _ = if self.owner.is_some() {
            self.bridge.p2p_stop()
        } else {
            self.bridge.p2p_disconnect_gc()
        };
    }
}
impl Group<'_> {
    fn stage(&self, ui: Ui) -> &'static str {
        match self.owner.as_ref() {
            None => ui.t(
                "已连接手机的 WLAN 直连网络",
                "Connected to the phone’s Wi-Fi Direct network",
            ),
            Some(p) if p.transport == "hotspot" => ui.t(
                "手机已连接临时热点",
                "Phone connected to the temporary hotspot",
            ),
            _ => ui.t("WLAN 直连已建立", "Wi-Fi Direct connected"),
        }
    }
}

// Respond to trailing BLE keepalives until the incoming P2P session ends.
struct Pump(Arc<AtomicBool>);
impl Drop for Pump {
    fn drop(&mut self) {
        self.0.store(true, Ordering::Release);
    }
}
impl Pump {
    fn start(mut ble: Channel<GattStream>) -> Result<Self> {
        ble.stream.set_read_timeout(Some(seconds(1)))?;
        let quit = Arc::new(AtomicBool::new(false));
        let stop = quit.clone();
        thread::spawn(move || {
            while !stop.load(Ordering::Acquire) {
                if let Err(e) = ble.recv() {
                    if !timeout(&e) {
                        break;
                    }
                }
            }
        });
        Ok(Self(quit))
    }
}

fn timeout(e: &anyhow::Error) -> bool {
    e.downcast_ref::<io::Error>().is_some_and(|io| {
        matches!(
            io.kind(),
            io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock
        )
    })
}

impl Session {
    fn incoming_huawei(&self, ble: &Channel<GattStream>, ability: &Ability) -> bool {
        if ability.huawei || self.info()["stack"] == "huawei" {
            return true;
        }
        let hash = if ble.peer_public.len() >= 16 {
            hex::encode_upper(&key_hash(&ble.peer_public)[..20])
        } else {
            String::new()
        };
        let summaries = [ability.summary.as_str(), ble.peer_summary.as_str()];
        let known = (self.host.peers)().iter().any(|d| {
            d["isHuawei"] == true
                && ((!hash.is_empty() && text(d, "deviceHash").eq_ignore_ascii_case(&hash))
                    || summaries.iter().any(|s| {
                        !s.is_empty()
                            && (text(d, "bleSummary").eq_ignore_ascii_case(s)
                                || text(d, "summary").eq_ignore_ascii_case(s))
                    }))
        });
        known
            || summaries
                .iter()
                .any(|s| self.cache.lock().unwrap().is_huawei(s, &hash))
    }

    fn join<'a>(
        &'a self,
        ble: &mut Channel<GattStream>,
        ability: &Ability,
    ) -> Result<(Group<'a>, TcpStream)> {
        let freq = self.info()["wifi_freq"].as_u64().unwrap_or(5180) as u32;
        ble.send(RESOURCE, ability.response(2, freq))?;
        ble.stream.set_read_timeout(Some(seconds(20)))?;
        let packet = wait_command(ble, WIFI, 3, 12)?;
        let credentials = Credentials::parse(&packet)?;
        let res = self
            .bridge
            .p2p_connect_gc(credentials.ssid, credentials.password, 20_000)?;
        let group = Group {
            bridge: &self.bridge,
            owner: None,
        };
        let local = res.local_ip.parse::<Ipv4Addr>()?;
        let remote = credentials.go;
        ensure!(
            on_network(local, remote, &hshare_common::networks()),
            "invalid Wi-Fi Direct GC route {local} to {remote}"
        );
        for attempt in 0..4 {
            if attempt > 0 {
                thread::sleep(Duration::from_millis(400));
            }
            match dial(local, remote, credentials.port, seconds(4)) {
                Ok(conn) => return Ok((group, conn)),
                Err(e) if attempt == 3 => return Err(e).context("dial peer GO"),
                Err(_) => (),
            }
        }
        unreachable!()
    }

    fn negotiate(
        &self,
        stream: GattStream,
        peer: Option<&Value>,
        attempt: u64,
    ) -> Result<(Group<'_>, Channel<TcpStream>, Option<Pump>)> {
        let ui = self.ui();
        let mac = text(&self.info(), "bt_mac").to_owned();
        let mut ble = Channel::new(stream, &mac);
        ble.stream.set_read_timeout(Some(seconds(25)))?;
        if peer.is_some() {
            ble.initiate(&self.identity, &self.summary)
                .context("BLE CCMP initiator handshake")?;
            self.message(
                "stage",
                ui.t("发送 · 蓝牙握手完成", "Sending · Bluetooth connected"),
            );
            ble.send(WIFI, tlv(9, self.summary.as_bytes()))?;
        } else {
            ble.respond(&self.identity, &self.summary)
                .context("BLE CCMP responder handshake")?;
            self.message(
                "stage",
                ui.t("接收 · 蓝牙握手完成", "Receiving · Bluetooth connected"),
            );
        }
        let ab = Ability::parse(&wait_command(&mut ble, RESOURCE, 1, 8)?)?;
        let huawei = peer.map_or_else(
            || self.incoming_huawei(&ble, &ab),
            |p| ab.huawei || p["isHuawei"] == true,
        );
        self.message(
            "log",
            format!(
                "BLE negotiation {}/{} channel={} go={} gc={} huawei={huawei}",
                ab.business, ab.kind, ab.channel, ab.go, ab.gc
            ),
        );
        ensure!(!self.disabled(), "Wi-Fi Direct stopped");
        let go = if !ab.gc && ab.go {
            None
        } else {
            match self.bridge.p2p_start("", "") {
                Ok(info) => Some(info),
                Err(e) if ab.go => {
                    self.message(
                        "log",
                        format!("P2P GO start failed ({e}), falling back to GC"),
                    );
                    None
                }
                Err(e) => return Err(e).context("start p2p go"),
            }
        };
        let mut ble = Some(ble);
        let mut pump = None;
        let (group, conn) = if let Some(go) = go {
            let group = Group {
                bridge: &self.bridge,
                owner: Some(go),
            };
            let owner = group.owner.as_ref().unwrap();
            let listener = listen(owner.go_ip.parse()?)?;
            let port = listener.local_addr()?.port();
            let channel = ble.as_mut().unwrap();
            if !huawei {
                channel.send(RESOURCE, ab.response(1, owner.freq as u32))?;
            }
            channel.send(WIFI, Credentials::encode(owner, port, huawei))?;
            if peer.is_none() {
                pump = Some(Pump::start(ble.take().unwrap())?);
            }
            let stream = accept(listener, 30, None, || {
                self.disabled()
                    || (peer.is_none() && attempt != self.incoming.load(Ordering::Acquire))
            })?;
            (group, stream)
        } else {
            self.join(ble.as_mut().unwrap(), &ab)?
        };
        conn.set_read_timeout(Some(seconds(15)))?;
        conn.set_write_timeout(Some(seconds(15)))?;
        let mut tcp = Channel::new(conn, &mac);
        let prefix = if peer.is_some() {
            tcp.initiate(&self.identity, &self.summary)
                .context("p2p ccmp initiator handshake")?;
            ui.t("发送 · ", "Sending · ")
        } else {
            tcp.respond(&self.identity, &self.summary)
                .context("p2p ccmp responder handshake")?;
            ui.t("接收 · ", "Receiving · ")
        };
        self.message("stage", format!("{}{}", prefix, group.stage(ui)));
        Ok((group, tcp, pump))
    }

    pub(super) fn outgoing(&self, peer: &Value, id: &str, files: &[File]) -> Result<()> {
        self.message(
            "stage",
            self.ui().t(
                "发送 · 正在连接手机蓝牙",
                "Sending · Connecting via Bluetooth",
            ),
        );
        let stream = self
            .bridge
            .gatt_client_connect(text(peer, "bleAddr"), text(peer, "bleAddrType"), 15_000)
            .context("BLE GATT connect")?;
        let (_group, mut tcp, _pump) = self.negotiate(stream, Some(peer), 0)?;
        let cmd = open_channel(&mut tcp, "DTCP:Cmd")?;
        let port = peer["dfilePort"]
            .as_u64()
            .and_then(|p| p.try_into().ok())
            .unwrap_or(0);
        hshare_transfer::send_p2p(
            cmd,
            || open_channel(&mut tcp, "DTCP:Data").map_err(|e| e.to_string()),
            port,
            &self.host,
            id,
            files,
        )
        .map_err(anyhow::Error::msg)?;
        let _ = tcp.send(WIFI, tlv(5, &[]));
        Ok(())
    }

    pub(super) fn receive(&self, stream: GattStream, attempt: u64) -> Result<()> {
        let (_group, mut tcp, _pump) = self.negotiate(stream, None, attempt)?;
        serve(&mut tcp, &self.host, &self.stopped)
    }
}

// DTCP:Cmd waits for a session-bound preview on DTCP:Data. Keep both
// connections alive while CCMP handles socket creation and disconnects.
fn serve(tcp: &mut Channel<TcpStream>, host: &Host, stopped: &AtomicBool) -> Result<()> {
    let SocketAddr::V4(remote) = tcp.stream.peer_addr()? else {
        bail!("Wi-Fi Direct requires IPv4")
    };
    let SocketAddr::V4(local) = tcp.stream.local_addr()? else {
        bail!("Wi-Fi Direct requires IPv4")
    };
    tcp.stream
        .set_read_timeout(Some(Duration::from_millis(250)))?;
    let (tx, rx) = mpsc::channel();
    let (done_tx, done_rx) = mpsc::channel();
    let (version_tx, version_rx) = mpsc::channel();
    let mut version_tx = Some(version_tx);
    let mut version_rx = Some(version_rx);
    let mut preview_tx = Some(tx);
    let mut preview_rx = Some(rx);
    let mut command = None;
    let mut data = None;
    let mut complete = None;
    let mut deadline = Instant::now() + seconds(45);
    let control_result = thread::scope(|scope| {
        let result = (|| -> Result<()> {
            loop {
                if complete.is_none() {
                    if let Ok(result) = done_rx.try_recv() {
                        complete = Some(result);
                        deadline = Instant::now() + seconds(2);
                    }
                }
                if stopped.load(Ordering::Acquire) {
                    bail!("Wi-Fi Direct stopped")
                }
                if Instant::now() > deadline && (command.is_none() || complete.is_some()) {
                    ensure!(complete.is_some(), "DTCP command timeout");
                    break;
                }
                let (module, bytes) = match tcp.recv() {
                    Ok(p) => p,
                    Err(e) if timeout(&e) => continue,
                    Err(_) if complete.is_some() => break,
                    Err(e) => return Err(e),
                };
                let Ok((tag, body)) = first(&bytes) else {
                    continue;
                };
                match (module, tag) {
                    (RESOURCE, 3) => {
                        let req = SocketRequest::parse(body)?;
                        let valid = match req.tag {
                            "DTCP:Cmd" => preview_rx.is_some(),
                            "DTCP:Data" => preview_tx.is_some(),
                            _ => false,
                        };
                        if !valid {
                            tcp.send(RESOURCE, req.response(0))?;
                            continue;
                        }
                        let listener = match listen(*local.ip()) {
                            Ok(l) => l,
                            Err(_) => {
                                tcp.send(RESOURCE, req.response(0))?;
                                continue;
                            }
                        };
                        tcp.send(RESOURCE, req.response(listener.local_addr()?.port()))?;
                        let mut socket = accept(listener, 20, Some(*remote.ip()), || {
                            stopped.load(Ordering::Acquire)
                        })?;
                        if req.tag == "DTCP:Cmd" {
                            let rx = preview_rx.take().unwrap();
                            let version = version_tx.take().unwrap();
                            let peer = tcp.peer_summary.clone();
                            command = Some(socket.try_clone()?);
                            let done = done_tx.clone();
                            scope.spawn(move || {
                                let result = hshare_transfer::receive_p2p_negotiated(
                                    socket, rx, host, &peer, version,
                                );
                                let _ = done.send(result);
                            });
                        } else {
                            // Data can arrive before Cmd. Never block the CCMP loop on
                            // a version or preview that needs another socket to progress.
                            let tx = preview_tx.take().unwrap();
                            let version = version_rx.take().unwrap();
                            data = Some(socket.try_clone()?);
                            scope.spawn(move || {
                                let Ok(version) = version.recv_timeout(seconds(20)) else {
                                    return;
                                };
                                let preview =
                                    hshare_transfer::read_preview_for_version(&mut socket, version);
                                let _ = tx.send(preview);
                            });
                        }
                    }
                    (WIFI, 5) => {
                        let _ = tcp.send(WIFI, tlv(6, &[]));
                        break;
                    }
                    _ => (),
                }
            }
            Ok(())
        })();
        drop(preview_tx.take());
        if let Some(cmd) = command.take() {
            let _ = cmd.shutdown(Shutdown::Both);
        }
        drop(version_tx.take());
        if let Some(data) = data.take() {
            let _ = data.shutdown(Shutdown::Both);
        }
        result
    });
    // A phone can close CCMP as the command worker reports completion.
    // Prefer its transfer result over the control socket's final EOF.
    match complete.or_else(|| done_rx.try_recv().ok()) {
        Some(result) => result.map_err(anyhow::Error::msg),
        None => control_result,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use hshare_lan::identity::Identity;
    use serde_json::json;

    /// Both endpoint roles on loopback. Exercise the encrypted control
    /// channel, separate preview/command sockets and DFile UDP together.
    #[test]
    fn cc_multiplexes_preview_confirmation_and_udp() -> Result<()> {
        use std::{fs, net::UdpSocket};
        let listener = TcpListener::bind((Ipv4Addr::LOCALHOST, 0))?;
        let port = UdpSocket::bind((Ipv4Addr::LOCALHOST, 0))?
            .local_addr()?
            .port();
        let temp = tempfile::tempdir()?;
        let destination = temp.path().join("receive");
        fs::create_dir(&destination)?;
        let file = temp.path().join("测试.txt");
        let content = b"Preview accepted before DFile starts\n".repeat(8192);
        fs::write(&file, &content)?;
        let size = content.len() as u64;
        let source = File {
            inline: None,
            path: file,
            size,
            name: "测试.txt".into(),
        };
        let a = Identity::generate()?;
        let b = Identity::generate()?;
        for approved in [false, true] {
            let cfg = json!({"folder":destination,"device":"Sender","dfile_port":port,"require_session":true});
            let (tx, rx) = mpsc::channel();
            let host = Host {
                config: Arc::new(move || cfg.clone()),
                peers: Arc::new(Vec::new),
                event: Arc::new(|_, _| ()),
                decide: Arc::new(move |v| {
                    tx.send(v).unwrap();
                    approved
                }),
            };
            let stream = TcpStream::connect(listener.local_addr()?)?;
            stream.set_read_timeout(Some(seconds(10)))?;
            let mut caller = Channel::new(stream, "");
            let mut receiver = Channel::new(listener.accept()?.0, "");
            receiver.stream.set_read_timeout(Some(seconds(10)))?;
            thread::scope(|scope| -> Result<()> {
                let worker = scope.spawn(|| -> Result<()> {
                    receiver.respond(&b, "112233445566")?;
                    serve(&mut receiver, &host, &AtomicBool::new(false))
                });
                caller.initiate(&a, "AABBCCDDEEFF")?;
                let cmd = open_channel(&mut caller, "DTCP:Cmd")?;
                let sent = hshare_transfer::send_p2p(
                    cmd,
                    || open_channel(&mut caller, "DTCP:Data").map_err(|e| e.to_string()),
                    port,
                    &host,
                    "s1",
                    std::slice::from_ref(&source),
                );
                let _ = caller.send(WIFI, tlv(5, &[]));
                let received = worker.join().unwrap();
                assert_eq!(
                    sent.is_ok(),
                    approved,
                    "send={sent:?}, receive={received:?}"
                );
                assert_eq!(received.is_ok(), approved, "receive={received:?}");
                Ok(())
            })?;
            let question = rx.try_recv()?;
            assert_eq!(question["peer"], "Sender");
            assert_eq!(question["files"][0], "测试.txt");
            assert_eq!(question["size"], size);
            assert!(rx.try_recv().is_err());
            let target = destination.join("测试.txt");
            if approved {
                assert_eq!(fs::read(target)?, content);
            } else {
                assert!(!target.exists());
            }
        }
        Ok(())
    }

    #[test]
    fn group_client_is_bound_to_observed_network() {
        let networks = [json!({"Address":"192.168.49.12","Prefix":24})];
        let local = "192.168.49.12".parse().unwrap();
        assert!(on_network(
            local,
            "192.168.49.1".parse().unwrap(),
            &networks
        ));
        for invalid in [
            "192.168.49.12",
            "192.168.48.1",
            "8.8.8.8",
            "255.255.255.255",
            "0.0.0.0",
            "127.0.0.1",
        ] {
            assert!(!on_network(local, invalid.parse().unwrap(), &networks));
        }
    }
}
