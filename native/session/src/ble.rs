// SPDX-License-Identifier: GPL-3.0-only
//! FE35 discovery, scan response and secure correlation advertisements.
use crate::text;
use anyhow::{bail, ensure, Result};
use hshare_lan::identity::key_hash;
use hshare_radio::{AdvSlot, AdvStartReq, BleAdvEvent, Publisher};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{
    collections::HashMap,
    time::{Duration, Instant},
};

const HUAWEI: u16 = 0x027d;
const HONOR: u16 = 0x09c6;
const SERVICE: i32 = 0xfe35;
const PUBLISH: [u8; 6] = [0, 0, 0, 1, 0, 1];
const BOTH: [u8; 6] = [1, 0, 1, 1, 0, 1];

pub fn short_id(summary: &str) -> [u8; 6] {
    if let Ok(bytes) = hex::decode(summary.trim()) {
        if let Some(prefix) = bytes.first_chunk() {
            return *prefix;
        }
    }
    Sha256::digest(summary)[..6].try_into().unwrap()
}

fn name(out: &mut Vec<u8>, ty: u8, value: &str) {
    if !value.is_empty() {
        out.push(ty << 5 | value.len() as u8);
        out.extend(value.as_bytes());
    }
}

fn truncate(s: &str, limit: usize) -> &str {
    &s[..s.floor_char_boundary(limit)]
}

fn manufacturer(
    id: [u8; 6],
    flags: u16,
    business: [u8; 6],
    device: &str,
    budget: usize,
) -> Vec<u8> {
    let mut out = vec![0x0e];
    out.extend(flags.to_be_bytes());
    out.extend(business);
    out.push(6);
    out.extend(id);
    name(&mut out, 3, truncate(device, budget));
    out
}
fn service(device: &str, budget: usize) -> Vec<u8> {
    let mut out = vec![0x0f];
    let display = truncate(device, budget);
    name(
        &mut out,
        3,
        if display.is_empty() {
            truncate("HonShare-PC", budget)
        } else {
            display
        },
    );
    out
}

fn names(nick: &str, device: &str, extended: bool) -> Vec<u8> {
    let (mut owner, mut model) = (nick.trim(), device.trim());
    if model.is_empty() {
        model = owner;
    }
    if model.is_empty() {
        model = "HonShare-PC";
    }
    if owner.eq_ignore_ascii_case(model) {
        owner = "";
    }
    if extended {
        owner = truncate(owner, 24);
        model = truncate(model, 24);
    } else if owner.is_empty() {
        model = truncate(model, 25);
    } else if owner.len() + model.len() > 24 {
        owner = truncate(owner, 12.max(24usize.saturating_sub(model.len())));
        model = truncate(model, 24 - owner.len());
    }
    let mut out = vec![0x0f];
    if !owner.eq_ignore_ascii_case(model) {
        name(&mut out, 2, owner);
    }
    name(&mut out, 3, model);
    out
}

fn slot(mfg_data: Vec<u8>, svc_data: Vec<u8>) -> AdvSlot {
    AdvSlot {
        mfg_company: HUAWEI.into(),
        mfg_data,
        svc_uuid: if svc_data.is_empty() { 0 } else { SERVICE },
        svc_data,
        ..Default::default()
    }
}
fn publisher(group: &str, extended: bool, mfg: &[u8], svc: &[u8]) -> Publisher {
    Publisher {
        group: group.into(),
        extended,
        manufacturer: mfg.to_vec(),
        service: svc.to_vec(),
    }
}

