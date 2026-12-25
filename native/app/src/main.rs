#![windows_subsystem = "windows"]

mod alerts;
mod profile;
mod shell;
use hshare::{
    discovery,
    files::{self, Selection},
    Core,
};
use profile::{Profile, ALLOW, FOCUS, HIDDEN, MODES};
use serde_json::{json, Value};
use std::{
    env, fs,
    path::PathBuf,
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc, Mutex,
    },
    thread,
    time::Duration,
};
use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem},
    tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent},
    AppHandle, DragDropEvent, Emitter, Manager, WebviewUrl, WebviewWindow, WebviewWindowBuilder,
    WindowEvent,
};
type Result<T> = std::result::Result<T, String>;

fn english() -> bool {
    unsafe { windows_sys::Win32::Globalization::GetUserDefaultUILanguage() & 0x3ff != 4 }
}
fn tr(zh: &'static str, en: &'static str) -> &'static str {
    if english() {
        en
    } else {
        zh
    }
}
fn s<'a>(v: &'a Value, k: &str) -> &'a str {
    v[k].as_str().unwrap_or("")
}
fn err(e: impl std::fmt::Display) -> String {
    e.to_string()
}
fn conflicts(v: &Value) -> bool {
    v["Conflicts"].as_array().is_some_and(|a| !a.is_empty())
}

struct Desktop {
    core: Arc<Core>,
    dir: PathBuf,
    profile: Mutex<Profile>,
    selection: Mutex<Vec<Selection>>,
    sequence: AtomicU64,
    ready: AtomicBool,
    failure: Mutex<String>,
    check: Mutex<Value>,
    hidden: AtomicBool,
    opened: AtomicBool,
    respect: AtomicBool,
    quit: AtomicBool,
    change: Mutex<()>,
}

