//! OEM advertising extensions. Open only an identified adapter; all ABI
//! payloads use the exact little-endian on-wire layout, not Rust structs.
use super::*;
use anyhow::{bail, ensure, Context};
use std::{
    mem::size_of,
    os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle},
    path::{Path, PathBuf},
    thread,
};
use windows::{
    core::{s, PCSTR, PCWSTR},
    Win32::{
        Devices::{Bluetooth::*, DeviceAndDriverInstallation::*},
        Foundation::{FreeLibrary, HANDLE, HMODULE},
        Storage::FileSystem::*,
        System::{LibraryLoader::*, IO::DeviceIoControl},
    },
};

const RTK: &str = r"\\.\BtFilter";
const MTK: &str = r"\\.\mtkbtfilter";
const FEATURES: [u16; 5] = [0xfbe8, 0xfbe9, 0xfbeb, 0xfbed, 0xfbef];

struct Device(OwnedHandle);
impl Device {
    fn file(path: &str, shared: bool) -> Result<Self> {
        let share = if shared {
            FILE_SHARE_READ | FILE_SHARE_WRITE
        } else {
            FILE_SHARE_MODE(0)
        };
        unsafe {
            let h = CreateFileW(
                &HSTRING::from(path),
                0xc0000000,
                share,
                None,
                OPEN_EXISTING,
                FILE_ATTRIBUTE_NORMAL,
                None,
            )?;
            Ok(Self(OwnedHandle::from_raw_handle(h.0)))
        }
    }
    fn raw(&self) -> HANDLE {
        HANDLE(self.0.as_raw_handle())
    }
    fn call(&self, code: u32, data: &[u8], out: &mut [u8]) -> Result<usize> {
        let mut n = 0;
        // Synchronous handle: buffers remain live until DeviceIoControl returns.
        unsafe {
            DeviceIoControl(
                self.raw(),
                code,
                (!data.is_empty()).then_some(data.as_ptr().cast()),
                data.len() as u32,
                (!out.is_empty()).then_some(out.as_mut_ptr().cast()),
                out.len() as u32,
                Some(&mut n),
                None,
            )
        }
        .with_context(|| format!("IOCTL {code:#x}"))?;
        Ok(n as usize)
    }
    fn send(&self, code: u32, data: &[u8]) -> Result<()> {
        self.call(code, data, &mut [])?;
        Ok(())
    }
    fn realtek(&self, code: u32, data: &[u8]) -> Result<()> {
        let mut out = [0; 4];
        let n = match self.call(code, data, &mut out) {
            // The Realtek filter may acknowledge a queued request with
            // ERROR_IO_PENDING even on the synchronous device handle.
            Err(e)
                if e.downcast_ref::<windows::core::Error>()
                    .is_some_and(|err| err.code() == windows::core::HRESULT::from_win32(997)) =>
            {
                return Ok(())
            }
            result => result?,
        };
        let status = u32::from_le_bytes(out);
        ensure!(
            n < 4 || status == 0,
            "Realtek IOCTL {code:#x} driver status={status}"
        );
        Ok(())
    }
    fn qualcomm(&self, mfg: u16, data: &[u8]) -> Result<()> {
        let mut v = (mfg as u32).to_le_bytes().to_vec();
        v.extend([0, 1, 0x54, 0xfd, data.len() as u8]);
        v.extend(data);
        self.call(0x410050, &v, &mut [0; 256])?;
        Ok(())
    }
    fn mediatek(&self, op: u16, data: &[u8]) -> Result<()> {
        let mut v = vec![1];
        v.extend(op.to_le_bytes());
        v.push(data.len() as u8);
        v.extend(data);
        let mut out = [0; 0x104];
        let n = self.call(0x223418, &v, &mut out)?;
        let status = match &out[..n] {
            [4, 0x0e, _, _, _, _, st, ..] | [0x0e, _, _, _, _, st, ..] => *st,
            _ => 0,
        };
        ensure!(status == 0, "MediaTek HCI {op:#x} status={status}");
        Ok(())
    }
}
struct DeviceList(HDEVINFO);
impl Drop for DeviceList {
    fn drop(&mut self) {
        unsafe {
            let _ = SetupDiDestroyDeviceInfoList(self.0);
        }
    }
}
fn intel_device(guid: GUID) -> Result<Device> {
    unsafe {
        let list = DeviceList(SetupDiGetClassDevsW(
            Some(&guid),
            PCWSTR::null(),
            None,
            DIGCF_PRESENT | DIGCF_DEVICEINTERFACE,
        )?);
        let mut info = SP_DEVICE_INTERFACE_DATA {
            cbSize: size_of::<SP_DEVICE_INTERFACE_DATA>() as u32,
            ..Default::default()
        };
        SetupDiEnumDeviceInterfaces(list.0, None, &guid, 0, &mut info)?;
        let mut n = 0;
        let _ = SetupDiGetDeviceInterfaceDetailW(list.0, &info, None, 0, Some(&mut n), None);
        ensure!((8..=65536).contains(&n), "invalid device interface length");
        let mut storage = vec![0_u32; (n as usize).div_ceil(4)];
        let detail = storage
            .as_mut_ptr()
            .cast::<SP_DEVICE_INTERFACE_DETAIL_DATA_W>();
        (*detail).cbSize = size_of::<SP_DEVICE_INTERFACE_DETAIL_DATA_W>() as u32;
        SetupDiGetDeviceInterfaceDetailW(list.0, &info, Some(detail), n, None, None)?;
        let chars = std::slice::from_raw_parts(
            std::ptr::addr_of!((*detail).DevicePath).cast::<u16>(),
            (n as usize - 4) / 2,
        );
        let path = String::from_utf16(chars.split(|c| *c == 0).next().unwrap_or_default())?;
        Device::file(&path, true)
    }
}
fn intel() -> Result<(Device, &'static str, u32)> {
    for (name, guid) in [
        ("honor", 0xea008209077141d9b3f6844a2b10aa95),
        ("huawei", 0xe8fde9e7195a459f9c51dc148f3d4115),
    ] {
        if let Ok(d) = intel_device(GUID::from_u128(guid)) {
            let mut version = [0; 4];
            if d.call(0xffdc3a1c, &[], &mut version)? == 4 {
                return Ok((d, name, u32::from_le_bytes(version)));
            }
        }
    }
    bail!("No Intel OEM Bluetooth Multi-Adv interface found")
}
fn qualcomm() -> Result<(Device, u16)> {
    unsafe {
        let fp = BLUETOOTH_FIND_RADIO_PARAMS {
            dwSize: size_of::<BLUETOOTH_FIND_RADIO_PARAMS>() as u32,
        };
        let mut h = HANDLE::default();
        let finder = BluetoothFindFirstRadio(&fp, &mut h)?;
        let _ = BluetoothFindRadioClose(finder);
        ensure!(!h.is_invalid(), "no Bluetooth radio");
        let radio = Device(OwnedHandle::from_raw_handle(h.0));
        let mut info = BLUETOOTH_RADIO_INFO {
            dwSize: size_of::<BLUETOOTH_RADIO_INFO>() as u32,
            ..Default::default()
        };
        ensure!(
            BluetoothGetRadioInfo(h, &mut info) == 0
                && matches!(info.manufacturer, 0x001d | 0x0045),
            "Bluetooth radio changed or unsupported"
        );
        Ok((radio, info.manufacturer))
    }
}