pub fn advertisement(
    config: &Value,
    id: [u8; 6],
    public: &[u8],
    extended: bool,
    backend: &str,
    mode: &str,
    stack: &str,
) -> Result<AdvStartReq> {
    ensure!(
        matches!(
            backend,
            "winrt"
                | "intel-ioctl"
                | "realtek-ioctl"
                | "qualcomm-hci"
                | "mediatek-ioctl"
                | "realtek-dll"
                | "auto-oem"
        ),
        "unknown ble backend {backend}"
    );
    ensure!(
        matches!(stack, "dual" | "honor" | "huawei"),
        "unknown protocol stack {stack}"
    );
    let nick = text(config, "nickname");
    let device = text(config, "device");
    let (flags, business) = match (mode, stack) {
        ("huawei", _) => (0x5289, PUBLISH),
        (_, "honor") => (0x5389, BOTH),
        _ => (0x53f8, BOTH),
    };
    let packet = |budget| manufacturer(id, flags, business, device, budget);
    let main = packet(0);
    let svc = if stack == "honor" {
        service(device, 22)
    } else {
        names(nick, device, false)
    };
    let digest = key_hash(public);
    let hash = [&[0x1e, 0xf4], &digest[..20]].concat();
    let corr = [&[0x1f, 0xf4], &digest[..20]].concat();
    let secure = [&[0x2f, 3, 0, 3][..], &id, &[0, 0, 0x1f]].concat();
    let mut slots = vec![if stack == "honor" {
        slot(manufacturer(id, 0x5389, BOTH, "", 0), svc.clone())
    } else {
        slot(main.clone(), svc.clone())
    }];
    if stack == "huawei" {
        slots.push(slot(hash.clone(), vec![]));
    }
    slots.push(slot(corr.clone(), secure.clone()));
    if stack == "dual" {
        slots.push(slot(hash.clone(), vec![]));
    }

    let mut req = AdvStartReq {
        backend: backend.into(),
        realtek_dll: text(config, "realtek_dll").into(),
        drivers_dir: text(config, "drivers_dir").into(),
        interval_units: 0x50,
        mfg_company: HUAWEI.into(),
        mfg_data: main.clone(),
        svc_uuid: SERVICE,
        svc_data: svc,
        gatt_server: true,
        gatt_service_data: service(device, 16),
        mfg_legacy: Some(false),
        svc_legacy: Some(false),
        slots,
        ..Default::default()
    };
    match mode {
        "compat" | "compact" => {
            ensure!(backend == "winrt", "{mode} requires winrt");
            req.single_legacy = true;
            req.mfg_data = packet(7);
            req.svc_data.clear();
            if mode == "compact" {
                req.gatt_service_data = service(device, 7);
            } else {
                // Keep the stable summary on the connectable GATT packet
                // even if Windows uses a private address for each publisher.
                req.gatt_service_data = main.clone();
                let p = &mut req.compatibility;
                if extended {
                    p.push(publisher(
                        "identity",
                        true,
                        &main,
                        &names(nick, device, true),
                    ));
                }
                p.push(publisher("identity", false, &[], &service(device, 16)));
                if extended {
                    p.push(publisher("correlation", true, &corr, &secure));
                }
                p.push(publisher("correlation", false, &corr, &[]));
                p.push(publisher("legacyHash", false, &hash, &[]));
                p.push(publisher("summary", false, &[], &secure));
            }
        }
        "single-legacy" | "sec" | "huawei" | "all" => {
            req.single_legacy = true;
            req.single_svc_data = service("PC", 2);
            if mode != "single-legacy" {
                req.sec_mfg_data = corr;
                req.sec_svc_data = secure;
            }
            if mode == "huawei" || mode == "all" {
                req.use_extended = extended;
                req.ext_mfg_data = packet(22);
            }
            if mode == "all" {
                req.gatt_service_data = packet(1);
            }
        }
        "single-0e-name" | "gatt-svc" => {
            req.mfg_legacy = Some(true);
            if mode == "single-0e-name" {
                req.mfg_data = packet(7);
            }
        }
        "gatt-0e" | "gatt-0e-dual" | "gatt-0e-pure" => {
            req.gatt_service_data = if mode == "gatt-0e-pure" {
                main
            } else {
                packet(1)
            };
            req.mfg_legacy = Some(mode == "gatt-0e-dual");
            req.svc_legacy = req.mfg_legacy;
        }
        "ext" | "ext-inline" => {
            req.use_extended = extended;
            if mode == "ext-inline" {
                req.ext_mfg_data = packet(22);
            }
        }
        _ => bail!("unknown ble adv mode {mode}"),
    }
    Ok(req)
}

#[derive(Default)]
struct Record {
    flags: u16,
    share: bool,
    publish: bool,
    summary: String,
    name: String,
    hash: String,
    device_type: u8,
    version: u8,
    huawei: bool,
}
impl Record {
    fn decode(&mut self, company: u16, bytes: &[u8]) -> bool {
        let Some((&ty, mut buf)) = bytes.split_first() else {
            return false;
        };
        match ty {
            0x0e if buf.len() >= 8 => {
                self.flags = u16::from_be_bytes([buf[0], buf[1]]);
                self.version = buf[1] & 0x0f;
                self.publish = buf[5] == 1 && buf[7] & 1 != 0;
                self.share = self.publish || (buf[2] == 1 && buf[4] & 1 != 0);
                self.device_type = match buf[0] >> 4 {
                    5 => 3,
                    10 | 11 => 5,
                    _ => 0,
                };
                self.huawei = (company == 0 || company == HUAWEI)
                    && (buf[0] & 1 == 0 || (buf[0] == 0x53 && buf[1] & 0xf8 == 0xf8));
                buf = &buf[8..];
            }
            0x0f => self.share = true,
            0x1e | 0x1f => (),
            0x2f if buf.len() >= 11 => return true,
            0x01 if !buf.is_empty() && buf[0] > 0 && buf.len() > buf[0] as usize => {
                let Ok(name) = std::str::from_utf8(&buf[1..=buf[0] as usize]) else {
                    return false;
                };
                self.name = name.into();
                return true;
            }
            _ => return false,
        }
        while let Some((&header, rest)) = buf.split_first() {
            let Some((v, b)) = rest.split_at_checked((header & 31) as usize) else {
                break;
            };
            buf = b;
            let tag = header >> 5;
            if ty == 0x1e || ty == 0x1f {
                if tag == 7 && v.len() == 20 {
                    self.hash = hex::encode_upper(v);
                }
            } else if tag == 0 && v.len() == 6 && (ty == 0x0e || self.summary.is_empty()) {
                self.summary = hex::encode_upper(v);
            } else if !v.is_empty() && (tag == 3 || (tag == 2 && self.name.is_empty())) {
                if let Ok(name) = std::str::from_utf8(v) {
                    self.name = name.into();
                }
            }
        }
        true
    }

