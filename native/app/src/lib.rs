//! The desktop and the CLI share the same transport engine and decision queue.
pub mod discovery;
pub mod files;
mod peers;
mod wlan;

use hshare_common::{File, Host};
use hshare_session::Session;
use serde_json::{json, Value};
use std::{
    collections::{HashMap, VecDeque},
    hash::{Hash, Hasher},
    net::{SocketAddr, TcpStream},
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc, Arc, Mutex,
    },
    time::Duration,
};

type Result<T> = std::result::Result<T, String>;
fn s<'a>(v: &'a Value, k: &str) -> &'a str {
    v[k].as_str().unwrap_or_default()
}
fn port(v: &Value, k: &str) -> u16 {
    v[k].as_u64()
        .and_then(|n| n.try_into().ok())
        .unwrap_or_default()
}
fn now() -> String {
    chrono::Local::now().to_rfc3339()
}
pub fn summary(req: &Value, en: bool) -> String {
    let n = req["count"]
        .as_u64()
        .unwrap_or_else(|| req["files"].as_array().map_or(0, Vec::len) as u64);
    let noun = |n, zh: &str, one: &str, many: &str| {
        if en {
            format!("{n} {}", if n == 1 { one } else { many })
        } else {
            format!("{n} {zh}")
        }
    };
    if req["kind"] == "text" {
        return if en { "text" } else { "文字" }.into();
    }
    if n == 0 {
        return if en { "files" } else { "文件" }.into();
    }
    let m = &req["media"];
    let [images, videos, audio] =
        ["images", "videos", "audio"].map(|key| m[key].as_u64().unwrap_or_default());
    if images
        .checked_add(videos)
        .and_then(|v| v.checked_add(audio))
        != Some(n)
    {
        return noun(n, "个文件", "file", "files");
    }
    let mut parts = Vec::new();
    if images > 0 {
        parts.push(noun(images, "张图片", "picture", "pictures"));
    }
    if videos > 0 {
        parts.push(noun(videos, "个视频", "video", "videos"));
    }
    if audio > 0 {
        parts.push(noun(audio, "个音频", "audio file", "audio files"));
    }
    parts.join(if en { ", " } else { "、" })
}

fn upload_id() -> String {
    format!("s{}", uuid::Uuid::new_v4().simple())
}
// Discard the task itself immediately. A bounded set of opaque tokens keeps
// duplicate terminal events and late progress from recreating an old offer.
fn task_token(id: &str) -> u64 {
    let mut hasher = std::hash::DefaultHasher::new();
    id.hash(&mut hasher);
    hasher.finish()
}

#[derive(Default)]
struct Data {
    cfg: Value,
    peers: peers::Peers,
    tasks: Vec<Value>,
    closed: VecDeque<u64>,
    failure_tx: Option<mpsc::SyncSender<String>>,
    pending: Vec<Value>,
    answers: HashMap<String, mpsc::Sender<bool>>,
    status: Value,
    wlan_peers: Vec<Value>,
}
#[derive(Default)]
pub struct Core {
    data: Mutex<Data>,
    session: Mutex<Option<Arc<Session>>>,
    discovery: Mutex<Option<discovery::Discovery>>,
    incoming: Mutex<Option<hshare_transfer::Server>>,
    wlan: Mutex<Option<wlan::Network>>,
    subscribers: Mutex<Vec<mpsc::SyncSender<Value>>>,
    pub dirty: AtomicBool,
    stopped: AtomicBool,
    rescan: AtomicBool,
    working: AtomicBool,
    packing: AtomicBool,
    mode: Mutex<()>,
}