impl Desktop {
    fn new() -> Self {
        let base = |name: &str| PathBuf::from(env::var_os(name).expect("Windows user profile"));
        let dir = base("APPDATA").join("HShare");
        let cache = base("LOCALAPPDATA").join("HShare/LAN");
        let host = env::var("COMPUTERNAME").unwrap_or_else(|_| "HShare".into());
        let default = Profile {
            alias: String::new(),
            share_nickname: String::new(),
            device: host.clone(),
            folder: base("USERPROFILE").join("Downloads/HShare"),
        };
        let (p, warning) = Profile::load(&dir, default);
        let saved = fs::read_to_string(dir.join("discovery.txt")).unwrap_or_default();
        let choice = MODES
            .iter()
            .copied()
            .find(|&mode| mode == saved.trim())
            .unwrap_or("winrt-compat");
        let hidden = !matches!(fs::symlink_metadata(dir.join(HIDDEN)),Err(ref e) if e.kind()==std::io::ErrorKind::NotFound);
        let respect = !profile::enabled(&dir, FOCUS);
        let core = Core::new(json!({
            "device":p.device,"nickname":p.nickname(),"folder":p.folder,"cache":cache,"summary":discovery::summary(&format!("{host}|{host}")),
            "choice":choice,"auto_accept":profile::enabled(&dir,ALLOW),"hidden":hidden,"english":english(),"require_session":true,
            "backend":"desktop","mode":"compat","stack":"dual","ble":true,"active":true,"coap":true,"type":3,"tcp":0,"udp":16777,
        }));
        if !warning.is_empty() {
            core.event("error", json!(warning))
        }
        Self {
            core,
            dir,
            profile: Mutex::new(p),
            selection: Mutex::new(vec![]),
            sequence: AtomicU64::new(1),
            ready: false.into(),
            failure: Mutex::default(),
            check: Mutex::new(json!({"Windows":true,"Conflicts":[],"Trays":[],"Warning":""})),
            hidden: false.into(),
            opened: false.into(),
            respect: respect.into(),
            quit: false.into(),
            change: Mutex::new(()),
        }
    }
    fn inspect(&self) -> bool {
        let check = shell::inspect();
        let found = conflicts(&check);
        *self.check.lock().unwrap() = check;
        self.core.set("conflict", json!(found));
        found
    }
    fn start(&self) {
        self.inspect();
        let _ = shell::decorate(&self.profile.lock().unwrap().folder);
        match self.core.start() {
            Ok(()) => self.ready.store(true, Ordering::Release),
            Err(e) => *self.failure.lock().unwrap() = e,
        }
        self.core.mark()
    }
    fn snapshot(&self) -> Value {
        let mut m = self.core.desktop_status();
        let c = self.core.config();
        let p = self.profile.lock().unwrap().clone();
        let radio = self.core.radio_info();
        let requests:Vec<_>=self.core.pending().iter().map(|r|json!({"ID":r["id"],"Peer":r["peer"],"Kind":r["kind"],"Files":r["files"],"Size":r["size"],"Summary":hshare::summary(r,english()),"Thumbnail":r["thumbnail"]})).collect();
        let files:Vec<_>=self.selection.lock().unwrap().iter().map(|item|json!({"ID":item.id,"Name":item.file.name,"Size":item.file.size,"Directory":item.directory})).collect();
        let state = json!({"Alias":p.alias,"ShareNickname":p.share_nickname,"Name":p.device,"Folder":p.folder,
            "AlwaysAllow":c["auto_accept"],"RespectFullscreen":self.respect.load(Ordering::Acquire),"Invisible":c["hidden"],
            "Preference":c["choice"],"NextPreference":c["next_choice"],"Check":*self.check.lock().unwrap(),"Radio":radio,"Bluetooth":radio["enabled"]==true,
            "Ready":self.ready.load(Ordering::Acquire),"Failure":*self.failure.lock().unwrap(),"Mica":shell::mica(),
            "Tasks":self.core.tasks(),"Files":files,"Requests":requests});
        if let Value::Object(fields) = state {
            m.as_object_mut().unwrap().extend(fields);
        }
        m
    }
    fn add(&self, paths: &[PathBuf]) -> Result<()> {
        let items = files::select(paths).map_err(err)?;
        let mut selection = self.selection.lock().unwrap();
        for mut item in items {
            if !selection.iter().any(|i| i.file.path == item.file.path) {
                item.id = self.sequence.fetch_add(1, Ordering::Relaxed);
                selection.push(item)
            }
        }
        self.core.mark();
        Ok(())
    }
    fn save(&self, p: Profile) -> Result<()> {
        if !self.ready.load(Ordering::Acquire)
            || !self.core.pending().is_empty()
            || self
                .core
                .tasks()
                .iter()
                .any(|t| matches!(s(t, "state"), "pending" | "running" | "accepted"))
            || self.core.busy()
        {
            return Err(tr("请等待传输完成", "Wait for the transfer to finish.").into());
        }
        let old = self.profile.lock().unwrap().clone();
        p.save(&self.dir)?;
        let cfg = self.core.config();
        self.core.set_profile(p.nickname(), &p.device, &p.folder);
        *self.profile.lock().unwrap() = p.clone();
        if cfg["wlan"] == true {
            if old.device != p.device || old.folder != p.folder {
                if let Err(reason) = self.core.restart_networks() {
                    // A new offer may have arrived during the profile write.
                    // Keep the saved inbox aligned with the still-active worker.
                    if self.core.config()["wlan"] == true {
                        self.core
                            .set_profile(old.nickname(), &old.device, &old.folder);
                        *self.profile.lock().unwrap() = old.clone();
                        old.save(&self.dir)?;
                    }
                    return Err(reason);
                }
            }
        } else if cfg["hidden"] != true
            && (old.device != p.device || old.nickname() != p.nickname())
            && self.core.radio_info()["enabled"] == true
        {
            self.core.switch(s(&cfg, "choice"), self.inspect())?
        }
        Ok(())
    }
    fn open_folder(&self) -> Result<()> {
        let path = self.profile.lock().unwrap().folder.clone();
        fs::create_dir_all(&path).map_err(err)?;
        let _ = shell::decorate(&path);
        use std::os::windows::ffi::OsStrExt;
        use windows_sys::Win32::UI::Shell::ShellExecuteW;
        let w: Vec<u16> = path.as_os_str().encode_wide().chain([0]).collect();
        let null = std::ptr::null();
        let result =
            unsafe { ShellExecuteW(std::ptr::null_mut(), null, w.as_ptr(), null, null, 1) };
        if result as usize <= 32 {
            return Err(tr("无法打开接收目录", "Cannot open inbox").into());
        }
        Ok(())
    }
    fn call(&self, win: &WebviewWindow, name: &str, args: Vec<Value>) -> Result<Value> {
        let arg = |i: usize| args.get(i).and_then(Value::as_str).unwrap_or("").trim();
        let toggle = |i: usize| {
            args.get(i)
                .and_then(Value::as_bool)
                .ok_or_else(|| "Invalid choice".to_string())
        };
        match name {
            "Snapshot" => return Ok(self.snapshot()),
            "Thumbnail" => {
                let id = args.first().and_then(Value::as_u64);
                let file = self
                    .selection
                    .lock()
                    .unwrap()
                    .iter()
                    .find(|item| Some(item.id) == id && !item.directory)
                    .map(|item| item.file.clone());
                return Ok(json!(file.as_ref().and_then(hshare_transfer::thumbnail)));
            }
            "LANNetworks" => return Ok(json!(hshare_common::networks())),
            "Decide" => self.core.decide(arg(0), toggle(1)?)?,
            "ClearIssue" => self.core.clear("Issue"),
            "Dismiss" => self.core.clear("Message"),
            "OpenFolder" => self.open_folder()?,
            "OpenServices" => shell::open_services()?,
            "OpenPanel" => open_panel(win.app_handle(), arg(0))?,
            "SetAlwaysAllow" => {
                let on = toggle(0)?;
                profile::marker(&self.dir, ALLOW, on)?;
                self.core.allow(on)
            }
            "SetRespectFullscreen" => {
                let on = toggle(0)?;
                profile::marker(&self.dir, FOCUS, !on)?;
                self.respect.store(on, Ordering::Release)
            }
            "PickFolder" => {
                let folder = self.profile.lock().unwrap().folder.clone();
                let picked = rfd::FileDialog::new()
                    .set_parent(win)
                    .set_title(tr("选择接收文件夹", "Choose inbox folder"))
                    .set_directory(folder)
                    .pick_folder();
                return Ok(json!(picked.unwrap_or_default()));
            }
            _ => {
                let _guard = self
                    .change
                    .try_lock()
                    .map_err(|_| tr("任务正在进行，请稍后再试", "Busy. Try again later."))?;
                match name {
                    "SaveProfile" => self.save(Profile {
                        alias: arg(0).into(),
                        share_nickname: arg(1).into(),
                        device: arg(2).into(),
                        folder: arg(3).into(),
                    })?,
                    "Choose" | "ChooseFolder" => {
                        let dialog = rfd::FileDialog::new().set_parent(win);
                        let picked = if name == "Choose" {
                            dialog
                                .set_title(tr("选择要发送的文件", "Choose files to send"))
                                .pick_files()
                        } else {
                            dialog
                                .set_title(tr(
                                    "选择要打包发送的文件夹",
                                    "Choose folders to send as ZIP files",
                                ))
                                .pick_folders()
                        };
                        let Some(items) = picked else {
                            return Ok(json!(false));
                        };
                        self.add(&items)?;
                        return Ok(json!(!items.is_empty()));
                    }
                    "ClearFiles" => self.selection.lock().unwrap().clear(),
                    "Remove" => self
                        .selection
                        .lock()
                        .unwrap()
                        .retain(|v| args.first().and_then(Value::as_u64) != Some(v.id)),
                    "Send" => {
                        let text =
                            toggle(1)?.then(|| args.get(2).and_then(Value::as_str).unwrap_or(""));
                        let selection = self.selection.lock().unwrap().clone();
                        if let Err(reason) = self.core.send(arg(0), &selection, text) {
                            self.core.event("transfer_error", json!(reason));
                            return Ok(json!(false));
                        }
                        if text.is_none() {
                            self.selection
                                .lock()
                                .unwrap()
                                .retain(|i| !selection.iter().any(|file| i.id == file.id))
                        }
                    }
                    "SetVisibility" => {
                        let hidden = match arg(0) {
                            "all" => false,
                            "hidden" => true,
                            _ => return Err("Unknown visibility option".into()),
                        };
                        if self.core.config()["wlan"] == true || !self.core.pending().is_empty() {
                            return Err(tr(
                                "请先结束传输并切回 WLAN 直连",
                                "Finish transfer and switch to Wi-Fi Direct first.",
                            )
                            .into());
                        }
                        if hidden {
                            profile::marker(&self.dir, HIDDEN, true)?
                        }
                        self.inspect();
                        self.core.visibility(hidden)?;
                        if !hidden {
                            profile::marker(&self.dir, HIDDEN, false)?
                        }
                    }
                    "SetLANNetworks" => {
                        let names: Vec<String> =
                            serde_json::from_value(args.first().cloned().unwrap_or_default())
                                .map_err(err)?;
                        self.inspect();
                        self.core.set_networks(names)?
                    }
                    "Recheck" => {
                        self.inspect();
                        if self.core.config()["wlan"] != true {
                            self.core.recheck()?
                        }
                    }
                    "DiscoverNow" => self.core.discover()?,
                    "SaveStartupDiscovery" => {
                        let mode = arg(0);
                        if !matches!(mode, "winrt" | "winrt-compat" | "winrt-compact") {
                            return Err(tr("不支持的发现模式", "Unsupported discovery mode").into());
                        }
                        profile::atomic(&self.dir, "discovery.txt", mode.as_bytes())?;
                        self.core.set("next_choice", json!(mode))
                    }
                    "SetDiscovery" => {
                        let mode = arg(0);
                        if !MODES.contains(&mode) {
                            return Err(tr("不支持的发现模式", "Unsupported discovery mode").into());
                        }
                        let conflict = self.inspect();
                        if conflict
                            && !matches!(mode, "auto" | "winrt" | "winrt-compat" | "winrt-compact")
                        {
                            return Err(tr(
                                "请先退出相关分享服务，再重新检测",
                                "Close other sharing services and check again.",
                            )
                            .into());
                        }
                        self.core.switch(mode, conflict)?;
                        profile::atomic(&self.dir, "discovery.txt", mode.as_bytes())?;
                        self.core.set("next_choice", Value::Null)
                    }
                    _ => return Err(format!("Unknown desktop command {name}")),
                }
            }
        }
        Ok(Value::Null)
    }
}

