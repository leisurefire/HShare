//! HONOR device_discover and share_discover, plus the companion LAN beacon.
use crate::{port, s, Core};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use socket2::{Domain, Socket, Type};
use std::{
    io,
    net::{Ipv4Addr, TcpListener, UdpSocket},
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
    thread,
    time::Duration,
};

pub fn summary(seed: &str) -> String {
    hex::encode(&Sha256::digest(format!("honshare-summary:{seed}"))[..16])
}
pub fn udid(summary: &str) -> String {
    hex::encode_upper(Sha256::digest(format!("honshare-udid:{summary}")))
}
fn hash(seed: &str) -> String {
    hex::encode_upper(&Sha256::digest(seed)[..8])
}
fn fnv(s: &str) -> u32 {
    s.bytes()
        .fold(2166136261, |h, b| (h ^ b as u32).wrapping_mul(16777619))
}
fn token(summary: &str) -> String {
    let bytes = hex::decode(summary).unwrap_or_default();
    hex::encode_upper(bytes.get(..6).unwrap_or(&Sha256::digest(summary)[..6]))
}

fn coap(path: &str, id: u16, method: u8, body: &[u8]) -> Vec<u8> {
    let mut v = vec![0x50, method];
    v.extend(id.to_be_bytes());
    if path.len() >= 13 {
        v.extend([0xbd, (path.len() - 13) as u8])
    } else {
        v.push(0xb0 | path.len() as u8)
    }
    v.extend(path.as_bytes());
    v.push(255);
    v.extend(body);
    v
}
fn payload<'a>(packet: &'a [u8], path: &str) -> Option<&'a [u8]> {
    if packet.len() < 5 || packet[0] >> 6 != 1 || packet[0] & 15 > 8 {
        return None;
    }
    let mut i = 4 + (packet[0] & 15) as usize;
    let mut key = 0usize;
    let mut matched = false;
    while i < packet.len() {
        let opt = packet[i];
        i += 1;
        if opt == 255 {
            return matched.then_some(&packet[i..]);
        }
        let mut read = |n: u8| -> Option<usize> {
            Some(match n {
                13 => {
                    i += 1;
                    13 + *packet.get(i - 1)? as usize
                }
                14 => {
                    i += 2;
                    269 + u16::from_be_bytes(packet.get(i - 2..i)?.try_into().ok()?) as usize
                }
                15 => return None,
                n => n as usize,
            })
        };
        key += read(opt >> 4)?;
        let len = read(opt & 15)?;
        if key == 11 && packet.get(i..i + len)?.ends_with(path.as_bytes()) {
            matched = true
        }
        i += len;
    }
    None
}
// HONOR NearbyEx 5.5 AssembleCoapAndOtherPCBLEAdv. The size following
// 0x7f counts bytes from the flags through the last TLV, excluding the name.
// Keep the tested driver profile intact. On third-party PCs without a driver,
// derive the six-byte token from HShare's own ID, never the machine serial.
fn third_share(c: &Value) -> Option<String> {
    let vendor = s(c, "manufacturer").trim();
    let id = s(c, "udid");
    if vendor.is_empty() || vendor.eq_ignore_ascii_case("HONOR") || id.is_empty() {
        return None;
    }
    if vendor.chars().any(char::is_control) {
        return None;
    }
    let vendor = &vendor[..vendor.floor_char_boundary(32)];
    let name = s(c, "nickname");
    let nonce = c["share_nonce"].as_u64()? as u16;
    let mut bytes = vec![0x7f, 0, 0x56, 0];
    bytes.extend(nonce.to_be_bytes());
    let band = match c["wifi_freq"].as_u64() {
        Some(5000..=5999) => 0,
        _ => 1,
    };
    bytes.extend([0x70, 1, 1, 0x71, 1, band, 0x72, vendor.len() as u8]);
    bytes.extend(vendor.as_bytes());
    bytes.extend([0x73, 6]);
    bytes.extend(&Sha256::digest(id)[26..]);
    bytes[1] = (bytes.len() - 2) as u8;
    bytes.extend(&name.as_bytes()[..name.floor_char_boundary(20)]);
    Some(hex::encode_upper(bytes))
}

