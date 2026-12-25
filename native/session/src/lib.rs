// SPDX-License-Identifier: GPL-3.0-only
//! Wi-Fi Direct session owner. The operation lock spans a complete transfer
//! including any temporary advertising and Wi-Fi profile changes. Status and
//! scan events never take that lock, so the UI can observe progress.
mod ble;
mod ccmp;
mod commands;
mod discovery;
mod p2p;
mod wire;

use discovery::Ui;
use hshare_common::{File, Host};
use hshare_lan::identity::{key_hash, Identity};
use hshare_radio::{Bridge, Event};
use serde_json::{json, Value};
use std::{
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc, Mutex, MutexGuard,
    },
    thread,
};

fn text<'a>(v: &'a Value, key: &str) -> &'a str {
    v[key].as_str().unwrap_or_default()
}
fn fallback<'a>(value: &'a str, default: &'a str) -> &'a str {
    if value.is_empty() {
        default
    } else {
        value
    }
}
fn merge(target: &mut Value, patch: Value) {
    if let Value::Object(values) = patch {
        for (k, v) in values {
            target[k] = v;
        }
    }
}

// Bridge::adv_start drops failed GATT registrations before returning. Allow
// Windows to reclaim the controller before creating a new FE35 provider. A
// retry with less service data cannot resolve controller ownership.
fn start_winrt(
    from_intel: bool,
    mut start: impl FnMut() -> Result<Value, String>,
    sleep: impl FnOnce(std::time::Duration),
) -> Result<Value, String> {
    match start() {
        Err(e)
            if matches!(
                e.as_str(),
                "GATT Aborted"
                    | "GATT Aborted (ResourceInUse)"
                    | "FE35 service creation: ResourceInUse"
            ) =>
        {
            sleep(std::time::Duration::from_millis(if from_intel {
                3000
            } else {
                1000
            }));
            start()
        }
        result => result,
    }
}

pub struct Session {
    host: Host,
    bridge: Bridge,
    summary: String,
    identity: Identity,
    debug: bool,
    status: Mutex<Value>,
    cache: Mutex<ble::Cache>,
    operation: Mutex<()>,
    hidden: AtomicBool,
    paused: AtomicBool,
    stopped: AtomicBool,
    incoming: AtomicU64,
}

impl Session {
    pub fn start(host: Host) -> Result<Arc<Self>, String> {
        let config = (host.config)();
        let identity = Identity::generate().map_err(|e| format!("rsa keygen: {e}"))?;
        let (bridge, events) =
            Bridge::new(text(&config, "drivers_dir")).map_err(|e| e.to_string())?;
        let mut status =
            discovery::normalize(bridge.info().map_err(|e| format!("winrt info: {e}"))?);
        let summary = hex::encode_upper(ble::short_id(text(&config, "summary")));
        merge(
            &mut status,
            json!({
                "enabled":true,"ble_summary":summary,"stop_unconfirmed":false,
                "device_hash":hex::encode_upper(&key_hash(&identity.public)[..20]),
                "backend":"","backend_used":"","adv_mode":"","stack":"",
                "scan_status":"","scan_error":"","gatt_status":"","gatt_error":"",
                "discovery_note":"","publish_status":"","slots":0,"supplemental":{}
            }),
        );
        let hidden = config["hidden"] == true;
        let session = Arc::new(Self {
            host,
            bridge,
            summary,
            identity,
            debug: config["debug"] == true,
            status: Mutex::new(status),
            cache: Mutex::default(),
            operation: Mutex::new(()),
            hidden: AtomicBool::new(hidden),
            paused: AtomicBool::new(false),
            stopped: AtomicBool::new(false),
            incoming: AtomicU64::new(0),
        });
        let weak = Arc::downgrade(&session);
        thread::spawn(move || {
            for event in events {
                let Some(s) = weak.upgrade() else { break };
                if s.stopped.load(Ordering::Acquire) {
                    break;
                }
                s.event(event);
            }
        });
        let backend = text(&config, "backend");
        if hidden {
            session.restart_scan()?;
        } else if matches!(backend, "" | "desktop") {
            // A failed publisher must not leave the desktop without a scanner.
            if let Err(e) = session.switch(text(&config, "choice"), config["conflict"] == true) {
                session.message("error", format!("BLE advertising: {e}"));
            }
        } else {
            session.configure(backend, text(&config, "mode"), text(&config, "stack"))?;
            if let Err(e) = session.restart_scan() {
                session.message("error", e);
            }
        }
        Ok(session)
    }

