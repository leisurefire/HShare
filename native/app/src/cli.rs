// SPDX-License-Identifier: GPL-3.0-only
//! Headless CLI. Uses the same in-process transport as the desktop.
mod web;
use hshare::{files, Core};
use serde_json::{json, Value};
use std::{
    env, fs,
    io::{self, BufRead},
    net::TcpListener,
    path::PathBuf,
    process::ExitCode,
    sync::{
        mpsc::{self, Receiver},
        Arc,
    },
    thread,
    time::{Duration, Instant},
};

const HELP: &str = r#"honshare - HONOR/Huawei Share protocol peer

Usage:
  honshare serve    [flags]                 run peer + web UI (http://127.0.0.1:8640)
  honshare discover [flags]                 discover nearby devices
  honshare send     [flags] <device> <files-or-directories...>
  honshare sendtext [flags] <device> <text...>
  honshare receive  [flags]                 receive files automatically
  honshare version

Common flags:
  -name <nickname>        device name          -btname <name> Bluetooth-style name
  -tcp <port>             control (16778)      -udp <port> discovery (16777)
  -dtcp <port>            DTCP (57849)         -dfile <port> DFile (63127), -1 disables
  -dir <path>             receive directory (default %USERPROFILE%\Downloads\HONOR Share)
  -auto                   automatically accept transfers
  -summary <hex>          32-hex device summary (default derived from name)
  -type <number>          phone 0, PC 3, TV 4, tablet 5
  -coap=false             disable CoAP discovery
  -udid <hex>             override derived CoAP UDID
  -ble=false              disable Bluetooth
  -ble-backend <name>     winrt (default), intel-ioctl, realtek-ioctl, qualcomm-hci,
                          mediatek-ioctl, realtek-dll, auto-oem
  -ble-mode <mode>        single-legacy (default), compat, compact, single-0e-name,
                          gatt-0e, gatt-0e-pure, gatt-0e-dual, gatt-svc, ext,
                          ext-inline, sec, huawei, all
  -realtek-dll <path>     optional Realtek DLL
  -drivers-dir <path>     optional external drivers
  -stack <name>           dual (default), honor, huawei
  -debug-ble              log BLE advertisements

Command options:
  serve    -web <address> -seed <file>
  discover -timeout <seconds> (default 4)
  receive  -timeout <seconds> (default 0, run until interrupted)
  send     -wait <seconds> (default 4) -text <message>
  sendtext -wait <seconds> (default 4)
"#;

type CliResult<T> = Result<T, String>;
fn s<'a>(v: &'a Value, key: &str) -> &'a str {
    v[key].as_str().unwrap_or_default()
}

struct Args {
    command: String,
    config: Value,
    web: String,
    seed: Option<PathBuf>,
    delay: Duration,
    target: String,
    paths: Vec<PathBuf>,
    message: Option<String>,
}

fn boolean(key: &str, raw: &str) -> CliResult<bool> {
    match raw.to_ascii_lowercase().as_str() {
        "1" | "t" | "true" => Ok(true),
        "0" | "f" | "false" => Ok(false),
        _ => Err(format!("invalid boolean for -{key}: {raw}")),
    }
}