fn locate(name: &str, explicit: &str, dir: &str) -> String {
    let mut paths = vec![];
    if !explicit.is_empty() {
        let p = Path::new(explicit);
        paths.push(if p.is_dir() {
            p.join(name)
        } else {
            p.to_owned()
        });
    }
    if !dir.is_empty() {
        paths.push(Path::new(dir).join(name))
    }
    let env = |key: &str| {
        std::env::var_os(key)
            .filter(|s| !s.is_empty())
            .map(PathBuf::from)
    };
    if let Some(d) = env("HSHARE_DRIVERS_DIR") {
        paths.push(d.join(name));
    }
    if let Some(d) = std::env::current_exe()
        .ok()
        .and_then(|p| p.parent().map(Path::to_path_buf))
    {
        paths.push(d.join("drivers").join(name))
    }
    if let Some(d) = env("LOCALAPPDATA") {
        paths.push(d.join(r"HShare\drivers").join(name))
    }
    if name == "MurocApi.dll" {
        if let Ok(d) = windows_registry::LOCAL_MACHINE
            .open(r"SOFTWARE\Intel\Wireless")
            .and_then(|k| k.get_string("PROSetBinDir"))
        {
            if !d.is_empty() {
                paths.push(Path::new(&d).join(name))
            }
        }
        if let Some(d) = env("ProgramFiles") {
            for p in [r"Intel\WiFi\bin", r"Intel\Wireless\bin"] {
                paths.push(d.join(p).join(name))
            }
        }
    } else {
        for (key, p) in [
            ("ProgramFiles", r"Huawei\PCManager"),
            ("ProgramFiles(x86)", r"Huawei\PCManager"),
            ("ProgramFiles", r"HONOR\PCManager"),
            ("ProgramFiles", r"HONOR\TrustCircle"),
        ] {
            if let Some(d) = env(key) {
                paths.push(d.join(p).join(name))
            }
        }
    }
    paths
        .into_iter()
        .find(|p| p.is_file())
        .and_then(|p| std::path::absolute(p).ok())
        .map(|p| p.to_string_lossy().into_owned())
        .unwrap_or_default()
}
struct Library(usize);
impl Library {
    fn open(path: &str) -> Result<Self> {
        ensure!(
            !path.is_empty() && Path::new(path).is_absolute(),
            "external driver component not found"
        );
        let module = unsafe {
            LoadLibraryExW(
                &HSTRING::from(path),
                None,
                LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32,
            )
        }?;
        Ok(Self(module.0 as usize))
    }
    fn symbol(&self, name: PCSTR) -> Result<unsafe extern "system" fn() -> isize> {
        unsafe { GetProcAddress(HMODULE(self.0 as _), name) }
            .context("missing driver component export")
    }
}
impl Drop for Library {
    fn drop(&mut self) {
        unsafe {
            let _ = FreeLibrary(HMODULE(self.0 as _));
        }
    }
}
pub struct PreferredChannel {
    _lib: Library,
    reset: unsafe extern "C" fn() -> i32,
}
impl PreferredChannel {
    pub fn set(channel: i32, dir: &str) -> Result<Self> {
        ensure!((36..=165).contains(&channel), "not 5 GHz");
        let lib = Library::open(&locate("MurocApi.dll", "", dir))?;
        // MurocApi uses cdecl, a 0x9c-byte request with the channel at offset 8.
        unsafe {
            let set: unsafe extern "C" fn(*const u8, i32) -> i32 =
                std::mem::transmute(lib.symbol(s!("WifiPanSetPreferredChannelSettings"))?);
            let reset: unsafe extern "C" fn() -> i32 =
                std::mem::transmute(lib.symbol(s!("WifiPanResetPreferredChannelSettings"))?);
            let mut data = [0u8; 0x9c];
            data[0] = 0x9c;
            data[4] = 1;
            data[8] = channel as u8;
            ensure!(
                set(data.as_ptr(), data.len() as i32) == 0,
                "preferred channel rejected"
            );
            Ok(Self { _lib: lib, reset })
        }
    }
}
impl Drop for PreferredChannel {
    fn drop(&mut self) {
        unsafe {
            (self.reset)();
        }
    }
}