#[tauri::command]
async fn desktop(window: WebviewWindow, name: String, args: Vec<Value>) -> Result<Value> {
    #[cfg(debug_assertions)]
    if name == "SmokeResult"
        && matches!(
            env::args().nth(1).as_deref(),
            Some("--test-webview" | "--test-radio-ui")
        )
    {
        let ok = args.first() == Some(&Value::Bool(true));
        eprintln!("WebView2 check: {args:?}");
        window.app_handle().exit(if ok { 0 } else { 1 });
        return Ok(Value::Null);
    }
    let state = window.state::<Arc<Desktop>>().inner().clone();
    if name == "Snapshot" {
        return Ok(state.snapshot());
    }
    tauri::async_runtime::spawn_blocking(move || {
        let result = state.call(&window, &name, args);
        if let Err(reason) = &result {
            if name != "SetDiscovery" {
                state.core.event("error", json!(reason))
            }
        }
        state.core.mark();
        result
    })
    .await
    .map_err(err)?
}

fn dropped(window: &WebviewWindow, paths: Vec<PathBuf>) {
    let d = window.state::<Arc<Desktop>>();
    if paths.is_empty() {
        return;
    }
    let Ok(_guard) = d.change.try_lock() else {
        return;
    };
    match d.add(&paths) {
        Ok(()) => {
            let _ = window.emit("files-added", ());
        }
        Err(e) => {
            let _ = window.emit("problem", e);
        }
    }
}