impl Args {
    fn parse(command: String, args: Vec<String>) -> CliResult<Self> {
        let mut delay = if command == "receive" { 0 } else { 4 };
        let mut web = "127.0.0.1:8640".to_string();
        let mut seed = None;
        let mut message = None;
        let mut config = json!({
            "nickname":"","device":"","folder":"","summary":"","udid":"",
            "tcp":16778,"udp":16777,"dtcp":0,"dfile":0,"type":3,
            "ble":true,"coap":true,"auto_accept":false,"active":true,
            "stack":"dual","backend":"winrt","mode":"single-legacy","debug":false,
            "realtek_dll":"","drivers_dir":"","require_session":false
        });
        let mut rest = args.into_iter().peekable();
        while rest.peek().is_some_and(|v| v.starts_with('-') && v != "-") {
            let token = rest.next().unwrap();
            if token == "--" {
                break;
            }
            let key = token.trim_start_matches('-');
            let (key, inline) = key
                .split_once('=')
                .map_or((key, None), |(k, v)| (k, Some(v)));
            let boolean_field = match key {
                "auto" => Some("auto_accept"),
                "ble" => Some("ble"),
                "coap" => Some("coap"),
                "debug-ble" => Some("debug"),
                _ => None,
            };
            if let Some(k) = boolean_field {
                config[k] = json!(boolean(key, inline.unwrap_or("true"))?);
                continue;
            }
            let arg = match inline {
                Some(v) => v.to_owned(),
                None => rest
                    .next()
                    .ok_or_else(|| format!("missing value for -{key}"))?,
            };
            let invalid = || format!("invalid value for -{key}: {arg}");
            match key {
                "tcp" | "udp" | "dtcp" | "dfile" => {
                    let n = arg.parse::<i32>().map_err(|_| invalid())?;
                    if !(-1..=65535).contains(&n) {
                        return Err(invalid());
                    }
                    config[key] = json!(if n < 0 && matches!(key, "tcp" | "udp") {
                        0
                    } else {
                        n
                    });
                }
                "type" => config[key] = json!(arg.parse::<u8>().map_err(|_| invalid())?),
                "name" => config["nickname"] = arg.into(),
                "btname" => config["device"] = arg.into(),
                "dir" => config["folder"] = arg.into(),
                "ble-backend" => config["backend"] = arg.into(),
                "ble-mode" => config["mode"] = arg.into(),
                "drivers-dir" => config["drivers_dir"] = arg.into(),
                "realtek-dll" => config["realtek_dll"] = arg.into(),
                "udid" | "summary" | "stack" => config[key] = arg.into(),
                // Old command lines remain valid. No child executable is
                // loaded or launched by the in-process WinRT transport.
                "winrt" => {
                    if !arg.is_empty() {
                        eprintln!("-winrt is obsolete. Using built-in Windows support.")
                    }
                }
                "web" if command == "serve" => {
                    if !arg.is_empty() {
                        web = arg
                    }
                }
                "seed" if command == "serve" => {
                    if !arg.is_empty() {
                        seed = Some(PathBuf::from(arg))
                    }
                }
                "timeout" if matches!(command.as_str(), "receive" | "discover") => {
                    delay = arg.parse::<u32>().map_err(|_| invalid())?
                }
                "wait" if matches!(command.as_str(), "send" | "sendtext") => {
                    delay = arg.parse::<u32>().map_err(|_| invalid())?
                }
                "text" if command == "send" => {
                    if !arg.is_empty() {
                        message = Some(arg)
                    }
                }
                _ => return Err(format!("unknown option -{key}")),
            }
        }
        let mut target = String::new();
        let mut paths = vec![];
        match command.as_str() {
            "send" | "sendtext" => {
                target = rest.next().ok_or("device required")?;
                if command == "sendtext" {
                    let words = rest.collect::<Vec<_>>();
                    if words.is_empty() {
                        return Err("message required".into());
                    }
                    message = Some(words.join(" "));
                } else if message.is_none() {
                    paths = rest.map(PathBuf::from).collect();
                    if paths.is_empty() {
                        return Err("no files given".into());
                    }
                }
            }
            "receive" => config["auto_accept"] = true.into(),
            "serve" | "discover" => (),
            _ => return Err(format!("unknown command {command}")),
        }
        if s(&config, "nickname").is_empty() {
            config["nickname"] = env::var("COMPUTERNAME")
                .unwrap_or_else(|_| "HShare".into())
                .into();
        }
        if s(&config, "device").is_empty() {
            config["device"] = config["nickname"].clone();
        }
        if s(&config, "folder").is_empty() {
            config["folder"] = json!(
                PathBuf::from(env::var_os("USERPROFILE").unwrap_or_default())
                    .join("Downloads")
                    .join("HONOR Share")
            );
        }
        if let Some(p) = &seed {
            match fs::read_to_string(p) {
                Ok(v) => config["summary"] = v.trim().into(),
                Err(e) if e.kind() == io::ErrorKind::NotFound => (),
                Err(e) => return Err(e.to_string()),
            }
        }
        Ok(Self {
            command,
            config,
            web,
            seed,
            delay: Duration::from_secs(delay.into()),
            target,
            paths,
            message,
        })
    }
}