struct RtkDll {
    _lib: Library,
    handle: usize,
    close: unsafe extern "C" fn(usize),
    send: unsafe extern "C" fn(u8, usize, *const u8, i32, *const u8, i32) -> i32,
    disable: unsafe extern "C" fn(u8, usize) -> i32,
}
impl RtkDll {
    fn open(path: &str) -> Result<Self> {
        let lib = Library::open(path)?;
        // Keep the module alive until after RtkApplCloseDevice. Only the named
        // exports are resolved and invoked using the vendor's x64 cdecl ABI.
        unsafe {
            let open: unsafe extern "C" fn(*mut usize) -> i32 =
                std::mem::transmute(lib.symbol(s!("RtkApplOpenDevice"))?);
            let close: unsafe extern "C" fn(usize) =
                std::mem::transmute(lib.symbol(s!("RtkApplCloseDevice"))?);
            let send: unsafe extern "C" fn(u8, usize, *const u8, i32, *const u8, i32) -> i32 =
                std::mem::transmute(lib.symbol(s!("RtkApplSendAdv"))?);
            let disable: unsafe extern "C" fn(u8, usize) -> i32 =
                std::mem::transmute(lib.symbol(s!("RtkApplCloseAdv"))?);
            let mut handle = 0;
            let rc = open(&mut handle);
            ensure!(
                rc == 0 && handle != 0 && handle != usize::MAX,
                "RtkApplOpenDevice failed: {rc}"
            );
            Ok(Self {
                _lib: lib,
                handle,
                close,
                send,
                disable,
            })
        }
    }
}
impl Drop for RtkDll {
    fn drop(&mut self) {
        unsafe { (self.close)(self.handle) }
    }
}

