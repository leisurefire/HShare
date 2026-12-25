//! In-process Windows Bluetooth/GATT and Wi-Fi Direct transport.
mod advert;
mod gatt;
mod oem;
mod scan;
mod wifi;

use anyhow::Result;
pub use gatt::GattStream;
use serde_json::Value;
use std::{
    sync::{
        mpsc::{self, Receiver, Sender},
        Arc, Mutex,
    },
    time::Duration,
};
use windows::{
    core::{GUID, HSTRING},
    Storage::Streams::{DataReader, DataWriter, IBuffer},
};

#[derive(Default, Debug, Clone)]
pub struct Publisher {
    pub group: String,
    pub extended: bool,
    pub manufacturer: Vec<u8>,
    pub service: Vec<u8>,
}
#[derive(Default, Debug, Clone)]
pub struct AdvSlot {
    pub mfg_company: i32,
    pub mfg_data: Vec<u8>,
    pub svc_uuid: i32,
    pub svc_data: Vec<u8>,
    pub raw_adv: Vec<u8>,
    pub raw_scan_rsp: Vec<u8>,
    pub random_mac: Vec<u8>,
    pub include_flags: Option<bool>,
}
#[derive(Default, Debug, Clone)]
pub struct AdvStartReq {
    pub compatibility: Vec<Publisher>,
    pub backend: String,
    pub realtek_dll: String,
    pub drivers_dir: String,
    pub gatt_discoverable: Option<bool>,
    pub include_flags: Option<bool>,
    pub interval_units: i32,
    pub slots: Vec<AdvSlot>,
    pub mfg_company: i32,
    pub mfg_data: Vec<u8>,
    pub ext_mfg_data: Vec<u8>,
    pub svc_uuid: i32,
    pub svc_data: Vec<u8>,
    pub single_svc_data: Vec<u8>,
    pub gatt_service_data: Vec<u8>,
    pub sec_mfg_data: Vec<u8>,
    pub sec_svc_data: Vec<u8>,
    pub use_extended: bool,
    pub single_legacy: bool,
    pub dual_legacy: bool,
    pub mfg_legacy: Option<bool>,
    pub svc_legacy: Option<bool>,
    pub gatt_server: bool,
}
#[derive(Default, Debug, Clone)]
pub struct P2pInfo {
    pub ssid: String,
    pub passphrase: String,
    pub go_ip: String,
    pub p2p_mac: String,
    pub channel: i32,
    pub freq: i32,
    pub status: String,
    pub transport: String,
}
#[derive(Default, Debug, Clone)]
pub struct P2pGcInfo {
    pub local_ip: String,
    pub ssid: String,
    pub profile: String,
    pub connected: bool,
}
#[derive(Default, Debug, Clone)]
pub struct BleAdvMfg {
    pub company: u16,
    pub data: Vec<u8>,
}
#[derive(Default, Debug, Clone)]
pub struct BleAdvSection {
    pub ty: u8,
    pub data: Vec<u8>,
}
#[derive(Default, Debug, Clone)]
pub struct BleAdvEvent {
    pub addr: String,
    pub addr_type: String,
    pub adv_type: String,
    pub rssi: i32,
    pub local_name: String,
    pub mfg: Vec<BleAdvMfg>,
    pub sections: Vec<BleAdvSection>,
}
pub enum Event {
    Adv(BleAdvEvent),
    Incoming(GattStream),
    Status(Value),
}

pub struct Bridge {
    drivers_dir: String,
    tx: Sender<Event>,
    adv: Arc<Mutex<advert::Advertising>>,
    scan: Arc<Mutex<scan::Scan>>,
    wifi: Mutex<wifi::Wifi>,
}