fn print_devices(core: &Core) {
    let devices = core.peers();
    if devices.is_empty() {
        println!("(no devices found)");
        return;
    }
    println!(
        "{:18} {:24} {:20} {:10} {:6} EXTRA",
        "SUMMARY", "NICKNAME", "ADDR / IP", "TRANSPORT", "RSSI"
    );
    for d in devices {
        let get = |key| s(&d, key);
        let sum = if !get("bleSummary").is_empty() {
            get("bleSummary")
        } else {
            get("summary")
        };
        let summary = if sum.len() > 16 {
            format!("{}…", &sum[..sum.floor_char_boundary(16)])
        } else {
            sum.into()
        };
        let mut nick = get("nickname").to_owned();
        if nick.chars().count() > 24 {
            nick = nick.chars().take(23).chain(['~']).collect();
        }
        let addr = if !get("bleAddr").is_empty() {
            get("bleAddr").to_owned()
        } else if !get("ip").is_empty() && d["port"].as_u64().unwrap_or(0) > 0 {
            format!("{}:{}", get("ip"), d["port"])
        } else {
            get("ip").into()
        };
        let transport = if get("transport").is_empty() {
            "lan"
        } else {
            get("transport")
        };
        let rssi = d["rssi"]
            .as_i64()
            .filter(|n| *n != 0)
            .map_or("-".to_string(), |n| n.to_string());
        let extra = if d["isHuawei"] == true {
            "Huawei/OHOS".into()
        } else if !get("bleAddr").is_empty() {
            "HONOR".into()
        } else if get("udid").len() > 12 {
            format!("udid:{}…", get("udid").chars().take(12).collect::<String>())
        } else {
            String::new()
        };
        println!("{summary:18} {nick:24} {addr:20} {transport:10} {rssi:6} {extra}");
    }
}

fn event_line(e: &Value, verbose: bool) {
    let data = &e["data"];
    let now = if verbose {
        chrono::Local::now().format("[%H:%M:%S] ").to_string()
    } else {
        String::new()
    };
    match s(e, "kind") {
        "device_found" => {
            let name = s(data, "nickname");
            let summary = s(data, "summary");
            if !s(data, "bleAddr").is_empty() {
                println!(
                    "{now}found [BLE]: {name} ({summary}) ble={} rssi={}",
                    s(data, "bleAddr"),
                    data["rssi"]
                );
            } else {
                println!(
                    "{now}found [LAN]: {name} ({summary}) at {}:{}",
                    s(data, "ip"),
                    data["port"]
                );
            }
        }
        "incoming" if verbose => {
            let id = s(data, "id");
            println!(
                "{now}incoming from {} ({id}) - type 'a {id}' / 'r {id}' or accept in web UI",
                s(data, "peer")
            );
        }
        kind @ ("device_lost" | "done" | "error" | "reject" | "text" | "accept" | "log")
            if verbose =>
        {
            let message = if s(e, "message").is_empty() {
                s(data, "error")
            } else {
                s(e, "message")
            };
            println!("{now}{kind}: {message} {}", s(data, "id"));
        }
        _ => (),
    }
}

fn terminal(core: &Arc<Core>, line: &str) -> bool {
    let fields: Vec<_> = line.split_whitespace().collect();
    let result = match fields.as_slice() {
        ["q" | "quit" | "exit"] => {
            println!("bye");
            return true;
        }
        ["d" | "devices"] => {
            print_devices(core);
            return false;
        }
        ["a" | "accept", id] => core.decide(id, true).map(|()| println!("accepted {id}")),
        ["r" | "reject", id] => core.decide(id, false).map(|()| println!("rejected {id}")),
        ["m" | "mode", mode] => core
            .configure("", mode, "")
            .map(|()| println!("ble mode -> {mode} {}", core.radio_info())),
        ["b" | "backend", backend] => core
            .configure(backend, "", "")
            .map(|()| println!("ble backend -> {backend} {}", core.radio_info())),
        ["s" | "stack", stack] => core
            .configure("", "", stack)
            .map(|()| println!("stack -> {stack} {}", core.radio_info())),
        _ => return false,
    };
    if let Err(e) = result {
        eprintln!("error: {e}")
    }
    false
}