pub fn realtek_available(explicit: &str, dir: &str) -> bool {
    !locate("RealtekBTHuawei.dll", explicit, dir).is_empty()
}
pub fn probe(dir: &str, r: &mut Value) {
    let intel = intel().ok();
    r["intel_ioctl_available"] = intel.is_some().into();
    r["intel_ioctl_vendor"] = intel.as_ref().map_or("", |i| i.1).into();
    r["intel_api_ver"] = intel.as_ref().map_or(0, |i| i.2).into();
    r["realtek_ioctl_available"] = Device::file(RTK, false).is_ok().into();
    r["mediatek_ioctl_available"] = Device::file(MTK, false).is_ok().into();
    r["qualcomm_hci_available"] = qualcomm().is_ok().into();
    for (name, lib) in [
        ("realtek_dll", "RealtekBTHuawei.dll"),
        ("intel_pie", "MurocApi.dll"),
    ] {
        let path = locate(lib, "", dir);
        r[format!("{name}_available")] = (!path.is_empty()).into();
        r[format!("{name}_path")] = path.into();
    }
}
pub fn auto(info: &Value) -> &'static str {
    let vendor = info["radio_vendor"].as_str().unwrap_or_default();
    for (field, backend, name) in [
        ("intel_ioctl_available", "intel-ioctl", "Intel"),
        ("realtek_ioctl_available", "realtek-ioctl", "Realtek"),
        ("qualcomm_hci_available", "qualcomm-hci", "Qualcomm"),
        ("mediatek_ioctl_available", "mediatek-ioctl", "MediaTek"),
        ("realtek_dll_available", "realtek-dll", "Realtek"),
    ] {
        if info[field] == true
            && (name == "Intel" || vendor == name || vendor.is_empty() && backend != "realtek-dll")
        {
            return backend;
        }
    }
    "winrt"
}