impl Core {
    pub fn new(mut cfg: Value) -> Arc<Self> {
        if s(&cfg, "summary").is_empty() {
            cfg["summary"] = json!(discovery::summary(&format!(
                "{}|{}",
                s(&cfg, "nickname"),
                s(&cfg, "device")
            )))
        }
        if s(&cfg, "udid").is_empty() {
            cfg["udid"] = json!(discovery::udid(s(&cfg, "summary")))
        }
        for k in [
            "hidden",
            "wlan",
            "english",
            "debug",
            "auto_accept",
            "require_session",
        ] {
            if cfg[k].is_null() {
                cfg[k] = json!(false)
            }
        }
        Arc::new(Self {
            data: Mutex::new(Data {
                cfg,
                status: json!({"Stage":"","Issue":"","Message":"","LAN":"","LANName":"","LANWaiting":false,"LANFailed":false,"LANAdapters":[],"LANAddresses":[]}),
                ..Data::default()
            }),
            ..Self::default()
        })
    }
    pub fn config(&self) -> Value {
        self.data.lock().unwrap().cfg.clone()
    }
    pub fn set(&self, k: &str, value: Value) {
        self.data.lock().unwrap().cfg[k] = value;
        self.mark()
    }
    pub fn peers(&self) -> Vec<Value> {
        let mut d = self.data.lock().unwrap();
        if d.cfg["wlan"] == true {
            d.wlan_peers.clone()
        } else {
            d.peers.list()
        }
    }
    /// Take mode and destinations under one lock. A phone's background CoAP
    /// announcements can enrich a later BLE match but are not a send target.
    pub fn desktop_status(&self) -> Value {
        let available = self.radio_info()["advertising_ready"] == true;
        let mut d = self.data.lock().unwrap();
        let mut status = d.status.clone();
        let peers = if d.cfg["wlan"] == true {
            d.wlan_peers.clone()
        } else {
            let mut peers = d.peers.list();
            let lan_only = d.cfg["backend"] == "desktop" && !available && d.cfg["hidden"] != true;
            peers.retain(|p| {
                p["Waiting"] != true
                    && (!lan_only
                        || s(p, "bleAddr").is_empty()
                        || peers::real(p)
                        || port(p, "udpPort") != 0)
            });
            peers
        };
        status["Peers"] = Value::Array(peers);
        self.with_activity(status)
    }
    pub fn tasks(&self) -> Vec<Value> {
        self.data.lock().unwrap().tasks.clone()
    }
    pub fn pending(&self) -> Vec<Value> {
        self.data.lock().unwrap().pending.clone()
    }
    pub fn radio_info(&self) -> Value {
        self.radio()
            .map(|r| r.info())
            .unwrap_or_else(|_| json!({"enabled":false}))
    }
    pub fn status(&self) -> Value {
        self.with_activity(self.data.lock().unwrap().status.clone())
    }
    fn with_activity(&self, mut v: Value) -> Value {
        v["Working"] = json!(self.working.load(Ordering::Acquire));
        v["Packing"] = json!(self.packing.load(Ordering::Acquire));
        v
    }
    fn radio(&self) -> Result<Arc<Session>> {
        self.session
            .lock()
            .unwrap()
            .clone()
            .ok_or_else(|| self.tr("蓝牙未就绪", "Bluetooth unavailable"))
    }
    pub fn subscribe(&self) -> mpsc::Receiver<Value> {
        let (tx, rx) = mpsc::sync_channel(256);
        self.subscribers.lock().unwrap().push(tx);
        rx
    }
    pub fn listen_for_failures(&self) -> mpsc::Receiver<String> {
        let (tx, rx) = mpsc::sync_channel(16);
        self.data.lock().unwrap().failure_tx = Some(tx);
        rx
    }
    pub fn mark(&self) {
        self.dirty.store(true, Ordering::Release)
    }
    pub fn tr(&self, zh: &str, en: &str) -> String {
        if self.data.lock().unwrap().cfg["english"] == true {
            en
        } else {
            zh
        }
        .to_string()
    }
    pub fn clear(&self, key: &str) {
        self.data.lock().unwrap().status[key] = json!("");
        self.mark()
    }
    pub fn host(self: &Arc<Self>) -> Host {
        let event = Arc::downgrade(self);
        let decide = event.clone();
        let config = event.clone();
        let peers = event.clone();
        Host {
            event: Arc::new(move |k, v| {
                if let Some(c) = event.upgrade() {
                    c.event(k, v)
                }
            }),
            decide: Arc::new(move |v| decide.upgrade().is_some_and(|c| c.ask(v))),
            config: Arc::new(move || config.upgrade().map(|c| c.config()).unwrap_or_default()),
            peers: Arc::new(move || peers.upgrade().map(|c| c.peers()).unwrap_or_default()),
        }
    }
    pub fn start(self: &Arc<Self>) -> Result<()> {
        let _guard = self.mode.lock().unwrap();
        let cfg = self.config();
        std::fs::create_dir_all(s(&cfg, "folder")).map_err(|e| e.to_string())?;
        if cfg["require_session"] != true && cfg["dtcp"] != -1 && cfg["dfile"] != -1 {
            let dt = port(&cfg, "dtcp");
            let df = port(&cfg, "dfile");
            match hshare_transfer::listen(
                self.host(),
                if dt == 0 { 57849 } else { dt },
                if df == 0 { 63127 } else { df },
            ) {
                Ok(server) => {
                    self.set("dtcp", json!(server.dtcp_port()));
                    self.set("dfile", json!(server.dfile_port()));
                    *self.incoming.lock().unwrap() = Some(server);
                }
                Err(e) => {
                    self.set("dtcp", json!(0));
                    self.set("dfile", json!(0));
                    self.event("error", json!(e))
                }
            }
        } else {
            self.set("dtcp", json!(0));
            self.set("dfile", json!(0))
        }
        self.set("dfile_port", self.config()["dfile"].clone());
        self.resume_discovery()?;
        if cfg["ble"] == true {
            self.start_radio();
        }
        self.mark();
        Ok(())
    }
    #[cfg(debug_assertions)]
    pub fn test_radio_only(self: &Arc<Self>) {
        self.start_radio()
    }
    fn start_radio(self: &Arc<Self>) {
        match Session::start(self.host()) {
            Ok(r) => *self.session.lock().unwrap() = Some(r),
            Err(e) => self.event("error", json!(e)),
        }
    }
    fn resume_discovery(self: &Arc<Self>) -> Result<()> {
        let mut discovery = self.discovery.lock().unwrap();
        if let Some(pc) = discovery.as_mut() {
            pc.resume_coap(self)
        } else {
            *discovery = Some(discovery::Discovery::start(self).map_err(|e| e.to_string())?)
        }
        Ok(())
    }
    pub fn shutdown(&self) {
        if self.stopped.swap(true, Ordering::AcqRel) {
            return;
        }
        let _guard = self.mode.lock().unwrap();
        self.data.lock().unwrap().answers.clear();
        let lan = self.wlan.lock().unwrap().take();
        drop(lan);
        self.discovery.lock().unwrap().take();
        let radio = self.session.lock().unwrap().take();
        if let Some(r) = radio {
            r.stop();
        }
        self.incoming.lock().unwrap().take();
    }
    fn publish(&self, kind: &str, v: &Value) {
        let mut subs = self.subscribers.lock().unwrap();
        if subs.is_empty() {
            return;
        }
        let msg = json!({"kind":kind,"time":now(),"message":v.as_str().unwrap_or(""),"data":v});
        subs.retain(|tx| {
            !matches!(
                tx.try_send(msg.clone()),
                Err(mpsc::TrySendError::Disconnected(_))
            )
        })
    }
    pub fn event(&self, kind: &str, v: Value) {
        let mut event = kind;
        {
            let mut data = self.data.lock().unwrap();
            let en = data.cfg["english"] == true;
            let mut failure = None;
            match kind {
                "peer" => {
                    if data.cfg["wlan"] == true {
                        return;
                    }
                    if data.peers.update(v.clone()) {
                        event = "device_found"
                    }
                }
                "task" => {
                    let id = s(&v, "id");
                    if id.is_empty() {
                        return;
                    }
                    let token = task_token(id);
                    if data.closed.contains(&token) {
                        return;
                    }
                    let pos = data.tasks.iter().position(|t| t["id"] == id);
                    event = match s(&v, "state") {
                        "done" => "done",
                        "rejected" | "canceled" => "reject",
                        "error" => "error",
                        "accepted" => "accept",
                        _ => "progress",
                    };
                    if matches!(event, "done" | "reject" | "error") {
                        let outgoing = pos.is_some_and(|i| data.tasks[i]["direction"] == "send");
                        if let Some(i) = pos {
                            data.tasks.remove(i);
                        }
                        data.answers.remove(id);
                        data.pending.retain(|p| p["id"] != id);
                        if data.closed.len() == 256 {
                            data.closed.pop_front();
                        }
                        data.closed.push_back(token);
                        data.status["Stage"] = json!("");
                        if event == "error" && !outgoing {
                            failure = Some(s(&v, "error"));
                        }
                    } else {
                        let i = match pos {
                            Some(i) => i,
                            None if v["direction"].is_null() && v["state"].is_null() => return,
                            None => {
                                data.tasks.push(json!({"id":id,"direction":"recv","files":[],"kind":"file","state":"pending","peerName":"","started":now(),"done":0,"bytes":0}));
                                data.tasks.len() - 1
                            }
                        };
                        for (k, value) in v.as_object().unwrap() {
                            data.tasks[i][k] = value.clone()
                        }
                    }
                }
                "transfer_error" => {
                    let reason = v.as_str().unwrap_or_default();
                    if reason.contains("rejected by user") {
                        return;
                    }
                    data.status["Stage"] = json!("");
                    failure = Some(reason);
                    event = "error";
                }
                "stage" => data.status["Stage"] = v.clone(),
                "text" => {
                    let sequence = data.status["MessageSequence"].as_u64().unwrap_or_default();
                    data.status["MessageSequence"] = json!(sequence.wrapping_add(1));
                    data.status["Message"] = v.clone();
                }
                "error" => data.status["Issue"] = v.clone(),
                _ => {}
            }
            if let (Some(tx), Some(reason)) = (&data.failure_tx, failure) {
                let msg = if reason.is_empty() {
                    if en {
                        "Transfer interrupted"
                    } else {
                        "传输中断"
                    }
                } else {
                    reason
                };
                let _ = tx.try_send(msg.chars().take(450).collect());
            }
        }
        self.publish(event, &v);
        if event != "log" {
            self.mark()
        }
    }
    fn ask(&self, request: Value) -> bool {
        let id = s(&request, "id").to_owned();
        let (tx, rx) = mpsc::channel();
        {
            let mut d = self.data.lock().unwrap();
            if self.stopped.load(Ordering::Acquire)
                || id.is_empty()
                || d.answers.contains_key(&id)
                || d.closed.contains(&task_token(&id))
            {
                return false;
            }
            if d.cfg["auto_accept"] == true {
                return true;
            }
            d.answers.insert(id.clone(), tx);
            d.pending.push(request.clone());
        }
        self.event("incoming", request);
        let result = rx
            .recv_timeout(Duration::from_secs(if id.starts_with("hr:") {
                45
            } else {
                60
            }))
            .unwrap_or(false);
        let mut d = self.data.lock().unwrap();
        d.answers.remove(&id);
        d.pending.retain(|p| p["id"] != id);
        self.mark();
        result
    }
    pub fn decide(&self, id: &str, accept: bool) -> Result<()> {
        let expired = self.tr("接收请求已结束", "Request expired.");
        let mut d = self.data.lock().unwrap();
        let tx = d.answers.remove(id).ok_or_else(|| expired.clone())?;
        d.pending.retain(|p| p["id"] != id);
        self.mark();
        tx.send(accept).map_err(|_| expired)
    }
    pub fn allow(&self, enabled: bool) {
        self.set("auto_accept", json!(enabled));
        if enabled {
            for p in self.pending() {
                let _ = self.decide(s(&p, "id"), true);
            }
        }
    }
    pub fn configure(&self, backend: &str, mode: &str, stack: &str) -> Result<()> {
        self.radio()?.configure(backend, mode, stack)
    }
    pub fn recheck(&self) -> Result<()> {
        self.radio()?.refresh()
    }
    pub fn switch(&self, choice: &str, conflict: bool) -> Result<()> {
        let _guard = self.mode.try_lock().map_err(|_| "Busy")?;
        if self.config()["wlan"] == true {
            return Err(self.tr("请先切回 WLAN 直连", "Switch to Wi-Fi Direct first."));
        }
        let radio = self.radio()?;
        radio.apply(choice, conflict)?;
        self.set("choice", json!(choice));
        Ok(())
    }
    pub fn visibility(&self, hidden: bool) -> Result<()> {
        let _guard = self.mode.try_lock().map_err(|_| "Busy")?;
        let c = self.config();
        if c["wlan"] == true || !self.pending().is_empty() {
            return Err(self.tr(
                "请先结束传输并切回 WLAN 直连",
                "Finish the transfer and switch to Wi-Fi Direct first.",
            ));
        }
        if hidden {
            self.set("hidden", json!(true))
        }
        if let Ok(r) = self.radio() {
            r.set_hidden(hidden, s(&c, "choice"), c["conflict"] == true)?
        }
        self.set("hidden", json!(hidden));
        self.rescan.store(true, Ordering::Release);
        Ok(())
    }
    pub fn discover(&self) -> Result<()> {
        if let Some(w) = self.wlan.lock().unwrap().as_ref() {
            return self.refresh_networks(w);
        }
        self.data
            .lock()
            .unwrap()
            .peers
            .rescan(std::time::Instant::now());
        self.rescan.store(true, Ordering::Release);
        self.radio()?.discover_now()
    }
    fn resolve(&self, target: &str) -> Result<Value> {
        let list = self.peers();
        if let Some(p) = list.iter().find(|p| p["Key"] == target) {
            return Ok(p.clone());
        }
        if self.config()["require_session"] != true && !target.trim().is_empty() {
            for fields in [
                &["summary", "udid", "bleSummary", "bleAddr"][..],
                &["nickname", "btname"],
            ] {
                if let Some(p) = list
                    .iter()
                    .find(|p| fields.iter().any(|k| s(p, k).eq_ignore_ascii_case(target)))
                {
                    return Ok(p.clone());
                }
            }
            let mut matches = list.into_iter().filter(|p| {
                ["nickname", "summary", "btname", "bleSummary"]
                    .iter()
                    .any(|k| s(p, k).to_lowercase().contains(&target.to_lowercase()))
            });
            if let Some(p) = matches.next() {
                if matches.next().is_none() {
                    return Ok(p);
                }
            }
        }
        Err(self.tr(
            "设备已离线，请重新选择",
            "Device offline. Select another device.",
        ))
    }
    fn destination(&self, target: &str) -> Result<Value> {
        let peer = self.resolve(target)?;
        if peer["Waiting"] == true {
            return Err(self.tr("请等待蓝牙发现后再发送", "Wait for Bluetooth discovery."));
        }
        Ok(peer)
    }
    pub fn send(
        self: &Arc<Self>,
        target: &str,
        items: &[files::Selection],
        text: Option<&str>,
    ) -> Result<String> {
        self.send_report(target, items, text)
            .map(|v| s(&v, "id").to_owned())
    }
    /// Return the receipt directly to the caller, without keeping it in task state.
    pub fn send_report(
        self: &Arc<Self>,
        target: &str,
        items: &[files::Selection],
        text: Option<&str>,
    ) -> Result<Value> {
        let _guard = self
            .mode
            .try_lock()
            .map_err(|_| self.tr("已有发送任务正在进行", "A transfer is already in progress."))?;
        let peer = self.destination(target)?;
        let wlan = self.config()["wlan"] == true;
        if text.is_some() && wlan {
            return Err(self.tr("同 WLAN 仅支持文件传输", "Same WLAN supports files only."));
        }
        if text.is_some_and(|v| v.trim().is_empty()) {
            return Err(self.tr("请输入文字", "Enter some text."));
        }
        if items.is_empty() && text.is_none() {
            return Err(self.tr("请先添加文件或文件夹", "Add files or folders first."));
        }
        self.working.store(true, Ordering::Release);
        self.packing.store(
            text.is_none() && items.iter().any(|i| i.directory),
            Ordering::Release,
        );
        self.mark();
        let result = (|| {
            let prepared = if let Some(t) = text {
                Ok(files::Prepared::text(t))
            } else {
                files::Prepared::new(items)
            };
            self.packing.store(false, Ordering::Release);
            self.mark();
            let prepared = prepared.map_err(|e| e.to_string())?;
            let files = &prepared.files;
            let d = self.destination(s(&peer, "Key"))?;
            let id = if wlan {
                format!("hs:{}", upload_id())
            } else {
                upload_id()
            };
            let total: u64 = files.iter().map(|f| f.size).sum();
            self.event("task",json!({"id":id,"peer":d["summary"],"peerName":d["nickname"],"direction":"send","kind":if text.is_some(){"text"}else{"file"},"files":files.iter().map(|f|&f.name).collect::<Vec<_>>(),"bytes":total,"state":"pending"}));
            let result = if wlan {
                self.send_wlan(&id, &d, files)
            } else {
                self.transmit(&id, &d, files, text)
            };
            if let Err(reason) = result {
                self.event("task",json!({"id":id,"state":if reason.contains("rejected")||reason.contains("declined"){"rejected"}else{"error"},"error":reason}));
                return Err(reason);
            }
            self.event("task", json!({"id":id,"done":total,"state":"done"}));
            Ok(
                json!({"id":id,"files":files.iter().map(|f|&f.name).collect::<Vec<_>>(),"peerName":d["nickname"],"done":total}),
            )
        })();
        self.working.store(false, Ordering::Release);
        self.mark();
        result
    }
    fn transmit(
        self: &Arc<Self>,
        id: &str,
        d: &Value,
        files: &[File],
        text: Option<&str>,
    ) -> Result<()> {
        let ble = !s(d, "bleAddr").is_empty();
        let route = if ble {
            peers::direct(d, &self.peers())
        } else {
            peers::real(d).then(|| d.clone())
        };
        if let Some(route) = route {
            let addr = SocketAddr::new(
                s(&route, "ip").parse().map_err(|_| "Invalid address")?,
                port(&route, "dtcpPort"),
            );
            match TcpStream::connect_timeout(
                &addr,
                Duration::from_millis(if ble { 1200 } else { 10000 }),
            ) {
                Ok(cmd) => {
                    return hshare_transfer::send_lan(
                        cmd,
                        port(&route, "dfilePort"),
                        files,
                        |done, _| {
                            self.event("task", json!({"id":id,"state":"running","done":done}))
                        },
                    )
                }
                Err(e) if !ble => return Err(e.to_string()),
                _ => {}
            }
        }
        if ble {
            let cfg = self.config();
            if cfg["backend"] == "desktop"
                && cfg["hidden"] != true
                && self.radio_info()["advertising_ready"] != true
            {
                if port(d, "udpPort") == 0 {
                    return Err(self.tr(
                        "蓝牙广播不可用，请改用同 WLAN。",
                        "Bluetooth advertising is unavailable. Try Same WLAN.",
                    ));
                }
            } else {
                return self.radio()?.send(d.clone(), id, files);
            }
        }
        let addr = SocketAddr::new(
            s(d, "ip").parse().map_err(|_| "Invalid IP")?,
            port(d, "port"),
        );
        let cmd = TcpStream::connect_timeout(&addr, Duration::from_secs(10))
            .map_err(|e| e.to_string())?;
        hshare_transfer::send_legacy(cmd, &self.host(), id, s(d, "summary"), files, text)
    }
}

