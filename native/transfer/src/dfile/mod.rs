//! The desktop binds UDP only after acceptance. The CLI can also keep a LAN
//! receiver open. Both share one socket per local port, routing by peer IP,
//! then by source port and DFile transfer ID (usually 1).
mod receive;
mod send;
mod wire;
pub(crate) use send::{send, Event};
pub(crate) use wire::MAX_FILE_SIZE;

use crate::{dtcp, next_id, Preview};
use anyhow::{ensure, Result};
use hshare_common::Host;
use serde_json::json;
use socket2::SockRef;
use std::{
    collections::HashMap,
    net::{IpAddr, Ipv4Addr, TcpListener, UdpSocket},
    path::PathBuf,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc, LazyLock, Mutex, Weak,
    },
    thread::{self, JoinHandle},
    time::{Duration, Instant},
};
use wire::Entry;

const PROGRESS_INTERVAL: Duration = Duration::from_millis(60);

struct Received {
    remaining: Option<HashMap<(String, u64), usize>>,
    count: usize,
    bytes: u64,
    received: u64,
    last_emit: Instant,
    error: Option<String>,
}

impl Default for Received {
    fn default() -> Self {
        Self {
            remaining: None,
            count: 0,
            bytes: 0,
            received: 0,
            last_emit: Instant::now() - PROGRESS_INTERVAL,
            error: None,
        }
    }
}

struct Permit {
    host: Host,
    task: Option<String>,
    folder: PathBuf,
    state: Mutex<Received>,
    active: AtomicBool,
}

impl Permit {
    fn anonymous(host: &Host) -> Self {
        Self {
            host: host.clone(),
            task: None,
            folder: PathBuf::from((host.config)()["folder"].as_str().unwrap_or("")),
            state: Mutex::default(),
            active: AtomicBool::new(true),
        }
    }

    /// Reserve each exact (wire name, size) once, including repeated names.
    fn claim(&self, entries: &[Entry]) -> bool {
        let mut state = self.state.lock().unwrap();
        if !self.active.load(Ordering::Acquire) || self.folder.as_os_str().is_empty() {
            return false;
        }
        if let Some(remaining) = &mut state.remaining {
            let mut requested = HashMap::new();
            for entry in entries {
                let key = (entry.name.clone(), entry.size);
                let available = remaining.get(&key).copied().unwrap_or_default();
                let n = requested.entry(key).or_insert(0);
                *n += 1;
                if *n > available {
                    return false;
                }
            }
            for (key, n) in requested {
                *remaining.get_mut(&key).unwrap() -= n;
            }
        }
        true
    }

    fn progress(&self, delta: u64) {
        if delta == 0 {
            return;
        }
        let Some(id) = &self.task else {
            return;
        };
        let mut state = self.state.lock().unwrap();
        state.received = state.received.saturating_add(delta);
        if state.last_emit.elapsed() < PROGRESS_INTERVAL {
            return;
        }
        state.last_emit = Instant::now();
        let done = state.received;
        drop(state);
        (self.host.event)("task", json!({"id":id,"done":done}));
    }

    fn delivered(&self, entry: &Entry, final_block: u64) {
        let mut state = self.state.lock().unwrap();
        state.bytes += entry.size;
        state.count += 1;
        state.received += final_block;
        state.last_emit = Instant::now();
        let done = state.received;
        drop(state);
        if let Some(id) = &self.task {
            (self.host.event)("task", json!({"id":id,"done":done}));
        } else {
            (self.host.event)(
                "task",
                json!({"id":next_id(),"direction":"recv","peer":"dfile","peerName":"DFile","kind":"file",
                "files":[entry.name],"bytes":entry.size,"done":entry.size,"state":"done"}),
            );
        }
    }

    fn fail(&self, message: String) {
        self.state.lock().unwrap().error = Some(message.clone());
        self.active.store(false, Ordering::Release);
        (self.host.event)("transfer_error", json!(message));
    }
}

type Routes = Arc<Mutex<HashMap<IpAddr, Arc<Permit>>>>;
static PORTS: LazyLock<Mutex<HashMap<u16, Weak<Receiver>>>> = LazyLock::new(Mutex::default);
pub(crate) struct Receiver {
    port: u16,
    stop: Arc<AtomicBool>,
    worker: Option<JoinHandle<()>>,
    routes: Routes,
}

impl Receiver {
    pub(super) fn port(&self) -> u16 {
        self.port
    }