#[derive(Default)]
struct Slot {
    adv: Vec<u8>,
    scan: Vec<u8>,
    mac: Option<[u8; 6]>,
}
fn section(id: u16, ty: u8, bytes: &[u8], flags: bool) -> Vec<u8> {
    if bytes.is_empty() {
        return vec![];
    }
    let mut v = vec![];
    if flags && bytes.len() + 7 <= 31 {
        v.extend([2, 1, 6]);
    }
    v.extend([(bytes.len() + 3) as u8, ty]);
    v.extend(id.to_le_bytes());
    v.extend(bytes);
    v
}
fn slots(req: &AdvStartReq) -> Vec<Slot> {
    let mut items = vec![];
    let flags = req.include_flags.unwrap_or(true);
    for s in &req.slots {
        let company = if s.mfg_company > 0 {
            s.mfg_company as u16
        } else {
            req.company()
        };
        let svc = if s.svc_uuid > 0 {
            s.svc_uuid as u16
        } else {
            req.service()
        };
        let adv = if s.raw_adv.is_empty() {
            section(company, 0xff, &s.mfg_data, s.include_flags.unwrap_or(flags))
        } else {
            s.raw_adv.clone()
        };
        let scan = if s.raw_scan_rsp.is_empty() {
            section(svc, 0x16, &s.svc_data, false)
        } else {
            s.raw_scan_rsp.clone()
        };
        if !adv.is_empty() {
            items.push(Slot {
                adv,
                scan,
                mac: s.random_mac.as_slice().try_into().ok(),
            })
        }
    }
    if items.is_empty() && !req.mfg_data.is_empty() {
        for (mfg, svc) in [
            (&req.mfg_data, &req.svc_data),
            (&req.sec_mfg_data, &req.sec_svc_data),
        ] {
            if !mfg.is_empty() {
                items.push(Slot {
                    adv: section(req.company(), 0xff, mfg, flags),
                    scan: section(req.service(), 0x16, svc, false),
                    mac: None,
                });
            }
        }
    }
    items
}

fn intel_config(fid: u16, s: &Slot, interval: u16) -> [u8; 0x224] {
    let mut out = [0; 0x224];
    out[..2].copy_from_slice(&fid.to_le_bytes());
    out[2..7].copy_from_slice(&[0xff, 0xff, 1, 0, 0x13]);
    out[8..10].copy_from_slice(&interval.to_le_bytes());
    out[11..13].copy_from_slice(&interval.to_le_bytes());
    out[14] = 7;
    out[15] = s.mac.is_some() as u8;
    out[0x19] = 1;
    out[0x1b] = 1;
    for (offset, data) in [(0x1e, &s.adv), (0x120, &s.scan)] {
        if !data.is_empty() {
            out[offset] = 3;
            out[offset + 2] = data.len() as u8;
            out[offset + 3..offset + 3 + data.len()].copy_from_slice(data);
        }
    }
    out[0x11c] = (!s.scan.is_empty()) as u8;
    if let Some(mac) = s.mac {
        out[0x11c] |= 2;
        out[0x21e..].copy_from_slice(&mac)
    }
    out
}
fn legacy_config(inst: u8, s: &Slot, interval: u16) -> [u8; 23] {
    let mut out = [0; 23];
    out[..2].copy_from_slice(&interval.to_le_bytes());
    out[2..4].copy_from_slice(&interval.to_le_bytes());
    out[19] = 7;
    out[21] = inst;
    if let Some(mac) = s.mac {
        out[5] = 1;
        out[6..12].copy_from_slice(&mac)
    }
    out
}
fn retry_transient<T>(
    attempts: usize,
    delay_ms: u64,
    mut op: impl FnMut() -> Result<T>,
) -> Result<T> {
    for attempt in 0..attempts {
        match op() {
            Ok(v) => return Ok(v),
            Err(e) if attempt + 1 == attempts => return Err(e),
            Err(_) => thread::sleep(Duration::from_millis(delay_ms * (attempt as u64 + 1))),
        }
    }
    unreachable!()
}

fn start_intel(d: &Device, fid: u16, s: &Slot, interval: u16) -> Result<()> {
    let id = fid.to_le_bytes();
    let _ = d.send(0xffdc3a0c, &id);
    let _ = d.send(0xffdc3a14, &id);
    let bytes = intel_config(fid, s, interval);
    for attempt in 0..3 {
        let r = d
            .send(0xffdc3a20, &bytes)
            .and_then(|_| d.send(0xffdc3a08, &u32::from(fid).to_le_bytes()));
        if r.is_ok() {
            return Ok(());
        }
        let _ = d.send(0xffdc3a14, &id);
        if attempt == 2 {
            return r;
        }
        thread::sleep(Duration::from_millis(120));
    }
    unreachable!()
}