    fn event(self: &Arc<Self>, event: Event) {
        match event {
            Event::Adv(ev) => {
                if self.paused.load(Ordering::Acquire) {
                    return;
                }
                let mac = text(&self.status.lock().unwrap(), "bt_mac").to_owned();
                let (line, peer) = {
                    let mut cache = self.cache.lock().unwrap();
                    let line = if self.debug { cache.debug(&ev) } else { None };
                    (line, cache.ingest(ev, &self.summary, &mac))
                };
                if let Some(line) = line {
                    self.message("log", line);
                }
                if let Some(peer) = peer {
                    (self.host.event)("peer", peer);
                }
            }
            Event::Incoming(stream) => {
                if self.reception_disabled() {
                    return;
                }
                let s = self.clone();
                let attempt = s.incoming.fetch_add(1, Ordering::AcqRel) + 1;
                thread::spawn(move || {
                    let _busy = s.operation.lock().unwrap();
                    if s.reception_disabled() || attempt != s.incoming.load(Ordering::Acquire) {
                        return;
                    }
                    s.message(
                        "stage",
                        s.ui().t(
                            "接收 · 手机已发起蓝牙连接",
                            "Receiving · Phone initiated a Bluetooth connection",
                        ),
                    );
                    if let Err(e) = s.receive(stream, attempt) {
                        s.message("transfer_error", format!("{e:#}"));
                    }
                    s.rearm();
                });
            }
            Event::Status(mut patch) => {
                if let Some(msg) = patch["log"].as_str() {
                    self.message("log", msg);
                    return;
                }
                {
                    let mut status = self.status.lock().unwrap();
                    if !patch["adv_generation"].is_null()
                        && patch["adv_generation"] != status["adv_generation"]
                    {
                        return;
                    }
                    for k in ["scan_error", "gatt_error"] {
                        if patch[k] == "Success" {
                            patch[k] = "".into();
                        }
                    }
                    if self.reception_disabled()
                        && status["stop_unconfirmed"] != true
                        && !patch["gatt_status"].is_null()
                    {
                        return;
                    }
                    if status["backend_used"] != "winrt" && !patch["publish_status"].is_null() {
                        return;
                    }
                    merge(&mut status, patch);
                }
                (self.host.event)("advertising", Value::Null);
            }
        }
    }

    fn message(&self, event: &str, msg: impl Into<String>) {
        (self.host.event)(event, Value::String(msg.into()));
    }
    fn ui(&self) -> Ui {
        Ui((self.host.config)()["english"] == true)
    }
    fn disabled(&self) -> bool {
        self.paused.load(Ordering::Acquire) || self.stopped.load(Ordering::Acquire)
    }
    fn reception_disabled(&self) -> bool {
        self.hidden.load(Ordering::Acquire) || self.disabled()
    }