impl Bridge {
    pub fn new(drivers_dir: &str) -> Result<(Self, Receiver<Event>)> {
        let (tx, rx) = mpsc::channel();
        Ok((
            Self {
                drivers_dir: drivers_dir.into(),
                tx,
                adv: Default::default(),
                scan: Default::default(),
                wifi: Default::default(),
            },
            rx,
        ))
    }
    pub fn info(&self) -> Result<Value> {
        advert::info(&self.drivers_dir)
    }
    pub fn adv_start(&self, req: &AdvStartReq) -> Result<Value> {
        let mut state = self.adv.lock().unwrap();
        let result = state.start(req, &self.drivers_dir, &self.tx, &self.adv);
        // A vendor call can fail after the GATT service has been registered.
        // Don't leave an invisible, connectable advertisement behind.
        if result.is_err() {
            state.stop(false)?;
        }
        result
    }
    pub fn adv_stop(&self, keep_gatt: bool) -> Result<()> {
        self.adv.lock().unwrap().stop(keep_gatt)
    }
    pub fn adv_rearm(&self) -> Result<()> {
        self.adv.lock().unwrap().rearm()
    }
    pub fn scan_start(&self, active: bool, all: bool) -> Result<()> {
        scan::start(&self.scan, &self.tx, active, all)
    }
    pub fn scan_stop(&self) -> Result<()> {
        self.scan.lock().unwrap().stop()?;
        let _ = self.tx.send(Event::Status(
            serde_json::json!({"scan_status":"Stopped","scan_error":"Success"}),
        ));
        Ok(())
    }
    pub fn gatt_client_connect(
        &self,
        addr: &str,
        addr_type: &str,
        timeout_ms: u32,
    ) -> Result<GattStream> {
        gatt::connect(addr, addr_type, timeout_ms)
    }
    pub fn p2p_start(&self, ssid: &str, pass: &str) -> Result<P2pInfo> {
        self.wifi
            .lock()
            .unwrap()
            .start(ssid, pass, &self.drivers_dir)
    }
    pub fn p2p_stop(&self) -> Result<()> {
        self.wifi.lock().unwrap().stop()
    }
    pub fn p2p_connect_gc(&self, ssid: &str, pass: &str, timeout_ms: u32) -> Result<P2pGcInfo> {
        self.wifi.lock().unwrap().connect(ssid, pass, timeout_ms)
    }
    pub fn p2p_disconnect_gc(&self) -> Result<()> {
        self.wifi.lock().unwrap().disconnect()
    }
}

impl Drop for Bridge {
    fn drop(&mut self) {
        let _ = self.scan_stop();
        let _ = self.adv_stop(false);
        let _ = self.p2p_disconnect_gc();
        let _ = self.p2p_stop();
    }
}

fn uuid(short: u16) -> GUID {
    GUID::from_u128(((short as u128) << 96) | 0x00001000800000805f9b34fb)
}
fn buf(bytes: &[u8]) -> windows::core::Result<IBuffer> {
    let w = DataWriter::new()?;
    w.WriteBytes(bytes)?;
    w.DetachBuffer()
}
fn bytes(b: IBuffer) -> windows::core::Result<Vec<u8>> {
    let mut v = vec![0; b.Length()? as usize];
    DataReader::FromBuffer(&b)?.ReadBytes(&mut v)?;
    Ok(v)
}
fn mac(addr: u64) -> String {
    if addr == 0 {
        return String::new();
    }
    let b = addr.to_be_bytes();
    mac_bytes(&b[2..])
}
fn mac_bytes(b: &[u8]) -> String {
    b.iter()
        .map(|v| format!("{v:02X}"))
        .collect::<Vec<_>>()
        .join(":")
}

fn wait<T: windows::core::RuntimeType + 'static>(
    op: windows_future::IAsyncOperation<T>,
    ms: u64,
) -> Result<T> {
    let (tx, rx) = mpsc::channel();
    op.SetCompleted(&windows_future::AsyncOperationCompletedHandler::<T>::new(
        move |_, _| {
            let _ = tx.send(());
            Ok(())
        },
    ))?;
    match rx.recv_timeout(Duration::from_millis(ms)) {
        Ok(()) => Ok(op.GetResults()?),
        Err(_) => {
            let _ = op.Cancel();
            anyhow::bail!("WinRT timeout ({ms} ms)")
        }
    }
}

fn bt_error(n: i32) -> &'static str {
    [
        "Success",
        "RadioNotAvailable",
        "ResourceInUse",
        "DeviceNotConnected",
        "OtherError",
        "DisabledByPolicy",
        "NotSupported",
        "DisabledByUser",
        "ConsentRequired",
        "TransportNotSupported",
    ]
    .get(n as usize)
    .copied()
    .unwrap_or("Unknown")
}