fn start_realtek(d: &Device, inst: u8, s: &Slot, interval: u16) -> Result<()> {
    retry_transient(3, 40, || {
        let _ = d.realtek(0x2234b8, &[inst]);
        d.realtek(0x2234ac, &legacy_config(inst, s, interval))?;
        d.realtek(0x2234b0, &[&[inst][..], &s.adv].concat())?;
        if !s.scan.is_empty() {
            d.realtek(0x2234d0, &[&[inst][..], &s.scan].concat())?;
        }
        d.realtek(0x2234b4, &[inst])
    })
}

fn start_qualcomm(d: &Device, mfg: u16, inst: u8, s: &Slot, interval: u16) -> Result<()> {
    retry_transient(3, 40, || {
        let _ = d.qualcomm(mfg, &[5, 0, inst]);
        d.qualcomm(mfg, &[&[1][..], &legacy_config(inst, s, interval)].concat())?;
        for (code, data) in [(2, &s.adv), (3, &s.scan)] {
            if data.is_empty() {
                continue;
            }
            let mut payload = [0; 34];
            payload[0] = code;
            payload[1] = data.len() as u8;
            payload[2..2 + data.len()].copy_from_slice(data);
            payload[33] = inst;
            d.qualcomm(mfg, &payload)?;
        }
        d.qualcomm(mfg, &[5, 1, inst])
    })
}