    fn lock(&self) -> Result<MutexGuard<'_, ()>, String> {
        let lock = self.operation.try_lock().map_err(|_| {
            self.ui()
                .t(
                    "正在建立连接或传输，请稍后重试",
                    "Connecting or transferring. Try again later.",
                )
                .to_owned()
        })?;
        if self.stopped.load(Ordering::Acquire) {
            return Err("Bluetooth stopped".into());
        }
        Ok(lock)
    }

    pub fn info(&self) -> Value {
        let mut r = self.status.lock().unwrap().clone();
        r["advertising_ready"] = json!(discovery::ready(&r));
        r
    }
    pub fn busy(&self) -> bool {
        self.operation.try_lock().is_err()
    }
    pub fn refresh(&self) -> Result<(), String> {
        let _lock = self.lock()?;
        self.refresh_radio()
    }

    fn refresh_radio(&self) -> Result<(), String> {
        let info = self.bridge.info().map_err(|e| e.to_string())?;
        merge(&mut self.status.lock().unwrap(), discovery::normalize(info));
        Ok(())
    }

    fn restart_scan(&self) -> Result<(), String> {
        self.bridge
            .scan_start(true, false)
            .map_err(|e| format!("BLE scan start failed: {e}"))
    }

    pub fn discover_now(&self) -> Result<(), String> {
        let _lock = self.lock()?;
        if self.disabled() {
            return Ok(());
        }
        self.restart_scan()
    }

    fn start_profile(&self, backend: &str, mode: &str, stack: &str) -> Result<Value, String> {
        let previous = self.info();
        let select = |value: &str, key: &str, default: &str| {
            fallback(value.trim(), fallback(text(&previous, key), default)).to_ascii_lowercase()
        };
        let backend = select(backend, "backend", "winrt");
        let mode = select(mode, "adv_mode", "single-legacy");
        let stack = select(stack, "stack", "dual");
        let mut request = ble::advertisement(
            &(self.host.config)(),
            ble::short_id(&self.summary),
            &self.identity.public,
            previous["ext_adv_supported"] == true,
            &backend,
            &mode,
            &stack,
        )
        .map_err(|e| e.to_string())?;
        let start = |request: &hshare_radio::AdvStartReq| {
            let reply = self.bridge.adv_start(request).map_err(|e| e.to_string())?;
            if matches!(mode.as_str(), "compat" | "single-legacy" | "compact")
                && backend != "auto-oem"
            {
                discovery::validate(self.ui(), &backend, &mode, &reply)?;
            }
            Ok::<_, String>(reply)
        };
        // Stop the previous publisher before trying another. A stale callback
        // must not make the previous profile appear live during a switch.
        self.status.lock().unwrap()["adv_generation"] = Value::Null;
        let first = if backend == "winrt" {
            start_winrt(
                previous["backend_used"] == "intel-ioctl",
                || start(&request),
                thread::sleep,
            )
        } else {
            start(&request)
        };
        let result = match first {
            Err(first)
                if backend == "winrt"
                    && matches!(mode.as_str(), "compat" | "single-legacy")
                    && !first.contains("Cannot confirm")
                    && !first.contains("DisabledBy") =>
            {
                // Some adapters reject a connectable service carrying extra
                // bytes. Keep the FE35 service and manufacturer publisher.
                request.gatt_service_data.clear();
                std::thread::sleep(std::time::Duration::from_millis(180));
                start(&request)
                    .map(|mut reply| {
                        reply["gatt_reduced"] = json!(true);
                        reply
                    })
                    .map_err(|e| {
                        if first == e {
                            first
                        } else {
                            format!("{first} · {e}")
                        }
                    })
            }
            result => result,
        };
        let reply = match result {
            Ok(reply) => reply,
            Err(e) => {
                let cleanup = self.stop_adv();
                return Err(match cleanup {
                    Ok(()) => e,
                    Err(stop) => format!("{e} · {stop}"),
                });
            }
        };
        let used = fallback(text(&reply, "backend_used"), &backend);
        merge(
            &mut self.status.lock().unwrap(),
            json!({
                "backend":backend,"backend_used":used,"adv_mode":mode,"stack":stack,
                "adv_generation":reply["adv_generation"],"stop_unconfirmed":false,"gatt_reduced":reply["gatt_reduced"]==true,
                "gatt_status":text(&reply,"gatt_status"),"gatt_error":text(&reply,"gatt_error"),
                "publish_status":text(&reply,"single_status"),"supplemental":reply["supplemental"],
                "slots":discovery::slots(&reply,used),
            }),
        );
        self.message(
            "log",
            format!("BLE adv backend={backend}(used={used}) stack={stack} mode={mode}"),
        );
        Ok(reply)
    }

    pub fn configure(&self, backend: &str, mode: &str, stack: &str) -> Result<(), String> {
        let _lock = self.lock()?;
        self.ensure_visible()?;
        self.start_profile(backend, mode, stack).map(|_| ())
    }
    fn ensure_visible(&self) -> Result<(), String> {
        if self.reception_disabled() {
            Err(self
                .ui()
                .t(
                    "请先开启所有人可发现",
                    "Allow everyone to discover this PC first.",
                )
                .into())
        } else {
            Ok(())
        }
    }
    pub fn switch(&self, choice: &str, conflict: bool) -> Result<(), String> {
        let _lock = self.lock()?;
        self.ensure_visible()?;
        self.switch_locked(choice, conflict)
    }
    pub fn apply(&self, choice: &str, conflict: bool) -> Result<(), String> {
        let _lock = self.lock()?;
        self.ensure_visible()?;
        self.refresh_radio()?;
        let previous = self.info();
        self.bridge.scan_stop().map_err(|e| e.to_string())?;
        let (note, result) =
            discovery::apply(self.ui(), choice, &previous, conflict, |backend, mode| {
                self.start_profile(backend, mode, "dual")
            });
        {
            let mut status = self.status.lock().unwrap();
            status["discovery_note"] = note.into();
            if let Err(e) = &result {
                if !discovery::ready(&status) {
                    status["gatt_error"] = json!(e);
                }
            }
        }
        if let Err(e) = self.restart_scan() {
            self.message("error", e)
        }
        result
    }
    fn switch_locked(&self, choice: &str, conflict: bool) -> Result<(), String> {
        // A PC with no matching driver can still share over a trusted WLAN.
        // Restoring visibility or leaving WLAN must not require a BLE publisher.
        if !choice.starts_with("winrt")
            && !choice.is_empty()
            && !discovery::driver_matches(choice, &self.info())
        {
            self.stop_adv()?;
            self.status.lock().unwrap()["discovery_note"] = self
                .ui()
                .t(
                    "未匹配到所选驱动。请检查广播方式或改用同 WLAN。",
                    "No matching driver. Check the advertising mode or use Same WLAN.",
                )
                .into();
            return self.restart_scan();
        }
        let (note, result) = discovery::run(
            self.ui(),
            choice,
            &self.info(),
            conflict,
            |backend, mode| self.start_profile(backend, mode, "dual"),
        );
        {
            let mut status = self.status.lock().unwrap();
            status["discovery_note"] = note.into();
            if let Err(e) = &result {
                merge(
                    &mut status,
                    json!({"backend_used":"","slots":0,"supplemental":{},"publish_status":"","gatt_error":e}),
                );
            }
        }
        if let Err(e) = self.restart_scan() {
            self.message("error", e);
        }
        result
    }

    fn stop_adv(&self) -> Result<(), String> {
        let res = self.bridge.adv_stop(false);
        let mut status = self.status.lock().unwrap();
        status["stop_unconfirmed"] = res.is_err().into();
        res.map_err(|e| e.to_string())?;
        merge(
            &mut status,
            json!({"adv_generation":null,"backend_used":"","adv_mode":"","slots":0,"gatt_reduced":false,"supplemental":{},"publish_status":"","gatt_error":"","gatt_status":"Stopped"}),
        );
        Ok(())
    }
    pub fn set_hidden(&self, hidden: bool, choice: &str, conflict: bool) -> Result<(), String> {
        let _lock = self.lock()?;
        if self.disabled() {
            return Err(self
                .ui()
                .t("请先切回 WLAN 直连", "Switch to Wi-Fi Direct first.")
                .into());
        }
        if hidden {
            self.hidden.store(true, Ordering::Release);
            return self.stop_adv().map_err(|e| {
                format!(
                    "{}{e}",
                    self.ui().t(
                        "无法确认停播，请在设置中重试关闭广播：",
                        "Could not confirm that advertising stopped. Try again in Settings: "
                    )
                )
            });
        }
        if let Err(e) = self.switch_locked(choice, conflict) {
            let _ = self.stop_adv();
            return Err(e);
        }
        self.status.lock().unwrap()["stop_unconfirmed"] = false.into();
        self.hidden.store(false, Ordering::Release);
        Ok(())
    }
    pub fn pause(&self) -> Result<(), String> {
        let _lock = self.lock()?;
        if self.disabled() {
            return Ok(());
        }
        self.bridge.scan_stop().map_err(|e| e.to_string())?;
        if let Err(e) = self.stop_adv() {
            let _ = self.restart_scan();
            return Err(e);
        }
        self.paused.store(true, Ordering::Release);
        Ok(())
    }
    pub fn resume(&self, choice: &str, conflict: bool) -> Result<(), String> {
        let _lock = self.lock()?;
        if !self.paused.swap(false, Ordering::AcqRel) {
            return Ok(());
        }
        self.refresh_radio()?;
        if self.hidden.load(Ordering::Acquire) {
            self.restart_scan()
        } else {
            self.switch_locked(choice, conflict)
        }
    }

    pub fn stop(&self) {
        if self.stopped.swap(true, Ordering::AcqRel) {
            return;
        }
        self.incoming.fetch_add(1, Ordering::AcqRel);
        let _ = self.bridge.scan_stop();
        let _ = self.stop_adv();
        // The application may exit before a worker finishes waiting for
        // its peer. Restore any temporary profile before returning.
        let _ = self.bridge.p2p_disconnect_gc();
        let _ = self.bridge.p2p_stop();
        self.status.lock().unwrap()["enabled"] = false.into();
    }
    fn rearm(&self) {
        if !self.reception_disabled() && discovery::native(text(&self.info(), "backend_used")) {
            if let Err(e) = self.bridge.adv_rearm() {
                self.message("error", format!("BLE advertising restart: {e}"));
            }
        }
    }

    pub fn send(&self, peer: Value, id: &str, files: &[File]) -> Result<(), String> {
        let _lock = self.lock()?;
        let ui = self.ui();
        if self.disabled() {
            return Err(ui
                .t("已切换到同 WLAN 分享", "Switched to same WLAN sharing.")
                .into());
        }
        self.with_send_profile(|| {
            self.outgoing(&peer, id, files)
                .map_err(|e| format!("{e:#}"))
        })
    }
    fn with_send_profile(&self, send: impl FnOnce() -> Result<(), String>) -> Result<(), String> {
        let ui = self.ui();
        let previous = self.info();
        let compact = previous["backend_used"] == "winrt"
            && previous["adv_mode"] == "compact"
            && !self.reception_disabled()
            && previous["stop_unconfirmed"] != true;
        let result = if !compact {
            send()
        } else {
            self.message(
                "stage",
                ui.t(
                    "发送 · 正在从精简广播切换到 Windows 兼容广播",
                    "Sending · Switching from compact to Windows compatibility mode",
                ),
            );
            let prepare = |mode: &str| {
                self.start_profile("winrt", mode, "dual")
                    .and_then(|status| discovery::validate(ui, "winrt", mode, &status))
            };
            let result = with_temporary_profile(ui, prepare, |label| {
                self.message(
                    "stage",
                    format!(
                        "{}{label}",
                        ui.t("发送 · 已切换至", "Sending · Switched to ")
                    ),
                );
                send()
            });
            if let Err(e) = prepare("compact") {
                self.message("error",format!("{}{e}",ui.t("BLE advertising: 无法恢复精简广播，请在设置中重新启用：","BLE advertising: Could not restore compact mode. Enable it again in Settings. ")));
            }
            result
        };
        self.rearm();
        result
    }
}

