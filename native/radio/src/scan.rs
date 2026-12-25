use super::*;
use serde_json::json;
use std::{
    collections::HashMap,
    sync::atomic::{AtomicBool, Ordering},
    thread,
    time::Instant,
};
use windows::{
    Devices::Bluetooth::{Advertisement::*, BluetoothAddressType},
    Foundation::TypedEventHandler,
};

#[derive(Default)]
pub(crate) struct Scan {
    generation: u64,
    watcher: Option<BluetoothLEAdvertisementWatcher>,
    enabled: Arc<AtomicBool>,
    cancel: Option<Sender<String>>,
}

impl Scan {
    pub(crate) fn stop(&mut self) -> Result<()> {
        self.generation = self.generation.wrapping_add(1);
        self.enabled.store(false, Ordering::Release);
        if let Some(quit) = self.cancel.take() {
            let _ = quit.send("Stopped".into());
        }
        if let Some(w) = self.watcher.take() {
            w.Stop()?;
        }
        Ok(())
    }
}

pub(crate) fn start(
    state: &Arc<Mutex<Scan>>,
    tx: &Sender<Event>,
    active: bool,
    all: bool,
) -> Result<()> {
    let mut scan = state.lock().unwrap();
    scan.stop()?;
    let token = scan.generation;
    let state = Arc::downgrade(state);
    let tx = tx.clone();
    // Only this worker restarts the watcher. Cancellation invalidates both
    // queued Stopped events and delayed retries before the next start.
    thread::Builder::new()
        .name("ble-watch".into())
        .spawn(move || {
            let mut failures = 0;
            loop {
                let (quit, rx) = mpsc::channel();
                let started = Instant::now();
                let result = {
                    let Some(scan) = state.upgrade() else { return };
                    let mut scan = scan.lock().unwrap();
                    if scan.generation != token {
                        return;
                    }
                    let active = active && !matches!(failures, 2 | 3);
                    let mut extended = matches!(failures, 0 | 6);
                    scan.enabled = Arc::new(AtomicBool::new(true));
                    scan.cancel = Some(quit.clone());
                    watch(&tx, quit, active, all, &mut extended, scan.enabled.clone()).map(|w| {
                        scan.watcher = Some(w);
                        let mode = if !active {
                            "Passive"
                        } else if extended {
                            "ActiveExtended"
                        } else {
                            "Active"
                        };
                        let _ = tx.send(Event::Status(
                            json!({"scan_status":mode,"scan_error":"Success"}),
                        ));
                    })
                };
                let reason = match result {
                    Ok(()) => match rx.recv() {
                        Ok(s) => s,
                        Err(_) => return,
                    },
                    Err(e) => e.to_string(),
                };
                {
                    let Some(scan) = state.upgrade() else { return };
                    let mut scan = scan.lock().unwrap();
                    if scan.generation != token {
                        return;
                    }
                    scan.watcher.take();
                    scan.cancel.take();
                    scan.enabled.store(false, Ordering::Release);
                    let _ = tx.send(Event::Status(
                        json!({"scan_status":"Retrying","scan_error":reason}),
                    ));
                }
                failures = if started.elapsed() > Duration::from_secs(30) {
                    0
                } else if failures == 6 {
                    3
                } else {
                    failures
                };
                thread::sleep(Duration::from_millis(match failures {
                    0 => 1000,
                    1 => 2500,
                    2 => 5000,
                    _ => 15000,
                }));
                failures += 1;
            }
        })?;
    Ok(())
}
fn watch(
    tx: &Sender<Event>,
    quit: Sender<String>,
    active: bool,
    all: bool,
    extended: &mut bool,
    enabled: Arc<AtomicBool>,
) -> Result<BluetoothLEAdvertisementWatcher> {
    let w = BluetoothLEAdvertisementWatcher::new()?;
    w.SetScanningMode(if active {
        BluetoothLEScanningMode::Active
    } else {
        BluetoothLEScanningMode::Passive
    })?;
    *extended = *extended && w.SetAllowExtendedAdvertisements(true).is_ok();
    let recent = Mutex::new(HashMap::new());
    let tx = tx.clone();
    w.Received(&TypedEventHandler::<
        BluetoothLEAdvertisementWatcher,
        BluetoothLEAdvertisementReceivedEventArgs,
    >::new(move |_, e| {
        if !enabled.load(Ordering::Acquire) {
            return Ok(());
        }
        if let Some(e) = e.as_ref() {
            if let Ok(Some(adv)) = decode(&recent, e, all) {
                let _ = tx.send(Event::Adv(adv));
            }
        }
        Ok(())
    }))?;
    w.Stopped(&TypedEventHandler::<
        BluetoothLEAdvertisementWatcher,
        BluetoothLEAdvertisementWatcherStoppedEventArgs,
    >::new(move |_, e| {
        let _ = quit.send(
            e.as_ref()
                .and_then(|e| e.Error().ok())
                .map(|e| bt_error(e.0))
                .unwrap_or("Stopped")
                .to_owned(),
        );
        Ok(())
    }))?;
    w.Start()?;
    for _ in 0..60 {
        if w.Status()? != BluetoothLEAdvertisementWatcherStatus::Created {
            break;
        }
        thread::sleep(Duration::from_millis(25));
    }
    if w.Status()? != BluetoothLEAdvertisementWatcherStatus::Started {
        let _ = w.Stop();
        anyhow::bail!("Watcher did not start")
    }
    Ok(w)
}
fn decode(
    recent: &Mutex<HashMap<u64, Instant>>,
    e: &BluetoothLEAdvertisementReceivedEventArgs,
    all: bool,
) -> Result<Option<BleAdvEvent>> {
    let ad = e.Advertisement()?;
    let mut matched = all;
    let mut mfg = Vec::new();
    for m in ad.ManufacturerData()? {
        let company = m.CompanyId()?;
        matched |= matches!(company, 0x027d | 0x09c6);
        mfg.push(BleAdvMfg {
            company,
            data: bytes(m.Data()?)?,
        });
    }
    let mut sections = Vec::new();
    for s in ad.DataSections()? {
        let ty = s.DataType()?;
        if !matches!(ty, 0x16 | 0x09 | 0x08 | 0x03 | 0x02) {
            continue;
        }
        let data = bytes(s.Data()?)?;
        matched |= ty == 0x16 && data.starts_with(&[0x35, 0xfe]);
        sections.push(BleAdvSection { ty, data });
    }
    let addr = e.BluetoothAddress()?;
    let kind = e.AdvertisementType()?;
    let mut map = recent.lock().unwrap();
    if matched {
        if map.len() >= 512 {
            map.clear()
        }
        map.insert(addr, Instant::now());
    } else if kind != BluetoothLEAdvertisementType::ScanResponse
        || !map
            .get(&addr)
            .is_some_and(|t| t.elapsed() < Duration::from_secs(15))
    {
        return Ok(None);
    }
    let addr_type = match e.BluetoothAddressType() {
        Ok(BluetoothAddressType::Public) => "public",
        Ok(BluetoothAddressType::Random) => "random",
        _ => "unspecified",
    };
    let adv_type = [
        "ConnectableUndirected",
        "ConnectableDirected",
        "ScannableUndirected",
        "NonConnectableUndirected",
        "ScanResponse",
        "Extended",
    ]
    .get(kind.0 as usize)
    .copied()
    .unwrap_or("Unknown");
    Ok(Some(BleAdvEvent {
        addr: mac(addr),
        addr_type: addr_type.to_string(),
        adv_type: adv_type.to_string(),
        rssi: e.RawSignalStrengthInDBm()? as i32,
        local_name: ad.LocalName()?.to_string(),
        mfg,
        sections,
    }))
}