    fn parse(ev: &BleAdvEvent) -> Option<Self> {
        let mut record = Self::default();
        let mut matched = false;
        let mut company = 0;
        for mfg in &ev.mfg {
            if matches!(mfg.company, HUAWEI | HONOR) && mfg.data.len() >= 2 {
                company = mfg.company;
                matched |= record.decode(company, &mfg.data);
            }
        }
        for section in &ev.sections {
            if section.ty == 0x16 && section.data.starts_with(&[0x35, 0xfe]) {
                matched |= record.decode(company, &section.data[2..]);
            }
        }
        if !matched && ev.local_name.is_empty() {
            return None;
        }
        if !matched {
            record.name.clone_from(&ev.local_name);
        }
        Some(record)
    }
}

struct Cached {
    seen: Instant,
    share: Option<Instant>,
    record: Record,
}

#[derive(Default)]
pub struct Cache {
    addresses: HashMap<String, Cached>,
    logged: HashMap<String, Instant>,
}
impl Cache {
    pub fn debug(&mut self, ev: &BleAdvEvent) -> Option<String> {
        use std::fmt::Write;
        let now = Instant::now();
        self.logged
            .retain(|_, last| now.duration_since(*last) < Duration::from_secs(10));
        let mut raw = String::new();
        for m in &ev.mfg {
            let _ = write!(raw, " mfg:{:04X}={}", m.company, hex::encode(&m.data));
        }
        for section in &ev.sections {
            let _ = write!(
                raw,
                " sec:{:02X}={}",
                section.ty,
                hex::encode(&section.data)
            );
        }
        let key = format!("{}|{}|{}|{raw}", ev.addr, ev.adv_type, ev.local_name);
        if self.logged.contains_key(&key) {
            return None;
        }
        self.logged.insert(key, now);
        Some(format!(
            "BLE RX: addr={}({}) type={} rssi={} name={:?}{raw}",
            ev.addr, ev.addr_type, ev.adv_type, ev.rssi, ev.local_name
        ))
    }
    pub fn is_huawei(&self, summary: &str, hash: &str) -> bool {
        self.addresses.values().any(|c| {
            c.seen.elapsed() < Duration::from_secs(25)
                && c.record.huawei
                && ((!summary.is_empty() && summary.eq_ignore_ascii_case(&c.record.summary))
                    || (!hash.is_empty() && hash.eq_ignore_ascii_case(&c.record.hash)))
        })
    }