fn share_fields(raw: &[u8]) -> Option<(&[u8], &str)> {
    if !(6..=192).contains(&raw.len())
        || raw[0] != 0x7f
        || !matches!(raw[2], 0x52 | 0x53 | 0x55..=0x57)
    {
        return None;
    }
    let (header, name) = raw.split_at_checked(2 + raw[1] as usize)?;
    let mut fields = header.get(6..)?;
    let mut identity = None;
    while !fields.is_empty() {
        let (&[tag, len], rest) = fields.split_first_chunk::<2>()?;
        let (data, rest) = rest.split_at_checked(len.into())?;
        match tag {
            0x70 | 0x71 if data.len() != 1 => return None,
            0x72 if data.is_empty() || data.len() > 32 => return None,
            0x73 if data.len() == 6 && identity.is_none() => identity = Some(data),
            0x73 => return None,
            0x70..=0x7f => (),
            _ => return None,
        }
        fields = rest;
    }
    let name = std::str::from_utf8(name).ok()?.trim_end_matches('\0');
    if name.is_empty() || name.chars().any(char::is_control) {
        return None;
    }
    Some((identity?, name))
}

const PREFIX: &str = "7F19530059617001007101007205484F4E4F527306";
fn frames(c: &Value, ip: Ipv4Addr, mid: u16) -> [Vec<u8>; 3] {
    let id = s(c, "udid");
    let name = s(c, "nickname");
    let active = c["active"] == true;
    let score = if active { 100 } else { 14 };
    let h = hash(id);
    let iph = &hash(&ip.to_string())[..8];
    let rand = fnv(s(c, "summary")) % 60000;
    let p = port(c, "tcp");
    let service=format!("gId:52,nId:{h},nType:0C,cScore:0,nScore:{score},EID:0,ENID:,ENSC:0,ENTY:,unLock:true,account:BFDE17,coapType:1,port:{p},ipHash:{iph},appActive:{active},sleepModeInterval:0,isCloudConn:true,coapRandom:{rand},");
    let did = format!("{{\n\"UDID\": \"{id}\"\n}}");
    let mut full = json!({"capabilityBitmap":[50331712],"coapUri":format!("coap://{ip}/device_discover"),"deviceHash":h,"deviceId":did,"devicename":name,"hicomversion":"2.1.0.0","mode":1,"serviceData":service});
    if s(c, "device_hash").len() == 40 {
        full["extendServiceData"] = json!(format!(
            "summary:{},nbVer:9,OH:1,abl:31",
            s(c, "device_hash")
        ))
    }
    full["type"] = json!(12);
    full["wlanIp"] = json!(ip);
    let mut bytes = serde_json::to_vec(&full).unwrap();
    bytes.push(0);
    let compact=format!("{{\n\"capabilityBitmap\": [\n0\n],\n\"deviceHash\": \"\",\n\"deviceId\": {},\n\"devicename\": {},\n\"hicomversion\": \"2.1.0.0\",\n\"mode\": 1,\n\"serviceData\": \"port:{p},castPlus:cust\",\n\"type\": 12,\n\"wlanIp\": \"{ip}\"\n}}",json!(did),json!(name));
    let share = third_share(c).unwrap_or_else(|| {
        format!(
            "{PREFIX}{}{}",
            token(s(c, "summary")),
            hex::encode_upper(name)
        )
    });
    [
        coap("device_discover", mid, 2, &bytes),
        coap(
            &format!("coap://{ip}/device_discover"),
            mid.wrapping_add(1),
            2,
            compact.as_bytes(),
        ),
        coap("share_discover", mid.wrapping_add(2), 1, share.as_bytes()),
    ]
}
fn field<'a>(data: &'a str, k: &str) -> &'a str {
    data.split(',')
        .filter_map(|p| p.split_once(':').or_else(|| p.split_once('=')))
        .find(|(name, _)| name.trim() == k)
        .map(|(_, v)| v.trim())
        .unwrap_or("")
}
fn parse(packet: &[u8], kind: u16, ip: &str) -> Option<Value> {
    if kind == 5700 {
        let data = payload(packet, "share_discover")?;
        let raw = hex::decode(data).unwrap_or_else(|_| data.to_vec());
        let (token, label) = share_fields(&raw)?;
        let (name, hints) = label
            .split_once(":dtcp=")
            .map(|(n, _)| (n, &label[n.len() + 1..]))
            .unwrap_or((label, ""));
        return Some(
            json!({"ip":ip,"nickname":name,"btname":name,"deviceType":3,"summary":format!("share:{}",hex::encode_upper(token)),"port":0,"shareDiscovery":true,"dtcpPort":field(hints,"dtcp").parse::<u16>().unwrap_or(0),"dfilePort":field(hints,"dfile").parse::<u16>().unwrap_or(0)}),
        );
    }
    if kind != 5684 {
        let mut d: Value = serde_json::from_slice(packet).ok()?;
        if d["magic"] != "HONORSHARE/1"
            || d["protoVersion"] != 2
            || d["shareProto"] != "honorshare"
            || port(&d, "port") == 0
        {
            return None;
        }
        // A network announcement must never inject a Bluetooth address.
        let mut clean = json!({"ip":ip});
        for k in [
            "summary",
            "nickname",
            "btname",
            "deviceType",
            "port",
            "udpPort",
            "udid",
            "dtcpPort",
            "dfilePort",
            "bleSummary",
            "deviceHash",
            "shareProto",
            "magic",
            "protoVersion",
        ] {
            if !d[k].is_null() {
                clean[k] = d[k].take()
            }
        }
        return Some(clean);
    }
    let raw = payload(packet, "device_discover")?;
    let data: Value =
        serde_json::from_str(std::str::from_utf8(raw).ok()?.trim_matches('\0')).ok()?;
    // The older JSON decoder accepted case variations from vendor builds.
    let get = |k: &str| {
        data.as_object()?
            .iter()
            .find(|(name, _)| name.eq_ignore_ascii_case(k))
            .map(|(_, v)| v)
    };
    let string = |k: &str| get(k).and_then(Value::as_str).unwrap_or_default().trim();
    let id = string("deviceId");
    let obj = serde_json::from_str::<Value>(id).unwrap_or_default();
    let uid = obj
        .as_object()
        .and_then(|o| o.iter().find(|(k, _)| k.eq_ignore_ascii_case("UDID")))
        .and_then(|(_, v)| v.as_str())
        .unwrap_or(id)
        .trim_matches(['"', '{', '}', ' ', '\r', '\n', '\t']);
    let mut summary = string("deviceHash").to_owned();
    if summary.is_empty() {
        summary = hash(uid)
    }
    let service = string("serviceData");
    let identity = field(string("extendServiceData"), "summary");
    let valid = identity.len() == 40
        && identity.bytes().all(|b| b.is_ascii_hexdigit())
        && identity.bytes().any(|b| b != b'0');
    let name = string("devicename");
    let kind = match get("type").and_then(Value::as_u64) {
        Some(14) => 0,
        Some(17) => 5,
        _ => 3,
    };
    Some(json!({
        "ip":ip,"port":field(service,"port").parse::<u16>().ok().filter(|v|*v>0).unwrap_or(16778),
        "udid":uid,"summary":summary,"nickname":name,"btname":name,"deviceType":kind,
        "dtcpPort":field(service,"dtcp").parse::<u16>().unwrap_or(0),
        "dfilePort":field(service,"dfile").parse::<u16>().unwrap_or(0),
        "deviceHash":if valid { identity.to_ascii_uppercase() } else { String::new() }
    }))
}
pub fn info(c: &Value) -> Value {
    json!({"magic":"HONORSHARE/1","protoVersion":2,"shareProto":"honorshare","summary":c["summary"],"btname":c["device"],"nickname":c["nickname"],"udid":c["udid"],"bleSummary":token(s(c,"summary")),"deviceType":c["type"],"port":c["tcp"],"udpPort":c["udp"],"dtcpPort":c["dtcp"],"dfilePort":c["dfile"]})
}
fn udp(port: u16) -> io::Result<UdpSocket> {
    let sock = Socket::new(Domain::IPV4, Type::DGRAM, None)?;
    sock.set_reuse_address(true)?;
    sock.set_broadcast(true)?;
    sock.bind(&std::net::SocketAddr::from(([0, 0, 0, 0], port)).into())?;
    sock.set_read_timeout(Some(Duration::from_millis(300)))?;
    Ok(sock.into())
}
pub struct Discovery {
    coap: Option<Box<Discovery>>,
    stop: Arc<AtomicBool>,
    workers: Vec<thread::JoinHandle<()>>,
}
impl Drop for Discovery {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        for worker in self.workers.drain(..) {
            let _ = worker.join();
        }
    }
}
impl Discovery {
    fn listeners(core: &Arc<Core>, inputs: Vec<(UdpSocket, u16)>) -> Self {
        let stop = Arc::new(AtomicBool::new(false));
        let mut workers = Vec::new();
        for (listener, kind) in inputs {
            let stop = stop.clone();
            let core = core.clone();
            workers.push(thread::spawn(move || {
                let mut bytes = [0; 8192];
                while !stop.load(Ordering::Acquire) {
                    let Ok((len, src)) = listener.recv_from(&mut bytes) else {
                        continue;
                    };
                    let ip = src.ip().to_string();
                    let Some(d) = parse(&bytes[..len], kind, &ip) else {
                        continue;
                    };
                    let cfg = core.config();
                    if s(&d, "nickname").is_empty()
                        || d["summary"] == cfg["summary"]
                        || d["udid"] == cfg["udid"]
                        || (d["nickname"] == cfg["nickname"]
                            && (kind == 5700
                                || hshare_common::networks().iter().any(|a| a["Address"] == ip)))
                    {
                        continue;
                    }
                    core.event("peer", d)
                }
            }));
        }

        Self {
            stop,
            workers,
            coap: None,
        }
    }
    // Hand UDP 5684 to Same WLAN without closing existing PC connections.
    pub fn pause_coap(&mut self, core: &Core) {
        core.set("coap_active", json!(false));
        self.coap.take();
    }
    pub fn resume_coap(&mut self, core: &Arc<Core>) {
        if self.coap.is_none() && core.config()["coap"] == true {
            match (udp(5684), udp(5700)) {
                (Ok(device), Ok(share)) => {
                    self.coap = Some(Box::new(Self::listeners(
                        core,
                        vec![(device, 5684), (share, 5700)],
                    )));
                    core.set("coap_active", json!(true));
                }
                (Err(e), _) | (_, Err(e)) => core.event("error", json!(format!("CoAP: {e}"))),
            }
        }
    }
    pub fn start(core: &Arc<Core>) -> io::Result<Self> {
        let config = core.config();
        let tcp = TcpListener::bind((Ipv4Addr::UNSPECIFIED, port(&config, "tcp")))?;
        tcp.set_nonblocking(true)?;
        let beacon = udp(port(&config, "udp"))?;
        {
            let mut data = core.data.lock().unwrap();
            data.cfg["tcp"] = json!(tcp.local_addr()?.port());
            data.cfg["udp"] = json!(beacon.local_addr()?.port());
        }
        let mut pc = Self::listeners(core, vec![(beacon.try_clone()?, 0)]);
        pc.resume_coap(core);
        let stop = pc.stop.clone();
        let workers = &mut pc.workers;
        let host = core.host();
        let state = core.clone();
        let halt = stop.clone();
        workers.push(thread::spawn(move || {
            let mut mid = 0u16;
            let mut tick = 0;
            while !halt.load(Ordering::Acquire) {
                while let Ok((cmd, _)) = tcp.accept() {
                    if halt.load(Ordering::Acquire) {
                        return;
                    }
                    let host = host.clone();
                    thread::spawn(move || {
                        if let Err(e) = hshare_transfer::receive_legacy(cmd, &host) {
                            (host.event)("transfer_error", json!(e))
                        }
                    });
                }
                if tick % 10 == 0 || tick % 15 == 0 || state.rescan.swap(false, Ordering::AcqRel) {
                    let mut c = state.config();
                    let now = tick % 10 != 0 && tick % 15 != 0;
                    if !c["hidden"].as_bool().unwrap_or(true) {
                        if tick % 15 == 0 || now {
                            let data = info(&c).to_string();
                            let _ = beacon
                                .send_to(data.as_bytes(), (Ipv4Addr::BROADCAST, port(&c, "udp")));
                        }
                        if c["coap_active"] == true && (tick % 10 == 0 || now) {
                            let radio = state.radio_info();
                            c["device_hash"] = radio["device_hash"].clone();
                            if radio["advertising_ready"] != false {
                                c["manufacturer"] = Value::Null;
                            }
                            c["wifi_freq"] = radio["wifi_freq"].clone();
                            for net in hshare_common::networks() {
                                let Ok(ip) = s(&net, "Address").parse::<Ipv4Addr>() else {
                                    continue;
                                };
                                let broadcast = Ipv4Addr::from(
                                    u32::from(ip) | (u32::MAX >> port(&net, "Prefix")),
                                );
                                if let Ok(sock) = UdpSocket::bind((ip, 0)) {
                                    let _ = sock.set_broadcast(true);
                                    for (data, p) in
                                        frames(&c, ip, mid).iter().zip([5684, 5684, 5700])
                                    {
                                        for dst in [broadcast, Ipv4Addr::BROADCAST] {
                                            let _ = sock.send_to(data, (dst, p));
                                        }
                                    }
                                }
                                mid = mid.wrapping_add(3)
                            }
                        }
                    }
                    if state.data.lock().unwrap().peers.expire() {
                        state.mark()
                    }
                }
                thread::sleep(Duration::from_millis(100));
                tick = (tick + 1) % 30;
            }
        }));
        Ok(pc)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    fn phone(identity: &str, kind: u8) -> Value {
        // v0.1.15 internal/proto/coapdisco_test.go uses this non-unique
        // top-level deviceHash on a regular phone discovery packet.
        let body = json!({"type":kind,"deviceId":"{\"udid\":\"AABBCC112233\"}",
            "deviceName":"Example 的 Mate 60 P...", "deviceHash":"123456789012345678",
            "serviceData":"port:45761,", "capabilityBitmap":[192],"bType":0,
            "extendServiceData":format!("nbVer:9,summary:{identity},abl:31")});
        parse(
            &coap("device_discover", 1, 2, body.to_string().as_bytes()),
            5684,
            "192.0.2.1",
        )
        .unwrap()
    }
    #[test]
    fn background_phone_is_not_a_second_desktop_destination() {
        let c = Core::new(json!({"require_session":true}));
        c.event(
            "peer",
            json!({"nickname":"1122334455AA","bleSummary":"1122334455AA",
            "summary":"1122334455AA","bleAddr":"01","deviceType":0}),
        );
        for ty in [14, 17] {
            c.event("peer", phone("", ty));
            assert_eq!(c.peers().len(), 2);
            assert_eq!(c.desktop_status()["Peers"].as_array().unwrap().len(), 1);
            assert_eq!(c.desktop_status()["Peers"][0]["Key"], "ble:1122334455AA");
            assert!(c.send("udid:AABBCC112233", &[], Some("test")).is_err());
        }
        let mut ready = phone("", 14);
        ready["dtcpPort"] = json!(5000);
        ready["dfilePort"] = json!(5001);
        c.event("peer", ready);
        assert_eq!(c.desktop_status()["Peers"].as_array().unwrap().len(), 2);
    }

    #[test]
    fn matching_identity_enriches_ble_in_either_order() {
        let hash = "a1".repeat(20);
        let ble = json!({"nickname":"1122334455AA","bleSummary":"1122334455AA","deviceHash":hash,
            "summary":"1122334455AA","bleAddr":"01","deviceType":0});
        for frames in [
            [phone(&hash, 14), ble.clone()],
            [ble.clone(), phone(&hash, 14)],
        ] {
            let c = Core::new(json!({}));
            for d in frames {
                c.event("peer", d);
            }
            let p = c.desktop_status()["Peers"].clone();
            assert_eq!(p.as_array().unwrap().len(), 1);
            assert_eq!(p[0]["nickname"], "Example 的 Mate 60 P...");
            assert_eq!(p[0]["Key"], "udid:AABBCC112233");
            assert_eq!(p[0]["bleAddr"], "01");
        }
    }
    #[test]
    fn third_party_share_uses_variable_length_fields_and_a_stable_identity() {
        let c = json!({"manufacturer":"Example PC","nickname":"这是一台长名字的电脑","share_nonce":0x1234,"udid":"test","wifi_freq":5180});
        let raw = hex::decode(third_share(&c).unwrap()).unwrap();
        assert_eq!(
            &raw[..14],
            &[0x7f, 30, 0x56, 0, 0x12, 0x34, 0x70, 1, 1, 0x71, 1, 0, 0x72, 10]
        );
        let (id, name) = share_fields(&raw).unwrap();
        assert_eq!(id, &Sha256::digest(b"test")[26..]);
        assert_eq!(name, "这是一台长名");
        let packet = frames(&c, "192.168.0.2".parse().unwrap(), 2);
        let peer = parse(&packet[2], 5700, "192.168.0.2").unwrap();
        assert_eq!(peer["nickname"], name);
        assert_eq!(peer["port"], 0);
        let c0 = Core::new(json!({}));
        c0.event("peer", peer);
        assert_eq!(c0.desktop_status()["Peers"], json!([]));
        for i in 0..=32 {
            assert!(share_fields(&raw[..i]).is_none());
        }
        for i in [1, 7, 10, 13, 25] {
            let mut bad = raw.clone();
            bad[i] = 255;
            assert!(share_fields(&bad).is_none());
        }
        let mut other = c;
        other["manufacturer"] = "HONOR".into();
        assert!(third_share(&other).is_none());
    }

    #[test]
    fn coap_both_forms_and_hex() {
        let c = json!({"nickname":"测试电脑","summary":"aabbccddeeff","udid":"abc","tcp":5454,"active":true});
        let packets = frames(&c, "192.168.1.10".parse().unwrap(), 65535);
        for (packet, p) in packets.iter().zip([5684, 5684, 5700]) {
            if p == 5700 {
                assert!(payload(packet, "share_discover")
                    .unwrap()
                    .starts_with(b"7F19530059617001007101007205484F4E4F527306AABBCCDDEEFF"));
            }
            let device = parse(packet, p, "192.168.1.10").unwrap();
            assert_eq!(device["nickname"], "测试电脑");
            if p == 5684 {
                assert_eq!(device["port"], 5454);
                assert_eq!(device["udid"], "abc")
            }
            for n in 0..packet.len() {
                let _ = parse(&packet[..n], p, "127.0.0.1");
            }
        }
    }
}