fn show(app: &AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let d = app.state::<Arc<Desktop>>();
        d.hidden.store(false, Ordering::Release);
        d.core.set("active", json!(true));
        let _ = window.show();
        let _ = window.unminimize();
        let _ = window.set_focus();
    }
}

fn create_window(app: &AppHandle, page: &str, visible: bool) -> Result<WebviewWindow> {
    let (label, title, w, h, mw, mh) = match page {
        "" => ("main", "HShare", 980., 700., 740., 540.),
        "profile" => (
            "profile",
            tr("本机资料 · HShare", "This PC · HShare"),
            550.,
            610.,
            450.,
            420.,
        ),
        "privacy" | "sharing" => (
            "settings",
            tr("设置 · HShare", "Settings · HShare"),
            590.,
            650.,
            450.,
            420.,
        ),
        _ => return Err("Unknown panel".into()),
    };
    if let Some(win) = app.get_webview_window(label) {
        if visible {
            let _ = win.unminimize();
            let _ = win.set_focus();
        }
        if label == "settings" {
            win.emit("settings-page", page).map_err(err)?
        }
        return Ok(win);
    }
    let lang = tr("zh-CN", "en");
    let url = WebviewUrl::App(format!("index.html?lang={lang}&panel={page}").into());
    let win = WebviewWindowBuilder::new(app, label, url)
        .title(title)
        .inner_size(w, h)
        .min_inner_size(mw, mh)
        .center()
        .decorations(true)
        .transparent(true)
        .visible(false)
        .focused(false)
        .build()
        .map_err(err)?;
    let handle = win.clone();
    win.run_on_main_thread(move || {
        shell::frame(&handle);
        if visible {
            let _ = handle.show();
            let _ = handle.set_focus();
        }
    })
    .map_err(err)?;
    Ok(win)
}
fn open_panel(app: &AppHandle, page: &str) -> Result<()> {
    if page.is_empty() {
        return Err("Unknown panel".into());
    }
    create_window(app, page, true).map(|_| ())
}
fn tray(app: &AppHandle) -> tauri::Result<tauri::menu::MenuItem<tauri::Wry>> {
    let line = MenuItem::with_id(
        app,
        "status",
        tr("正在启动…", "Starting…"),
        false,
        None::<&str>,
    )?;
    let menu = Menu::with_items(
        app,
        &[
            &line,
            &PredefinedMenuItem::separator(app)?,
            &MenuItem::with_id(
                app,
                "open",
                tr("打开 HShare", "Open HShare"),
                true,
                None::<&str>,
            )?,
            &MenuItem::with_id(
                app,
                "folder",
                tr("打开接收文件夹", "Open inbox"),
                true,
                None::<&str>,
            )?,
            &PredefinedMenuItem::separator(app)?,
            &MenuItem::with_id(
                app,
                "quit",
                tr("退出 HShare", "Quit HShare"),
                true,
                None::<&str>,
            )?,
        ],
    )?;
    TrayIconBuilder::with_id("main")
        .icon(app.default_window_icon().unwrap().clone())
        .menu(&menu)
        .show_menu_on_left_click(false)
        .tooltip(tr("HShare · 附近互传", "HShare · Nearby sharing"))
        .on_menu_event(|app, e| match e.id().as_ref() {
            "open" => show(app),
            "folder" => {
                if let Err(reason) = app.state::<Arc<Desktop>>().open_folder() {
                    show(app);
                    let _ = app.emit("problem", reason);
                }
            }
            "quit" => app.exit(0),
            _ => {}
        })
        .on_tray_icon_event(|tray, e| {
            if matches!(
                e,
                TrayIconEvent::Click {
                    button: MouseButton::Left,
                    button_state: MouseButtonState::Up,
                    ..
                }
            ) {
                show(tray.app_handle())
            }
        })
        .build(app)?;
    Ok(line)
}
fn updates(app: AppHandle, d: Arc<Desktop>, line: tauri::menu::MenuItem<tauri::Wry>) {
    let mut alerts = alerts::Alerts::default();
    let failures = d.core.listen_for_failures();
    let mut last = String::new();
    let mut message_sequence = 0;
    while !d.quit.load(Ordering::Acquire) {
        thread::sleep(Duration::from_millis(80));
        if !d.core.dirty.swap(false, Ordering::AcqRel) {
            continue;
        }
        alerts.sync(&app, &d);
        for reason in failures.try_iter() {
            alerts.failure(&app, &d, &reason);
        }
        let m = d.snapshot();
        let sequence = m["MessageSequence"].as_u64().unwrap_or_default();
        if sequence != message_sequence {
            message_sequence = sequence;
            if !s(&m, "Message").is_empty()
                && d.hidden.load(Ordering::Acquire)
                && (!d.respect.load(Ordering::Acquire) || !shell::fullscreen())
            {
                show(&app)
            }
        }
        let label = alerts::status(&m);
        if last != label {
            let _ = line.set_text(&label);
            if let Some(tray) = app.tray_by_id("main") {
                let _ = tray.set_tooltip(Some(format!("HShare · {label}")));
            }
            last = label;
        }
        let _ = app.emit("refresh", ());
    }
}