impl Core {
    pub fn busy(&self) -> bool {
        self.working.load(Ordering::Acquire) || self.radio().is_ok_and(|r| r.busy())
    }
    pub fn set_profile(&self, nickname: &str, device: &str, folder: &std::path::Path) {
        let mut d = self.data.lock().unwrap();
        d.cfg["device"] = json!(device);
        d.cfg["nickname"] = json!(nickname);
        d.cfg["folder"] = json!(folder);
        self.mark()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{net::TcpListener, thread};

    fn node(name: &str, dir: &std::path::Path) -> Arc<Core> {
        Core::new(
            json!({"device":name,"nickname":name,"folder":dir,"type":3,"require_session":true,"english":true}),
        )
    }
    #[test]
    fn terminal_tasks_are_discarded_and_failure_is_delivered_once() {
        let c = Core::new(json!({}));
        let errors = c.listen_for_failures();
        for state in ["done", "error", "rejected", "canceled"] {
            c.event(
                "task",
                json!({"id":state,"direction":"recv","state":"pending","files":["private.jpg"]}),
            );
            assert_eq!(c.tasks().len(), 1);
            for _ in 0..2 {
                c.event(
                    "task",
                    json!({"id":state,"state":state,"error":"disk full"}),
                );
            }
            c.event("task", json!({"id":state,"state":"running","done":42}));
            assert!(c.tasks().is_empty());
            assert_eq!(c.status()["Issue"], "");
            assert_eq!(c.status()["Stage"], "");
        }
        assert_eq!(errors.try_iter().collect::<Vec<_>>(), ["disk full"]);
    }
    #[test]
    fn request_is_single_use_and_withdrawal_wins() {
        let dir = tempfile::tempdir().unwrap();
        let c = node("PC", dir.path());
        let events = c.subscribe();
        let host = c.host();
        let ask = thread::spawn(move || {
            (host.decide)(json!({"id":"first","kind":"text","peer":"phone"}))
        });
        assert_eq!(
            events.recv_timeout(Duration::from_secs(3)).unwrap()["kind"],
            "incoming"
        );
        c.event("task", json!({"id":"first","state":"canceled"}));
        assert!(!ask.join().unwrap());
        assert!(c.pending().is_empty());
        assert!(c.decide("first", true).is_err());
        c.event("task", json!({"id":"first","state":"running","done":3}));
        assert!(c.tasks().is_empty());
        c.allow(true);
        assert!(!c.ask(json!({"id":"first"})));
        assert!(c.ask(json!({"id":"second"})));
        c.shutdown()
    }
    #[test]
    fn companion_port_survives_late_share_beacon_and_text_reaches_recipient() {
        let dir = tempfile::tempdir().unwrap();
        let a = node("Sender", dir.path());
        let b = node("Receiver", dir.path());
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        b.set("tcp", json!(listener.local_addr().unwrap().port()));
        b.set("udp", json!(16777));
        let mut peer = discovery::info(&b.config());
        peer["ip"] = json!("127.0.0.1");
        a.event("peer", peer);
        a.event(
            "peer",
            json!({"nickname":"Receiver","summary":"synthetic","ip":"127.0.0.1","port":16778}),
        );
        let events = b.subscribe();
        let host = b.host();
        let worker = thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            hshare_transfer::receive_legacy(stream, &host).unwrap()
        });
        let key = a.peers()[0]["Key"].as_str().unwrap().to_string();
        let sender = thread::spawn(move || a.send(&key, &[], Some("互传测试")).unwrap());
        loop {
            let event = events.recv_timeout(Duration::from_secs(5)).unwrap();
            if event["kind"] == "incoming" {
                let id = s(&event["data"], "id");
                assert_eq!(b.pending().len(), 1);
                b.decide(id, true).unwrap();
                assert!(b.decide(id, true).is_err());
                break;
            }
        }
        sender.join().unwrap();
        worker.join().unwrap();
        assert_eq!(b.status()["Message"], "互传测试");
        assert!(b.pending().is_empty());
        assert!(b.tasks().is_empty());
    }
}