    pub fn ingest(&mut self, ev: BleAdvEvent, local: &str, mac: &str) -> Option<Value> {
        if ev.addr.is_empty() || ev.addr.eq_ignore_ascii_case(mac) || ev.rssi <= -127 {
            return None;
        }
        let incoming = Record::parse(&ev)?;
        if !incoming.summary.is_empty() && incoming.summary.eq_ignore_ascii_case(local) {
            return None;
        }
        let now = Instant::now();
        let addr = ev.addr.to_ascii_uppercase();
        self.addresses
            .retain(|_, c| now.duration_since(c.seen) < Duration::from_secs(25));
        let fresh = || Cached {
            seen: now,
            share: None,
            record: Record::default(),
        };
        let entry = self.addresses.entry(addr.clone()).or_insert_with(fresh);
        if !incoming.summary.is_empty()
            && !entry.record.summary.is_empty()
            && incoming.summary != entry.record.summary
        {
            *entry = fresh();
        }
        entry.seen = now;
        let r = &mut entry.record;
        if !incoming.summary.is_empty() {
            r.summary = incoming.summary;
        }
        if !incoming.hash.is_empty() {
            r.hash = incoming.hash;
        }
        if incoming.share {
            entry.share = Some(now);
            if incoming.flags != 0 {
                r.publish = incoming.publish;
                r.huawei = incoming.huawei;
                r.device_type = incoming.device_type;
            }
            if incoming.version > 0 {
                r.version = incoming.version;
            }
        }
        if !incoming.name.is_empty()
            && (!r
                .name
                .starts_with(incoming.name.strip_suffix("...").unwrap_or(&incoming.name))
                || incoming.name.len() > r.name.len())
        {
            r.name = incoming.name;
        } else if r.name.is_empty() && entry.share.is_some() {
            r.name = ev.local_name;
        }
        if now.duration_since(entry.share?) > Duration::from_secs(5)
            || (r.summary.is_empty() && r.name.is_empty())
        {
            return None;
        }
        let summary = if r.summary.is_empty() {
            addr.replace(':', "")
        } else {
            r.summary.clone()
        };
        let nick = if r.name.is_empty() { &summary } else { &r.name };
        Some(json!({
            "magic":"HONORSHARE/1","summary":summary,"nickname":nick,"btname":nick,
            "deviceType":r.device_type,"shareProto":"honorshare","protoVersion":2,
            "bleAddr":addr,"bleAddrType":ev.addr_type,"bleSummary":r.summary,
            "blePublish":r.publish,"deviceHash":r.hash,"isHuawei":r.huawei,
            "nearbyVer":r.version,"rssi":ev.rssi,"transport":"ble",
        }))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use hshare_radio::{BleAdvMfg, BleAdvSection};

    #[test]
    fn legacy_limits_and_utf8() {
        let id = short_id("7E91A9A914DD");
        assert_eq!(
            hex::encode(manufacturer(id, 0x5389, BOTH, "", 0)),
            "0e5389010001010001067e91a9a914dd"
        );
        assert_eq!(
            hex::encode(manufacturer(short_id("657C82DF9AAF"), 0x53f8, BOTH, "", 0)),
            "0e53f801000101000106657c82df9aaf"
        );
        let label = "这是一个非常长的中文设备名称HonShare-PC";
        let s = service(label, 16);
        assert!(s.len() <= 18 && std::str::from_utf8(&s[2..]).is_ok());
        let a = names(label, "abcdefgABCDEFGEFGHIJKLMN", false);
        assert!(a.len() <= 27);
        assert_eq!(names("同名", "同名", false), service("同名", 22));
        let with_name = manufacturer(id, 0x5389, BOTH, "HonShare-PC", 7);
        assert_eq!(with_name.len(), 24);
        assert_eq!(&with_name[17..], b"HonShar");
    }

    #[test]
    fn correlation_and_slots() {
        let cfg = json!({"nickname":"Owner","device":"Desktop"});
        for (stack, want) in [
            ("huawei", vec![0xe, 0x1e, 0x1f]),
            ("honor", vec![0xe, 0x1f]),
            ("dual", vec![0xe, 0x1f, 0x1e]),
        ] {
            let req =
                advertisement(&cfg, [1; 6], &[7; 294], true, "winrt", "compat", stack).unwrap();
            assert_eq!(
                req.slots.iter().map(|s| s.mfg_data[0]).collect::<Vec<_>>(),
                want
            );
            assert_eq!(req.compatibility.len(), 6);
            assert_eq!(req.gatt_service_data.len(), 16);
            assert_eq!(req.mfg_data.len(), 24);
            assert!(req.svc_data.is_empty());
        }
    }

    #[test]
    fn fragmented_phone_identity() {
        let mut cache = Cache::default();
        let mut ev = BleAdvEvent {
            addr: "AA:BB:CC:DD:EE:FF".into(),
            rssi: -34,
            mfg: vec![BleAdvMfg {
                company: HUAWEI,
                data: hex::decode("0e9089000000010001061122334455aa").unwrap(),
            }],
            ..Default::default()
        };
        let first = cache.ingest(ev.clone(), "", "").unwrap();
        assert_eq!(first["bleSummary"], "1122334455AA");
        assert_eq!(first["blePublish"], true);
        assert_eq!(first["isHuawei"], true);
        assert_eq!(first["nearbyVer"], 9);
        ev.mfg.clear();
        ev.sections.push(BleAdvSection {
            ty: 0x16,
            data: [vec![0x35, 0xfe], service("Mate 60 Pro", 22)].concat(),
        });
        assert_eq!(
            cache.ingest(ev.clone(), "", "").unwrap()["nickname"],
            "Mate 60 Pro"
        );
        ev.sections.clear();
        ev.local_name = "Mate...".into();
        assert_eq!(
            cache.ingest(ev.clone(), "", "").unwrap()["nickname"],
            "Mate 60 Pro"
        );
        ev.rssi = -127;
        assert!(cache.ingest(ev, "", "").is_none());
    }
}