    pub(crate) fn bind(host: &Host, port: u16) -> Result<Arc<Self>> {
        let mut ports = PORTS.lock().unwrap();
        if let Some(receiver) = ports.get(&port).and_then(Weak::upgrade) {
            return Ok(receiver);
        }
        ports.retain(|_, v| v.strong_count() > 0);
        let socket = UdpSocket::bind((Ipv4Addr::UNSPECIFIED, port))?;
        let port = socket.local_addr()?.port();
        let _ = SockRef::from(&socket).set_recv_buffer_size(16 << 20);
        socket.set_read_timeout(Some(Duration::from_millis(55)))?;
        let stop = Arc::new(AtomicBool::new(false));
        let routes = Routes::default();
        let worker = {
            let (stop, routes, host) = (stop.clone(), routes.clone(), host.clone());
            thread::Builder::new()
                .name("DFile receive".into())
                .spawn(move || receive::run(socket, routes, host, stop))?
        };
        let receiver = Arc::new(Self {
            port,
            stop,
            worker: Some(worker),
            routes,
        });
        ports.insert(port, Arc::downgrade(&receiver));
        Ok(receiver)
    }

    pub(crate) fn allow(
        self: &Arc<Self>,
        peer: IpAddr,
        host: &Host,
        id: &str,
        preview: Option<&Preview>,
    ) -> Result<Admission> {
        let mut routes = self.routes.lock().unwrap();
        ensure!(!routes.contains_key(&peer), "DFile peer already active");
        let mut permit = Permit::anonymous(host);
        if let Some(preview) = preview {
            permit.task = Some(id.to_owned());
            let mut remaining = HashMap::new();
            for file in &preview.files {
                *remaining.entry(file.clone()).or_insert(0) += 1;
            }
            permit.state.get_mut().unwrap().remaining = Some(remaining);
        }
        let permit = Arc::new(permit);
        routes.insert(peer, permit.clone());
        Ok(Admission {
            receiver: self.clone(),
            peer,
            permit,
        })
    }
}

impl Drop for Receiver {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(worker) = self.worker.take() {
            let _ = worker.join();
        }
    }
}

pub(crate) struct Admission {
    receiver: Arc<Receiver>,
    peer: IpAddr,
    permit: Arc<Permit>,
}

impl Admission {
    pub(crate) fn completed(&self, preview: &Preview) -> Result<()> {
        let state = self.permit.state.lock().unwrap();
        if let Some(error) = &state.error {
            anyhow::bail!("{error}")
        }
        ensure!(
            state.count == preview.files.len() && state.bytes == preview.total,
            "connection closed before completion"
        );
        Ok(())
    }
}
impl Drop for Admission {
    fn drop(&mut self) {
        self.permit.active.store(false, Ordering::Release);
        self.receiver.routes.lock().unwrap().remove(&self.peer);
    }
}

/// Owns the direct LAN command and data listeners. Dropping the handle stops
/// accepting connections and releases the UDP socket once transfers exit.
pub struct Server {
    dtcp: u16,
    receiver: Arc<Receiver>,
    stop: Arc<AtomicBool>,
    listener: Option<JoinHandle<()>>,
}

impl Server {
    pub fn dtcp_port(&self) -> u16 {
        self.dtcp
    }
    pub fn dfile_port(&self) -> u16 {
        self.receiver.port
    }
}
impl Drop for Server {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(listener) = self.listener.take() {
            let _ = listener.join();
        }
    }
}

pub fn listen(host: Host, dtcp_port: u16, dfile_port: u16) -> Result<Server, String> {
    fn bind(host: Host, dtcp_port: u16, dfile_port: u16) -> Result<Server> {
        let listener = TcpListener::bind((Ipv4Addr::UNSPECIFIED, dtcp_port))?;
        let dtcp = listener.local_addr()?.port();
        listener.set_nonblocking(true)?;
        let receiver = Receiver::bind(&host, dfile_port)?;
        let stop = Arc::new(AtomicBool::new(false));
        let (quit, rx) = (stop.clone(), receiver.clone());
        let listener = thread::Builder::new()
            .name("DTCP LAN".into())
            .spawn(move || {
                while !quit.load(Ordering::Acquire) {
                    match listener.accept() {
                        Ok((cmd, _)) => {
                            let config = (host.config)();
                            if config["hidden"] == true || config["require_session"] == true {
                                continue;
                            }
                            let (host, rx) = (host.clone(), rx.clone());
                            let _ = thread::Builder::new().name("DTCP session".into()).spawn(
                                move || {
                                    if let Err(e) = dtcp::receive_lan(cmd, &host, rx) {
                                        (host.event)("transfer_error", json!(e.to_string()));
                                    }
                                },
                            );
                        }
                        Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                            thread::sleep(Duration::from_millis(25))
                        }
                        Err(_) => break,
                    }
                }
            })?;
        Ok(Server {
            dtcp,
            receiver,
            stop,
            listener: Some(listener),
        })
    }
    bind(host, dtcp_port, dfile_port).map_err(|e| e.to_string())
}