fn with_temporary_profile(
    ui: Ui,
    mut setup: impl FnMut(&str) -> Result<(), String>,
    offer: impl FnOnce(&str) -> Result<(), String>,
) -> Result<(), String> {
    let mut errors = vec![];
    for (mode, label) in [
        ("compat", ui.t("Windows 兼容", "Windows compatibility")),
        ("single-legacy", ui.t("Windows 标准", "Windows standard")),
    ] {
        match setup(mode) {
            Err(e) => errors.push(e),
            Ok(()) => {
                return offer(label)
                    .map_err(|e| format!("{} → {label} · {e}", ui.t("精简广播", "Compact mode")))
            }
        }
    }
    Err(format!("{}{}",ui.t("无法准备发送广播，未发出请求。请切换至同 WLAN 分享或可用的增强模式：","Could not prepare advertising. No request sent. Try the same WLAN or an enhanced mode: "),errors.join("\n")))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn retry_transient_registration_before_downgrading_or_rolling_back() {
        for reason in [
            "GATT Aborted",
            "GATT Aborted (ResourceInUse)",
            "FE35 service creation: ResourceInUse",
        ] {
            let mut attempts = 0;
            let outcome = start_winrt(
                true,
                || {
                    attempts += 1;
                    if attempts == 1 {
                        Err(reason.into())
                    } else {
                        Ok(json!("ready"))
                    }
                },
                |gap| assert!(gap.as_secs() >= 3),
            );
            assert_eq!(outcome, Ok(json!("ready")));
            assert_eq!(attempts, 2);
        }
        for reason in [
            "GATT Aborted (DisabledByPolicy)",
            "Cannot confirm Bluetooth advertising stopped",
        ] {
            assert_eq!(
                start_winrt(true, || Err(reason.into()), |_| panic!("permanent failure")),
                Err(reason.into())
            );
        }
        let mut attempts = 0;
        assert!(start_winrt(
            true,
            || {
                attempts += 1;
                Err("GATT Aborted".into())
            },
            |_| {}
        )
        .is_err());
        assert_eq!(attempts, 2);
    }
    #[test]
    #[ignore = "Requires an idle Windows Bluetooth adapter. Briefly advertises a test identity."]
    fn windows_radio_switch_smoke() -> Result<(), String> {
        let host = Host {
            config: Arc::new(
                || json!({"device":"HShare Test","nickname":"HShare Test","summary":"1f2b4709194e","backend":"desktop","choice":std::env::var("HSHARE_RADIO_INITIAL").unwrap_or_else(|_|"winrt-compat".into()),"english":true}),
            ),
            event: Arc::new(|_, _| {}),
            decide: Arc::new(|_| false),
            peers: Arc::new(Vec::new),
        };
        let session = Session::start(host)?;
        let check = |want: &str| -> Result<(), String> {
            thread::sleep(std::time::Duration::from_millis(350));
            let r = session.info();
            let actual = if r["backend_used"] == "winrt" {
                text(&r, "adv_mode")
            } else {
                text(&r, "backend_used")
            };
            println!("expect={want} actual={actual} ready={} gatt={} primary={} slots={} reduced={} extra={}",r["advertising_ready"],r["gatt_status"],r["publish_status"],r["slots"],r["gatt_reduced"],r["supplemental"]);
            if actual != want || !discovery::ready(&r) {
                return Err(format!(
                    "inactive {want}: {} {}",
                    r["gatt_error"], r["discovery_note"]
                ));
            }
            Ok(())
        };
        let test = (|| -> Result<(), String> {
            check(
                if std::env::var("HSHARE_RADIO_INITIAL").as_deref() == Ok("intel-ioctl") {
                    "intel-ioctl"
                } else {
                    "compat"
                },
            )?;
            for choice in std::env::var("HSHARE_RADIO_CASES")
                .unwrap_or_else(|_| "winrt winrt-compact winrt-compat".to_owned())
                .split_whitespace()
            {
                session.apply(choice, false)?;
                let expected = match choice {
                    "winrt" => "single-legacy",
                    "winrt-compact" => "compact",
                    "winrt-compat" => "compat",
                    s => s,
                };
                check(expected)?;
                if expected == "compact" {
                    let result = session.with_send_profile(|| {
                        check("compat")?;
                        Err("simulated decline".into())
                    });
                    if !result.is_err_and(|e| e.ends_with("simulated decline")) {
                        return Err("temporary profile did not reach send".into());
                    }
                    check("compact")?;
                }
            }
            session.set_hidden(true, "winrt-compat", false)?;
            if discovery::ready(&session.info()) {
                return Err("still advertising when hidden".into());
            }
            session.set_hidden(false, "winrt-compat", false)?;
            check("compat")
        })();
        let stopped = session.stop_adv();
        session.stop();
        stopped?;
        println!("stopped=true");
        test
    }
    #[test]
    fn a_rejected_offer_is_never_retried() {
        let mut modes = vec![];
        let err = with_temporary_profile(
            Ui(true),
            |m| {
                modes.push(m.to_string());
                Ok(())
            },
            |_| Err("rejected".to_string()),
        )
        .unwrap_err();
        assert_eq!(modes, ["compat"]);
        assert!(err.ends_with("rejected"));
        assert!(
            with_temporary_profile(Ui(false), |_| Err("busy".to_owned()), |_| panic!()).is_err()
        );
        assert!(with_temporary_profile(
            Ui(false),
            |m| if m == "compat" {
                Err("busy".into())
            } else {
                Ok(())
            },
            |s| {
                assert_eq!(s, "Windows 标准");
                Ok(())
            }
        )
        .is_ok());
    }
}
