use super::*;
use hshare_lan::engine;
use sha2::{Digest, Sha256};
use std::{fs, path::Path, thread, time::Instant};
use tokio::sync::mpsc as commands;

type Reply = Arc<Mutex<Option<mpsc::Sender<Result<()>>>>>;
pub(super) struct Network {
    tx: Option<commands::Sender<Value>>,
    reply: Reply,
    worker: Option<thread::JoinHandle<()>>,
    reader: Option<thread::JoinHandle<()>>,
}
fn selected(names: &[String]) -> Vec<Value> {
    let available = hshare_common::networks();
    names
        .iter()
        .filter_map(|name| available.iter().find(|a| a["Name"] == *name).cloned())
        .collect()
}
impl Network {
    fn start(core: &Arc<Core>, names: Vec<String>) -> Result<Self> {
        let (tx, rx) = commands::channel(32);
        let (send, events) = mpsc::sync_channel(128);
        let cfg = core.config();
        let config = json!({"name":cfg["device"],"folder":cfg["folder"],"identity":Path::new(s(&cfg,"cache")).join("nekodrop/huawei/identity.pem")});
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .map_err(|e| e.to_string())?;
        let worker = thread::spawn(move || {
            let events = Arc::new(engine::Events(send));
            if let Err(e) = runtime.block_on(engine::run(config, rx, events.clone())) {
                let _ = events
                    .0
                    .send(json!({"event":"exit","reason":e.to_string()}));
            }
        });
        let ready = events
            .recv_timeout(Duration::from_secs(10))
            .map_err(|e| e.to_string())?;
        if ready["event"] != "ready" {
            return Err(format!("WLAN: {}", s(&ready, "reason")));
        }
        let reply: Reply = Arc::default();
        let out = reply.clone();
        let weak = tx.downgrade();
        let core = core.clone();
        let reader = thread::spawn(move || {
            let mut refresh = Instant::now() + Duration::from_secs(2);
            loop {
                if Instant::now() >= refresh {
                    let Some(tx) = weak.upgrade() else { break };
                    let _ = tx.try_send(json!({"do":"networks","nets":selected(&names)}));
                    refresh = Instant::now() + Duration::from_secs(2)
                }
                match events.recv_timeout(Duration::from_millis(500)) {
                    Err(mpsc::RecvTimeoutError::Timeout) => continue,
                    Err(_) => break,
                    Ok(e) => core.network_event(e, &out, &weak),
                }
            }
            if let Some(reply) = out.lock().unwrap().take() {
                let _ = reply.send(Err("WLAN stopped".into()));
            }
            core.network_closed()
        });
        Ok(Self {
            tx: Some(tx),
            reply,
            worker: Some(worker),
            reader: Some(reader),
        })
    }
    fn command(&self, v: Value) -> Result<()> {
        self.tx
            .as_ref()
            .unwrap()
            .try_send(v)
            .map_err(|e| e.to_string())
    }
    pub(super) fn discover(&self, networks: Vec<Value>) -> Result<()> {
        self.command(json!({"do":"networks","nets":networks}))?;
        self.command(json!({"do":"config","values":{"discoverable":true}}))?;
        self.command(json!({"do":"look","on":true}))
    }
}
impl Drop for Network {
    fn drop(&mut self) {
        self.tx.take();
        if let Some(t) = self.reader.take() {
            let _ = t.join();
        }
        if let Some(t) = self.worker.take() {
            let _ = t.join();
        }
    }
}