fn main() {
    #[cfg(debug_assertions)]
    if env::args().nth(1).as_deref() == Some("--test-radio-ui") {
        return test_radio_ui();
    }
    #[cfg(debug_assertions)]
    if env::args().nth(1).as_deref() == Some("--test-webview") {
        return test_webview();
    }
    let app = tauri::Builder::default()
        .plugin(tauri_plugin_single_instance::init(|app, _, _| show(app)))
        .invoke_handler(tauri::generate_handler![desktop])
        .setup(|app| {
            let d = Arc::new(Desktop::new());
            app.manage(d.clone());
            let win = create_window(app.handle(), "", true)?;
            let line = tray(app.handle())?;
            let window = win.clone();
            win.on_window_event(move |e| {
                let state = window.state::<Arc<Desktop>>();
                match e {
                    WindowEvent::CloseRequested { api, .. } => {
                        api.prevent_close();
                        state.hidden.store(true, Ordering::Release);
                        state.core.set("active", json!(false));
                        let _ = window.hide();
                    }
                    WindowEvent::Focused(true) => {
                        state.opened.store(true, Ordering::Release);
                        state.core.mark();
                    }
                    WindowEvent::DragDrop(DragDropEvent::Drop { paths, .. }) => {
                        dropped(&window, paths.clone())
                    }
                    _ => {}
                }
            });
            let handle = app.handle().clone();
            let start = d.clone();
            thread::spawn(move || start.start());
            thread::spawn(move || updates(handle, d, line));
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("HShare initialization");
    app.run(|app, e| {
        if matches!(e, tauri::RunEvent::Exit) {
            let d = app.state::<Arc<Desktop>>();
            d.quit.store(true, Ordering::Release);
            d.core.shutdown()
        }
    });
}

#[cfg(debug_assertions)]
fn test_radio_ui() {
    let app = tauri::Builder::default()
        .invoke_handler(tauri::generate_handler![desktop])
        .setup(|app| {
            let d = Arc::new(Desktop::new());
            assert!(d.dir.join("test-radio-only").is_file());
            d.inspect();
            d.core.set("summary", json!("1f2b4709194e"));
            d.core.set("auto_accept", json!(false));
            let start = d.clone();
            thread::spawn(move || start.core.test_radio_only())
                .join()
                .unwrap();
            d.ready.store(true, Ordering::Release);
            app.manage(d.clone());
            let w = create_window(app.handle(), "sharing", false)?;
            let handle = app.handle().clone();
            thread::spawn(move || {
                for i in 0..1800 {
                    thread::sleep(Duration::from_millis(80));
                    if d.core.dirty.swap(false, Ordering::AcqRel) {
                        let _ = handle.emit("refresh", ());
                    }
                    if i % 10 == 0 {
                        let _ = w.eval(include_str!("radio_test.js"));
                    }
                }
                handle.exit(2);
            });
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("Webview test setup");
    app.run(|app, e| {
        if matches!(e, tauri::RunEvent::Exit) {
            app.state::<Arc<Desktop>>().core.shutdown();
        }
    });
}

/// Start a hidden WebView2 with the actual production bundle and IPC.
/// No single-instance activation, tray, notifications, network or radio.
#[cfg(debug_assertions)]
fn test_webview() {
    let app=tauri::Builder::default().invoke_handler(tauri::generate_handler![desktop])
        .setup(|app|{
            let d=Arc::new(Desktop::new());
            d.ready.store(true,Ordering::Release);
            d.core.event("peer",json!({"ip":"192.0.2.1","udid":"test","deviceType":0,"nickname":"Background phone","summary":"coap"}));
            d.core.event("peer",json!({"bleAddr":"01","deviceType":0,"nickname":"1122334455AA","summary":"1122334455AA","bleSummary":"1122334455AA"}));
            app.manage(d);
            let _window=create_window(app.handle(),"",false)?;
            let handle=app.handle().clone();
            thread::spawn(move||{
                for _ in 0..60 {
                    thread::sleep(Duration::from_millis(400));
                    let Some(w)=handle.get_webview_window("main")else{return};
                    let _=w.eval(r#"(async()=>{
                        if(window.testing||!window.__TAURI__||!document.querySelector('.method'))return;
                        window.testing=true;
                        const call=(name,...args)=>window.__TAURI__.core.invoke('desktop',{name,args});
                        try{
                            const m=await call('Snapshot');
                            if(!m.Name||!m.Ready||m.AlwaysAllow||m.Invisible||!m.RespectFullscreen||m.Requests.length)throw Error('Invalid snapshot');
                            if(document.body.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true})))throw Error('Context menu');
                            if(document.querySelector('.detail b').innerText!==m.Name)throw Error('Name mismatch');
                            if(m.Peers.length!==1||document.querySelectorAll('.device').length!==1||document.body.innerText.includes('Background phone'))throw Error('Unexpected discovery row');
                            document.querySelector('.modes button:last-child').click();
                            await new Promise(r=>setTimeout(r,40));
                            if(!document.querySelector('textarea'))throw Error('Mode switch');
                            await call('SmokeResult',true,document.documentElement.lang)
                        }catch(e){await call('SmokeResult',false,String(e))}
                    })()"#);
                }
                handle.exit(2);
            });
            Ok(())
        }).build(tauri::generate_context!()).expect("Webview test setup");
    app.run(|_, _| {});
}