fn conflicts() -> Vec<String> {
    use windows_sys::Win32::{
        Foundation::{CloseHandle, INVALID_HANDLE_VALUE},
        System::Diagnostics::ToolHelp::*,
    };
    let known = [
        "HnTrustCircleService.exe",
        "HiConnectivityService.exe",
        "NearbyService.exe",
        "MateBookService.exe",
        "HwDistributedMainService.exe",
        "DistributedFileService.exe",
        "HnrSmService.exe",
        "HonorShare.exe",
        "HonorConnect.exe",
    ];
    let mut found = vec![];
    // Snapshot the process names in-process, without launching tasklist.
    unsafe {
        let handle = CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0);
        if handle == INVALID_HANDLE_VALUE {
            return found;
        }
        let mut row = PROCESSENTRY32W {
            dwSize: std::mem::size_of::<PROCESSENTRY32W>() as u32,
            ..Default::default()
        };
        let mut ok = Process32FirstW(handle, &mut row);
        while ok != 0 {
            let exe = String::from_utf16_lossy(
                row.szExeFile.split(|&v| v == 0).next().unwrap_or_default(),
            );
            if known.iter().any(|name| name.eq_ignore_ascii_case(&exe)) && !found.contains(&exe) {
                found.push(exe);
            }
            ok = Process32NextW(handle, &mut row);
        }
        CloseHandle(handle);
    }
    found
}

fn serve(core: &Arc<Core>, args: &Args, events: Receiver<Value>) -> CliResult<()> {
    let listener = TcpListener::bind(&args.web).map_err(|e| format!("web: {e}"))?;
    let address = listener.local_addr().map_err(|e| e.to_string())?;
    let c = core.config();
    if let Some(seed) = &args.seed {
        if s(&args.config, "summary").is_empty() {
            use io::Write;
            let mut file = fs::OpenOptions::new()
                .append(true)
                .create(true)
                .open(seed)
                .map_err(|e| e.to_string())?;
            if file.metadata().map_err(|e| e.to_string())?.len() == 0 {
                file.write_all(s(&c, "summary").as_bytes())
                    .map_err(|e| e.to_string())?;
            }
        }
    }
    let info = core.radio_info();
    let ble = if info["enabled"] == true {
        format!(
            "active (backend={}/{} stack={} mode={} summary={} bt={} freq={}MHz adapter={})",
            s(&info, "backend"),
            s(&info, "backend_used"),
            s(&info, "stack"),
            s(&info, "adv_mode"),
            s(&info, "ble_summary"),
            s(&info, "bt_mac"),
            info["wifi_freq"],
            s(&info, "radio_vendor")
        )
    } else {
        "disabled".to_string()
    };
    println!("HONOR/Huawei Share peer running\n  name    : {}\n  btname  : {}\n  summary : {}\n  ble     : {ble}\n  control : tcp/{}\n  discovery: udp/{}\n  coap    : {}\n  dfile   : udp/{}\n  dtcp    : tcp/{}\n  receive : {}\n  web     : http://{address}",
        s(&c,"nickname"),s(&c,"device"),s(&c,"summary"),c["tcp"],c["udp"],
        if c["coap"]==true{"udp/5684 + udp/5700"}else{"disabled"},c["dfile"],c["dtcp"],s(&c,"folder"));
    if !matches!(s(&info, "backend_used"), "" | "winrt") {
        println!(
            "  [NOTICE] OEM BLE backend {} active (opt-in only).",
            info["backend_used"]
        );
    }
    let found = conflicts();
    if !found.is_empty() {
        println!(
            "  [WARN] Vendor Share service(s) running ({}). They may hold BLE GATT 0xFE35.",
            found.join(", ")
        );
    }
    let (tx, rx) = mpsc::channel();
    let server = core.clone();
    let failed = tx.clone();
    thread::spawn(move || {
        let _ = failed.send(web::run(listener, server));
    });
    let control = core.clone();
    thread::spawn(move || {
        for line in io::stdin().lock().lines().map_while(Result::ok) {
            if terminal(&control, &line) {
                let _ = tx.send(Ok(()));
                break;
            }
        }
    });
    thread::spawn(move || {
        for event in events {
            event_line(&event, true)
        }
    });
    rx.recv().map_err(|e| e.to_string())?
}