impl Core {
    pub(super) fn refresh_networks(&self, network: &Network) -> Result<()> {
        let names: Vec<String> = serde_json::from_value(self.status()["LANAdapters"].clone())
            .map_err(|e| e.to_string())?;
        network.discover(selected(&names))
    }
    fn network_closed(&self) {
        let interrupted = {
            let mut d = self.data.lock().unwrap();
            d.status["LANFailed"] = json!(true);
            d.wlan_peers.clear();
            d.tasks
                .iter()
                .filter(|t| {
                    s(t, "id").starts_with("hr:")
                        && matches!(s(t, "state"), "pending" | "accepted" | "running")
                })
                .map(|t| t["id"].clone())
                .collect::<Vec<_>>()
        };
        for id in interrupted {
            let error = self.tr("同 WLAN 连接已断开", "Same WLAN disconnected.");
            self.event("task", json!({"id":id,"state":"error","error":error}));
        }
        self.mark()
    }
    pub fn set_networks(self: &Arc<Self>, names: Vec<String>) -> Result<()> {
        let _guard = self.mode.try_lock().map_err(|_| "Busy")?;
        self.apply_networks(names, false)
    }
    // A profile change must replace the old worker even while its adapters
    // are offline. The reader will resume on the same selection on reconnect.
    pub fn restart_networks(self: &Arc<Self>) -> Result<()> {
        let _guard = self.mode.try_lock().map_err(|_| "Busy")?;
        let names = serde_json::from_value(self.status()["LANAdapters"].clone())
            .map_err(|e| e.to_string())?;
        self.apply_networks(names, true)
    }
    fn apply_networks(self: &Arc<Self>, names: Vec<String>, restart: bool) -> Result<()> {
        let cfg = self.config();
        if !names.is_empty() && cfg["hidden"] == true {
            return Err(self.tr("请先开启所有人可发现，同 WLAN 分享会公开设备名称",
                "Allow everyone to discover this PC first. Same WLAN sharing makes its name visible."));
        }
        if names.len() > 16
            || names
                .iter()
                .enumerate()
                .any(|(i, n)| n.trim().is_empty() || names[..i].contains(n))
        {
            return Err(self.tr("请重新选择网卡", "Select the adapters again."));
        }
        let networks = selected(&names);
        if !restart && names.len() != networks.len() {
            return Err(self.tr(
                "所选网络已断开，请刷新网卡列表",
                "Network disconnected. Refresh the adapter list.",
            ));
        }
        if !self.pending().is_empty()
            || self
                .tasks()
                .iter()
                .any(|t| matches!(s(t, "state"), "pending" | "running" | "accepted"))
        {
            return Err(self.tr("请等待传输完成", "Wait for the transfer to finish."));
        }
        let old = self.wlan.lock().unwrap().take();
        drop(old);
        if cfg["wlan"] != true && !names.is_empty() {
            if let Ok(r) = self.radio() {
                r.pause()?
            }
            if let Some(pc) = self.discovery.lock().unwrap().as_mut() {
                pc.pause_coap(self)
            }
        }
        {
            let mut d = self.data.lock().unwrap();
            d.peers = peers::Peers::default();
            d.wlan_peers.clear();
            d.cfg["wlan"] = json!(!names.is_empty());
            d.status["LANName"] = cfg["device"].clone();
            d.status["LAN"] = json!(names.join(if cfg["english"] == true { ", " } else { "、" }));
            d.status["LANAdapters"] = json!(names);
            d.status["LANAddresses"] = json!([]);
            d.status["LANWaiting"] = json!(!names.is_empty());
            d.status["LANFailed"] = json!(false);
        }
        self.mark();
        if !names.is_empty() {
            let result = Network::start(self, names).and_then(|n| {
                n.discover(networks)?;
                *self.wlan.lock().unwrap() = Some(n);
                Ok(())
            });
            if result.is_ok() {
                return result;
            }
            self.restore()?;
            return result;
        }
        self.restore()
    }
    fn restore(self: &Arc<Self>) -> Result<()> {
        {
            let mut d = self.data.lock().unwrap();
            d.cfg["wlan"] = json!(false);
            for key in ["LAN", "LANName", "Stage"] {
                d.status[key] = json!("")
            }
            for key in ["LANFailed", "LANWaiting"] {
                d.status[key] = json!(false)
            }
            for key in ["LANAdapters", "LANAddresses"] {
                d.status[key] = json!([])
            }
        }
        let cfg = self.config();
        self.resume_discovery()?;
        if let Ok(r) = self.radio() {
            r.resume(s(&cfg, "choice"), cfg["conflict"] == true)?
        }
        self.mark();
        Ok(())
    }
    fn network_event(self: &Arc<Self>, e: Value, out: &Reply, tx: &commands::WeakSender<Value>) {
        let id = s(&e, "id").to_owned();
        match s(&e, "event") {
            "broadcast" => {
                let warning = self.tr(
                    "部分网卡无法发送局域网广播，请检查连接和防火墙设置",
                    "Some adapters cannot broadcast. Check your connection and firewall.",
                );
                let mut d = self.data.lock().unwrap();
                if e["failed"] == true {
                    d.status["Issue"] = json!(warning)
                } else if d.status["Issue"] == warning {
                    d.status["Issue"] = json!("")
                }
            }
            "networks" => {
                let waiting = e["addresses"].as_array().is_none_or(|a| a.is_empty());
                let msg = if waiting {
                    self.tr(
                        "等待所选网卡恢复连接",
                        "Waiting for the selected adapters to reconnect",
                    )
                } else {
                    self.tr("正在查找局域网设备", "Looking for devices on this network")
                };
                let mut d = self.data.lock().unwrap();
                d.status["LANAddresses"] = e["addresses"].clone();
                d.status["LANWaiting"] = json!(waiting);
                d.status["Stage"] = json!(msg);
            }
            "peer" | "peer_gone" if id.starts_with("hw:") => {
                let mut d = self.data.lock().unwrap();
                d.wlan_peers.retain(|p| p["Key"] != id);
                if e["event"] == "peer" {
                    let kind = s(&e, "model");
                    d.wlan_peers.push(json!({"Key":id,"nickname":e["name"],"Uncertain":e["uncertain"],"Local":e["local"],"deviceType":if kind.ends_with("computer"){3}else if kind.ends_with("tablet"){5}else{0}}));
                    d.wlan_peers.sort_by(|a, b| s(a, "Key").cmp(s(b, "Key")))
                }
            }
            "asked" if id.starts_with("hr:") => {
                let count = e["files"].as_array().map_or(0, Vec::len);
                let label = self.tr(
                    &format!("{count} 个文件（确认后显示文件名）"),
                    &format!("Files: {count} (names shown after acceptance)"),
                );
                self.event("task",json!({"id":id,"direction":"recv","peerName":e["sender"],"files":[label],"bytes":e["total"],"state":"pending","expected":count}));
                let core = self.clone();
                let tx = tx.clone();
                thread::spawn(move || {
                    let yes=core.ask(json!({"id":id,"peer":e["sender"],"kind":"file","files":[label],"size":e["total"]}));
                    if let Some(tx) = tx.upgrade() {
                        if core
                            .tasks()
                            .iter()
                            .any(|t| t["id"] == id && t["state"] == "pending")
                        {
                            core.event(
                                "task",
                                json!({"id":id,"state":if yes{"accepted"}else{"rejected"}}),
                            );
                            let _ = tx.blocking_send(json!({"do":"answer","id":id,"accept":yes}));
                        }
                    }
                });
            }
            "incoming" => self.event("task", json!({"id":id,"state":"running","done":e["done"]})),
            "lost" => {
                let reason = self.network_error(s(&e, "reason"));
                if self.tasks().iter().any(|t| t["id"] == id) {
                    self.event("task", json!({"id":id,"state":"error","error":reason}));
                } else {
                    self.event("error", json!(reason));
                }
            }
            "stored" => {
                let Some(task) = self.tasks().into_iter().find(|t| t["id"] == id) else {
                    return;
                };
                let names = e["names"].as_array().cloned().unwrap_or_default();
                if names.is_empty() || (task["expected"] != 999 && task["expected"] != names.len())
                {
                    self.event(
                        "task",
                        json!({"id":id,"state":"error","error":"Unexpected receive result"}),
                    );
                    return;
                }
                self.event(
                    "task",
                    json!({"id":id,"files":names,"state":"done","done":task["bytes"]}),
                );
                if names.len() == 1 {
                    let file = Path::new(names[0].as_str().unwrap_or_default());
                    if file.components().count() == 1 && file.file_name().is_some() {
                        let path = Path::new(s(&self.config(), "folder")).join(file);
                        let core = self.clone();
                        thread::spawn(move || {
                            core.hash_file(&id, &path, task["bytes"].as_u64().unwrap_or(0))
                        });
                    }
                }
            }
            "send" => {
                let r = match s(&e, "state") {
                    "asking" => {
                        return self.event(
                            "stage",
                            json!(self.tr(
                                "同 WLAN · 等待手机确认",
                                "Same WLAN · Waiting for phone confirmation"
                            )),
                        )
                    }
                    "sending" => {
                        return self
                            .event("task", json!({"id":id,"state":"running","done":e["done"]}))
                    }
                    "sent"
                        if e["allFilesSent"] == true
                            && e["done"] == e["total"]
                            && self
                                .tasks()
                                .iter()
                                .any(|t| t["id"] == id && t["bytes"] == e["total"]) =>
                    {
                        Ok(())
                    }
                    "declined" => Err("declined".into()),
                    "failed" => Err(self.network_error(s(&e, "reason"))),
                    _ => Err("Unexpected transfer result".into()),
                };
                if let Some(reply) = out.lock().unwrap().take() {
                    let _ = reply.send(r);
                }
            }
            "exit" => self.event("error", e["reason"].clone()),
            _ => {}
        }
        self.mark()
    }
    fn network_error(&self, reason: &str) -> String {
        match reason {
            "busy" => self.tr(
                "局域网已有传输任务",
                "Another WLAN transfer is in progress.",
            ),
            "peer_gone" => self.tr("设备已离线，请重新搜索", "Device offline. Scan again."),
            "cancelled" => self.tr(
                "传输已取消或确认超时",
                "Transfer cancelled or confirmation timed out.",
            ),
            _ => format!(
                "{} · {reason:.200}",
                self.tr("局域网分享失败", "WLAN sharing failed")
            ),
        }
    }
    pub(super) fn send_wlan(&self, id: &str, d: &Value, files: &[File]) -> Result<()> {
        let (tx, rx) = mpsc::channel();
        {
            let lan = self.wlan.lock().unwrap();
            let w = lan.as_ref().ok_or("WLAN offline")?;
            *w.reply.lock().unwrap() = Some(tx);
            w.command(json!({"do":"send","peer":d["Key"],"id":id,"files":files.iter().map(|f|&f.path).collect::<Vec<_>>()}))?;
        }
        loop {
            match rx.recv_timeout(Duration::from_secs(1)) {
                Ok(r) => return r,
                Err(mpsc::RecvTimeoutError::Timeout) if !self.stopped.load(Ordering::Acquire) => {
                    continue
                }
                _ => return Err("WLAN stopped".into()),
            }
        }
    }
    pub(super) fn hash_file(&self, id: &str, path: &Path, size: u64) {
        use std::io::Read;
        let Ok(mut file) = fs::File::open(path) else {
            return;
        };
        let Ok(modified) = file.metadata().and_then(|m| m.modified()) else {
            return;
        };
        let mut h = Sha256::new();
        let mut buf = vec![0u8; 256 << 10];
        let mut total = 0u64;
        loop {
            match file.read(&mut buf) {
                Ok(0) => break,
                Ok(n) => {
                    h.update(&buf[..n]);
                    total += n as u64;
                }
                Err(_) => return,
            }
        }
        if total != size || file.metadata().and_then(|m| m.modified()).ok() != Some(modified) {
            return;
        }
        let hash = hex::encode(h.finalize());
        let mut d = self.data.lock().unwrap();
        let Some(i) = d.tasks.iter().position(|t| t["id"] == id) else {
            return;
        };
        d.tasks[i]["sha256"] = json!(hash);
        let dir = d.tasks[i]["direction"].clone();
        let mut found = false;
        for t in &mut d.tasks {
            if t["direction"] != dir && t["state"] == "done" && t["sha256"] == hash {
                found = true;
                t["contentMatch"] = json!(true)
            }
        }
        d.tasks[i]["contentMatch"] = json!(found);
        self.mark()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn hidden_or_invalid_selection_never_starts_advertising() {
        let c = Core::new(json!({"hidden":true,"english":true}));
        assert!(c
            .set_networks(vec!["WLAN".into()])
            .unwrap_err()
            .contains("discover"));
        c.set("hidden", json!(false));
        for names in [vec!["WLAN".into(), "WLAN".into()], vec!["".into()]] {
            assert!(c.set_networks(names).unwrap_err().contains("Select"));
        }
        assert_eq!(c.config()["wlan"], false);
        assert!(c.wlan.lock().unwrap().is_none());
    }
    #[test]
    fn wlan_ignores_late_ble_and_removes_lost_peers_and_offers() {
        let c = Core::new(json!({"wlan":true}));
        let out = Reply::default();
        let (tx, _) = commands::channel(1);
        let notify = |e| c.network_event(e, &out, &tx.downgrade());
        c.event("peer", json!({"summary":"ble","bleAddr":"01"}));
        notify(
            json!({"event":"peer","id":"hw:1","model":"Huawei phone","name":"Phone","uncertain":true}),
        );
        let peers = c.desktop_status()["Peers"].clone();
        assert_eq!(peers.as_array().unwrap().len(), 1);
        assert_eq!(peers[0]["Uncertain"], true);
        notify(json!({"event":"peer_gone","id":"hw:1"}));
        assert!(c.peers().is_empty());
        notify(json!({"event":"lost","id":"hr:early","reason":"peer_gone"}));
        assert!(c.tasks().is_empty());
        c.event("task", json!({"id":"hr:1","state":"running"}));
        c.network_closed();
        assert_eq!(c.tasks()[0]["state"], "error");
        c.set("wlan", json!(false));
        assert!(c.peers().is_empty());
    }
    #[test]
    fn switch_releases_udp_and_keeps_pc_listener() {
        // No adapters selected: open the actual LAN engine without advertising.
        let home = tempfile::tempdir().unwrap();
        let c = Core::new(
            json!({"folder":home.path().join("inbox"),"cache":home.path(),"device":"PC","nickname":"PC","type":3,"hidden":true,"coap":true,"ble":false,"require_session":true,"tcp":0,"udp":0}),
        );
        c.start().unwrap();
        let port = c.config()["tcp"].clone();
        assert_eq!(c.config()["coap_active"], true);
        for _ in 0..2 {
            c.discovery.lock().unwrap().as_mut().unwrap().pause_coap(&c);
            assert_eq!(c.config()["coap_active"], false);
            c.set("wlan", json!(true));
            let net = Network::start(&c, vec![]).unwrap();
            net.command(json!({"do":"networks","nets":[]})).unwrap();
            *c.wlan.lock().unwrap() = Some(net);
            c.set_networks(vec![]).unwrap();
            assert_eq!(c.config()["tcp"], port);
            assert_eq!(c.config()["coap_active"], true);
            assert_eq!(c.status()["LANFailed"], false);
            assert!(!c.config()["wlan"].as_bool().unwrap());
        }
        c.shutdown();
        // A profile edit while the selected adapter is unplugged replaces
        // the worker without falling back to advertising on other adapters.
        let offline = Core::new(
            json!({"folder":home.path().join("inbox"),"cache":home.path(),
            "device":"PC","nickname":"PC","wlan":true,"ble":false}),
        );
        offline.data.lock().unwrap().status["LANAdapters"] = json!(["test-disconnected-adapter"]);
        offline.restart_networks().unwrap();
        let updated = home.path().join("updated");
        offline.set_profile("New", "New", &updated);
        offline.restart_networks().unwrap();
        assert!(updated.is_dir());
        assert_eq!(offline.status()["LANName"], "New");
        assert_eq!(offline.status()["LANWaiting"], true);
        offline.shutdown();
    }
}
