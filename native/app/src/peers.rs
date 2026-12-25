use crate::{port, s};
use serde_json::{json, Value};
use std::{
    net::Ipv4Addr,
    time::{Duration, Instant},
};

const TTL: Duration = Duration::from_secs(20);

struct Entry {
    data: Value,
    lan: Option<Instant>,
    ble: Option<Instant>,
}
#[derive(Default)]
pub struct Peers(Vec<Entry>);
pub fn key(d: &Value) -> String {
    if !s(d, "udid").is_empty() {
        format!("udid:{}", s(d, "udid"))
    } else if !s(d, "bleSummary").is_empty() {
        format!("ble:{}", s(d, "bleSummary").to_uppercase())
    } else {
        format!("sum:{}", s(d, "summary"))
    }
}
fn match_field(a: &Value, b: &Value, k: &str) -> Option<bool> {
    let (l, r) = (s(a, k), s(b, k));
    (!l.is_empty() && !r.is_empty()).then(|| l.eq_ignore_ascii_case(r))
}
fn same(a: &Value, b: &Value) -> bool {
    let mut matched = false;
    for k in ["deviceHash", "udid", "bleSummary"] {
        match match_field(a, b, k) {
            Some(false) => return false,
            Some(true) => matched = true,
            _ => {}
        }
    }
    matched || match_field(a, b, "summary") == Some(true)
}
pub fn real(d: &Value) -> bool {
    port(d, "dtcpPort") > 0 && port(d, "dfilePort") > 0 && !s(d, "ip").is_empty()
}
fn local(ip: Ipv4Addr) -> bool {
    ip.is_loopback()
        || hshare_common::networks().iter().any(|n| {
            let Ok(src) = s(n, "Address").parse::<Ipv4Addr>() else {
                return false;
            };
            let mask = u32::MAX << (32 - port(n, "Prefix"));
            (u32::from(src) & mask) == (u32::from(ip) & mask)
        })
}
pub fn direct(peer: &Value, list: &[Value]) -> Option<Value> {
    let mut matches = list
        .iter()
        .filter(|d| real(d) && same(peer, d) && s(d, "ip").parse().is_ok_and(local));
    let result = matches.next()?.clone();
    matches.next().is_none().then_some(result)
}
impl Peers {
    pub fn expire(&mut self) -> bool {
        let mut changed = false;
        self.0.retain_mut(|entry| {
            for (stamp, keys) in [
                (
                    &mut entry.lan,
                    &["ip", "port", "dtcpPort", "dfilePort", "udpPort"][..],
                ),
                (
                    &mut entry.ble,
                    &["bleAddr", "bleAddrType", "blePublish"][..],
                ),
            ] {
                if stamp.is_some_and(|t| t.elapsed() > TTL) {
                    *stamp = None;
                    changed = true;
                    for k in keys {
                        entry.data.as_object_mut().unwrap().remove(*k);
                    }
                }
            }
            entry.lan.is_some() || entry.ble.is_some()
        });
        changed
    }
    pub fn update(&mut self, mut d: Value) -> bool {
        self.expire();
        if !d.is_object() || s(&d, "summary").is_empty() {
            return false;
        }
        let now = Instant::now();
        let mut lan = (!s(&d, "ip").is_empty()).then_some(now);
        let mut ble = (!s(&d, "bleAddr").is_empty()).then_some(now);
        if lan.is_none() && ble.is_none() {
            return false;
        }
        let mut changed = true;
        self.0.retain(|old| {
            let x = &old.data;
            if match_field(&d, x, "udid") == Some(false)
                || match_field(&d, x, "deviceHash") == Some(false)
            {
                return true;
            }
            let ip_name = match_field(&d, x, "ip") == Some(true)
                && match_field(&d, x, "nickname") == Some(true);
            if !same(&d, x) && !ip_name && match_field(&d, x, "bleAddr") != Some(true) {
                return true;
            }
            if match_field(&d, x, "bleSummary") == Some(false)
                && match_field(&d, x, "deviceHash") != Some(true)
            {
                return true;
            }
            // A share_discover packet has no control port or stable identity.
            // Keep the verified companion endpoint for the legacy handshake.
            if port(x, "udpPort") != 0
                && port(&d, "udpPort") == 0
                && (lan.is_none() || match_field(&d, x, "ip") == Some(true))
            {
                for k in ["summary", "port", "deviceType"] {
                    d[k] = x[k].clone();
                }
            }
            if lan.is_none() {
                lan = old.lan
            }
            if ble.is_none() {
                ble = old.ble
            }
            if x["blePublish"] == true && d["blePublish"] != true {
                for k in ["bleAddr", "bleAddrType", "blePublish"] {
                    d[k] = x[k].clone()
                }
                ble = old.ble;
            }
            for k in [
                "ip",
                "udpPort",
                "dtcpPort",
                "dfilePort",
                "port",
                "bleAddr",
                "bleAddrType",
                "bleSummary",
                "deviceHash",
                "udid",
                "isHuawei",
                "nearbyVer",
                "rssi",
                "blePublish",
            ] {
                if (d[k].is_null() || d[k] == "" || d[k] == 0 || d[k] == false) && !x[k].is_null() {
                    d[k] = x[k].clone()
                }
            }
            for k in ["nickname", "btname"] {
                let name = s(&d, k);
                if (name.is_empty()
                    || name.eq_ignore_ascii_case(s(&d, "bleSummary"))
                    || name.ends_with("..."))
                    && !s(x, k).is_empty()
                    && !s(x, k).ends_with("...")
                {
                    d[k] = x[k].clone()
                }
            }
            changed = false;
            false
        });
        d["Key"] = json!(key(&d));
        d["transport"] = json!(match (lan, ble) {
            (Some(_), Some(_)) => "ble+lan",
            (None, _) => "ble",
            _ => "lan",
        });
        self.0.push(Entry { data: d, lan, ble });
        changed
    }
    pub fn list(&mut self) -> Vec<Value> {
        self.expire();
        let mut list: Vec<_> = self
            .0
            .iter()
            .map(|row| {
                let mut d = row.data.clone();
                d["Waiting"] = json!(
                    matches!(port(&d, "deviceType"), 0 | 5 | 6 | 7)
                        && row.ble.is_none()
                        && port(&d, "udpPort") == 0
                        && !real(&d)
                );
                d
            })
            .collect();
        list.sort_by(|a, b| {
            s(a, "nickname")
                .cmp(s(b, "nickname"))
                .then(s(a, "Key").cmp(s(b, "Key")))
        });
        list
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn identity_survives_companion_beacons() {
        let mut table = Peers::default();
        table.update(json!({"ip":"127.0.0.1","nickname":"phone","udid":"abcd","summary":"one","dfilePort":55,"dtcpPort":56,"udpPort":57,"port":58}));
        table.update(json!({"ip":"127.0.0.1","nickname":"phone","summary":"two","port":16778}));
        let list = table.list();
        assert_eq!(list.len(), 1);
        assert_eq!(list[0]["Key"], "udid:abcd");
        assert_eq!(list[0]["summary"], "one");
        assert_eq!(list[0]["port"], 58);
        assert!(real(&list[0]));
        assert!(direct(&json!({"nickname":"phone","summary":"another"}), &list).is_none());
        assert!(direct(&json!({"udid":"abcd"}), &list).is_some());
        table.update(json!({"summary":"one","udid":"abcd","bleAddr":"test"}));
        table.0[0].lan = Some(Instant::now() - TTL);
        let d = &table.list()[0];
        assert!(!real(d));
        assert_eq!(d["bleAddr"], "test")
    }
}