fn run(core: &Arc<Core>, args: Args, events: Receiver<Value>) -> CliResult<()> {
    core.start()?;
    match args.command.as_str() {
        "serve" => return serve(core, &args, events),
        "receive" => {
            let c = core.config();
            println!(
                "receiving as {} ({}) into {}",
                s(&c, "nickname"),
                s(&c, "summary"),
                s(&c, "folder")
            );
            drop(events);
            if args.delay.is_zero() {
                loop {
                    thread::park()
                }
            }
            thread::sleep(args.delay);
            return Ok(());
        }
        _ => (),
    }
    let until = Instant::now() + args.delay;
    while let Some(remaining) = until.checked_duration_since(Instant::now()) {
        let Ok(event) = events.recv_timeout(remaining) else {
            break;
        };
        event_line(&event, false);
    }
    drop(events);
    print_devices(core);
    if args.command == "discover" {
        return Ok(());
    }
    let items = files::select(&args.paths).map_err(|e| e.to_string())?;
    let id = core.send(&args.target, &items, args.message.as_deref())?;
    if args.command == "sendtext" {
        println!("text sent");
    } else if let Some(t) = core.tasks().into_iter().find(|t| t["id"] == id) {
        let names = t["files"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .collect::<Vec<_>>()
            .join(", ");
        println!(
            "sent: {names} -> {} ({} bytes)",
            s(&t, "peerName"),
            t["done"]
        );
    }
    Ok(())
}

fn main() -> ExitCode {
    let mut it = env::args().skip(1);
    let Some(command) = it.next() else {
        eprint!("{HELP}");
        return ExitCode::from(2);
    };
    let args: Vec<_> = it.collect();
    if command == "version" {
        println!(
            "honshare {} (protocol honorshare v2)",
            env!("CARGO_PKG_VERSION")
        );
        return ExitCode::SUCCESS;
    }
    if matches!(command.as_str(), "-h" | "--help" | "help")
        || args
            .first()
            .is_some_and(|x| matches!(x.as_str(), "-h" | "-help" | "--help"))
    {
        print!("{HELP}");
        return ExitCode::SUCCESS;
    }
    let args = match Args::parse(command, args) {
        Ok(a) => a,
        Err(e) => {
            eprintln!("{e}\n{HELP}");
            return ExitCode::from(2);
        }
    };
    let core = Core::new(args.config.clone());
    let result = run(&core, args, core.subscribe());
    core.shutdown();
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("error: {e}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    fn args(cmd: &str, words: &[&str]) -> CliResult<Args> {
        Args::parse(cmd.into(), words.iter().map(|s| s.to_string()).collect())
    }
    #[test]
    fn cli_compatibility() {
        let send = args(
            "sendtext",
            &[
                "-ble=false",
                "-name",
                "设备",
                "--wait=2",
                "Phone",
                "hello",
                "-world",
            ],
        )
        .unwrap();
        assert_eq!(send.config["ble"], false);
        assert_eq!(send.config["device"], "设备");
        assert_eq!(send.target, "Phone");
        assert_eq!(send.message.as_deref(), Some("hello -world"));
        assert_eq!(send.delay, Duration::from_secs(2));
        assert_eq!(
            args("receive", &["-auto=false"]).unwrap().config["auto_accept"],
            true
        );
        assert_eq!(
            args("serve", &["-ble-backend", "auto-oem", "-dtcp", "-1"])
                .unwrap()
                .config["dtcp"],
            -1
        );
        assert!(args("send", &["target"]).is_err());
        assert!(args("serve", &["-tcp=65536"]).is_err());
    }
}