fn start_mediatek(d: &Device, inst: u8, s: &Slot, interval: u16) -> Result<()> {
    let mut params = [0; 25];
    params[0] = inst;
    params[1] = 0x13;
    params[3..5].copy_from_slice(&interval.to_le_bytes());
    params[6..8].copy_from_slice(&interval.to_le_bytes());
    params[9] = 7;
    params[10] = s.mac.is_some() as u8;
    params[19..24].copy_from_slice(&[0x7f, 1, 0, 1, inst]);
    retry_transient(3, 40, || {
        let _ = d.mediatek(0x2039, &[0, 1, inst, 0, 0, 0]);
        d.mediatek(0x2036, &params)?;
        for (op, data) in [(0x2037, &s.adv), (0x2038, &s.scan)] {
            if !data.is_empty() {
                d.mediatek(op, &[&[inst, 3, 0, data.len() as u8][..], data].concat())?;
            }
        }
        d.mediatek(0x2039, &[1, 1, inst, 0, 0, 0])
    })
}
enum Hardware {
    Intel(Device),
    Realtek(Device),
    Qualcomm(Device, u16),
    MediaTek(Device),
    RealtekDll(RtkDll),
}
pub struct Driver {
    hardware: Hardware,
    slots: Vec<Slot>,
    active: Vec<usize>,
    interval: u16,
}
impl Driver {
    pub fn open(name: &str, req: &AdvStartReq, dir: &str, r: &mut Value) -> Result<Self> {
        let mut slots = slots(req);
        ensure!(!slots.is_empty(), "No advertising slots");
        slots.truncate(if name == "intel-ioctl" { 5 } else { 4 });
        let limit = if matches!(name, "realtek-ioctl" | "qualcomm-hci") {
            31
        } else {
            251
        };
        ensure!(
            slots
                .iter()
                .all(|s| s.adv.len() <= limit && s.scan.len() <= limit),
            "{name} slot exceeds {limit} bytes"
        );
        let interval = if (0x20..=0xffff).contains(&req.interval_units) {
            req.interval_units as u16
        } else {
            0x50
        };
        let hardware = match name {
            "intel-ioctl" => {
                let (d, v, ver) = intel()?;
                r["intel_vendor"] = v.into();
                r["intel_api_ver"] = ver.into();
                Hardware::Intel(d)
            }
            "realtek-ioctl" => {
                r["realtek_ioctl_device"] = RTK.into();
                Hardware::Realtek(Device::file(RTK, false)?)
            }
            "qualcomm-hci" => {
                let (d, id) = qualcomm()?;
                r["qualcomm_mfg"] = format!("0x{id:04X}").into();
                Hardware::Qualcomm(d, id)
            }
            "mediatek-ioctl" => {
                r["mediatek_ioctl_device"] = MTK.into();
                Hardware::MediaTek(Device::file(MTK, false)?)
            }
            "realtek-dll" => {
                let path = locate("RealtekBTHuawei.dll", &req.realtek_dll, dir);
                let dll = RtkDll::open(&path)?;
                r["realtek_dll"] = path.into();
                Hardware::RealtekDll(dll)
            }
            _ => bail!("unknown Bluetooth advertising backend {name}"),
        };
        Ok(Self {
            hardware,
            slots,
            active: vec![],
            interval,
        })
    }
    pub fn is_intel(&self) -> bool {
        matches!(self.hardware, Hardware::Intel(_))
    }
    pub fn start(&mut self, r: &mut Value) -> Result<()> {
        let mut started = vec![];
        for (i, s) in self.slots.iter().enumerate() {
            let inst = (i + 1) as u8;
            let label = match &self.hardware {
                Hardware::Intel(d) => {
                    start_intel(d, FEATURES[i], s, self.interval)?;
                    format!("0x{:04X}", FEATURES[i])
                }
                Hardware::Realtek(d) => {
                    start_realtek(d, inst, s, self.interval)?;
                    format!("inst{inst}")
                }
                Hardware::Qualcomm(d, mfg) => {
                    start_qualcomm(d, *mfg, inst, s, self.interval)?;
                    format!("inst{inst}")
                }
                Hardware::MediaTek(d) => {
                    start_mediatek(d, inst, s, self.interval)?;
                    format!("h{inst}")
                }
                Hardware::RealtekDll(d) => {
                    let rc = unsafe {
                        (d.send)(
                            inst,
                            d.handle,
                            s.adv.as_ptr(),
                            s.adv.len() as i32,
                            s.scan.as_ptr(),
                            s.scan.len() as i32,
                        )
                    };
                    ensure!(rc == 0, "RtkApplSendAdv({inst}) failed: {rc}");
                    format!("inst{inst}")
                }
            };
            self.active.push(i);
            started.push(format!(
                "{label}(adv={}B,sr={}B)",
                s.adv.len(),
                s.scan.len()
            ));
        }
        let field = match self.hardware {
            Hardware::Intel(_) => "intel_slots",
            Hardware::Realtek(_) | Hardware::RealtekDll(_) => "realtek_slots",
            Hardware::Qualcomm(..) => "qualcomm_slots",
            Hardware::MediaTek(_) => "mediatek_slots",
        };
        r[field] = started.into();
        Ok(())
    }
    pub fn rearm(&self) -> Result<()> {
        for &i in &self.active {
            let inst = (i + 1) as u8;
            match &self.hardware {
                Hardware::Intel(d) => {
                    let fid = FEATURES[i];
                    if d.send(0xffdc3a08, &u32::from(fid).to_le_bytes()).is_err() {
                        start_intel(d, fid, &self.slots[i], self.interval)?;
                    }
                }
                Hardware::Realtek(d) => {
                    if d.realtek(0x2234b4, &[inst]).is_err() {
                        start_realtek(d, inst, &self.slots[i], self.interval)?;
                    }
                }
                Hardware::Qualcomm(d, id) => {
                    if d.qualcomm(*id, &[5, 1, inst]).is_err() {
                        start_qualcomm(d, *id, inst, &self.slots[i], self.interval)?;
                    }
                }
                Hardware::MediaTek(d) => {
                    if d.mediatek(0x2039, &[1, 1, inst, 0, 0, 0]).is_err() {
                        start_mediatek(d, inst, &self.slots[i], self.interval)?;
                    }
                }
                Hardware::RealtekDll(_) => {}
            }
        }
        Ok(())
    }
    pub fn stop(&mut self) -> Result<()> {
        // Retain ownership of any slot whose stop could not be confirmed.
        let mut failures = vec![];
        for pos in (0..self.active.len()).rev() {
            let i = self.active[pos];
            let inst = (i + 1) as u8;
            let result = match &self.hardware {
                Hardware::Intel(d) => {
                    let fid = FEATURES[i].to_le_bytes();
                    retry_transient(2, 30, || {
                        // A stopped slot can still own a controller resource.
                        // Mirror the stop + release sequence used before allocation.
                        let _ = d.send(0xffdc3a0c, &fid);
                        d.send(0xffdc3a14, &fid)
                    })
                }
                Hardware::Realtek(d) => retry_transient(2, 30, || d.realtek(0x2234b8, &[inst])),
                Hardware::Qualcomm(d, id) => {
                    retry_transient(2, 30, || d.qualcomm(*id, &[5, 0, inst]))
                }
                Hardware::MediaTek(d) => retry_transient(2, 30, || {
                    d.mediatek(0x2039, &[0, 1, inst, 0, 0, 0])
                        .or_else(|_| d.mediatek(0x203c, &[inst]))
                }),
                Hardware::RealtekDll(d) => {
                    let rc = unsafe { (d.disable)(inst, d.handle) };
                    if rc == 0 {
                        Ok(())
                    } else {
                        Err(anyhow::anyhow!("RtkApplCloseAdv: {rc}"))
                    }
                }
            };
            match result {
                Ok(()) => {
                    self.active.remove(pos);
                }
                Err(e) => failures.push(format!("slot {inst}: {e:#}")),
            }
        }
        ensure!(failures.is_empty(), "{}", failures.join(", "));
        Ok(())
    }
}
impl Drop for Driver {
    fn drop(&mut self) {
        let _ = self.stop();
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn config_layout() {
        let s = Slot {
            adv: vec![2, 1, 6],
            scan: vec![3, 0x16, 0x35, 0xfe],
            mac: Some([6, 5, 4, 3, 2, 1]),
        };
        let raw = intel_config(0xfbe8, &s, 80);
        assert_eq!(
            &raw[0..16],
            &[0xe8, 0xfb, 255, 255, 1, 0, 0x13, 0, 80, 0, 0, 80, 0, 0, 7, 1]
        );
        assert_eq!(&raw[0x1e..0x24], &[3, 0, 3, 2, 1, 6]);
        assert_eq!(raw[0x11c], 3);
        assert_eq!(&raw[0x120..0x127], &[3, 0, 4, 3, 0x16, 0x35, 0xfe]);
        assert_eq!(&raw[0x21e..], &[6, 5, 4, 3, 2, 1]);
        let legacy = legacy_config(3, &s, 80);
        assert_eq!(&legacy[..12], &[80, 0, 80, 0, 0, 1, 6, 5, 4, 3, 2, 1]);
        assert_eq!(&legacy[19..], &[7, 0, 3, 0]);
    }
    #[test]
    fn sections() {
        assert_eq!(
            section(0x27d, 0xff, &[1, 2, 3], true),
            [2, 1, 6, 6, 0xff, 0x7d, 2, 1, 2, 3]
        );
        assert_eq!(section(0xfe35, 0x16, &[4], false), [4, 0x16, 0x35, 0xfe, 4]);
        assert_eq!(section(0x27d, 0xff, &[0; 24], true).len(), 31);
        assert_eq!(section(0x27d, 0xff, &[0; 25], true).len(), 29);
    }
    #[test]
    fn filter_driver() {
        let mut r = serde_json::json!({"realtek_ioctl_available":true,"radio_vendor":"Broadcom"});
        assert_eq!(auto(&r), "winrt");
        r["radio_vendor"] = "Realtek".into();
        assert_eq!(auto(&r), "realtek-ioctl");
    }
}
