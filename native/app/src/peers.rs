use crate::{port, s};
use serde_json::{json, Value};
use std::{
    net::Ipv4Addr,
    time::{Duration, Instant},
};

const TTL: Duration = Duration::from_secs(20);
const RESCAN_GRACE: Duration = Duration::from_secs(6);

struct Entry {
    data: Value,
    lan_until: Option<Instant>,
    ble_until: Option<Instant>,
}
impl Entry {
    fn expire(&mut self, now: Instant) -> bool {
        let mut changed = false;
        for (deadline, keys) in [
            (
                &mut self.lan_until,
                &["ip", "port", "dtcpPort", "dfilePort", "udpPort"][..],
            ),
            (
                &mut self.ble_until,
                &["bleAddr", "bleAddrType", "blePublish"][..],
            ),
        ] {
            if deadline.is_some_and(|t| now >= t) {
                *deadline = None;
                changed = true;
                for k in keys {
                    self.data.as_object_mut().unwrap().remove(*k);
                }
            }
        }
        if changed {
            self.data["transport"] = json!(if self.ble_until.is_some() {
                "ble"
            } else {
                "lan"
            });
        }
        changed
    }
    fn live(&self) -> bool {
        self.lan_until.is_some() || self.ble_until.is_some()
    }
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
    // Preserve a valid selection while scanning, but require each old route
    // to be seen again. Repeated clicks must never extend its lifetime.
    pub fn rescan(&mut self, now: Instant) {
        for row in &mut self.0 {
            for deadline in [&mut row.lan_until, &mut row.ble_until]
                .into_iter()
                .flatten()
            {
                *deadline = (*deadline).min(now + RESCAN_GRACE);
            }
        }
    }
    pub fn expire(&mut self) -> bool {
        self.expire_at(Instant::now())
    }
    fn expire_at(&mut self, now: Instant) -> bool {
        let mut changed = false;
        self.0.retain_mut(|entry| {
            changed |= entry.expire(now);
            entry.live()
        });
        changed
    }
    pub fn update(&mut self, mut d: Value) -> bool {
        self.expire();
        if !d.is_object() || s(&d, "summary").is_empty() {
            return false;
        }
        let now = Instant::now();
        let mut lan = (!s(&d, "ip").is_empty()).then_some(now + TTL);
        let mut ble = (!s(&d, "bleAddr").is_empty()).then_some(now + TTL);
        if lan.is_none() && ble.is_none() {
            return false;
        }
        let mut merged = false;
        let mut improved = false;
        self.0.retain_mut(|old| {
            let x = &old.data;
            let hash = match_field(&d, x, "deviceHash");
            let uid = match_field(&d, x, "udid");
            let address = match_field(&d, x, "bleAddr") == Some(true);
            let summary = match_field(&d, x, "bleSummary");
            let rotated = summary == Some(false);
            let primary = key(&d) == x["Key"];
            if primary && (hash == Some(false) || uid == Some(false)) {
                // Conflicting identity: replace, do not inherit the old routes
                // or emit two identical keys into Svelte's keyed list.
                return false;
            }
            // A radio address can be reused. Drop just the previous radio
            // route, never lend its LAN endpoint to the new advertiser.
            if address
                && (hash == Some(false) || (rotated && hash != Some(true) && uid != Some(true)))
            {
                old.ble_until = Some(now);
                old.expire(now);
                return old.live();
            }
            if uid == Some(false) || hash == Some(false) {
                return true;
            }
            let ip_name = match_field(&d, x, "ip") == Some(true)
                && (match_field(&d, x, "nickname") == Some(true)
                    || (!s(&d, "nickname").is_empty() && s(&d, "nickname") == s(x, "btname")));
            // The top-level CoAP summary may be shared by several phones.
            // Only merge by it for two records keyed by that summary.
            if hash != Some(true)
                && uid != Some(true)
                && (rotated || !(primary || ip_name || address || summary == Some(true)))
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
                lan = old.lan_until
            }
            if ble.is_none() {
                ble = old.ble_until
            }
            if x["blePublish"] == true && d["blePublish"] != true {
                for k in ["bleAddr", "bleAddrType", "blePublish"] {
                    d[k] = x[k].clone()
                }
                ble = old.ble_until;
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
                let prior = s(x, k);
                if !prior.is_empty()
                    && !prior.eq_ignore_ascii_case(s(x, "bleSummary"))
                    && (name.is_empty()
                        || name.eq_ignore_ascii_case(s(&d, "bleSummary"))
                        || (name.ends_with("...") && !prior.ends_with("...")))
                {
                    d[k] = x[k].clone()
                }
            }
            improved |= (old.ble_until.is_none() && ble.is_some())
                || (s(x, "udid").is_empty() && !s(&d, "udid").is_empty())
                || (s(x, "nickname").eq_ignore_ascii_case(s(x, "bleSummary"))
                    && !s(&d, "nickname").eq_ignore_ascii_case(s(&d, "bleSummary")))
                || (d["blePublish"] == true && (x["blePublish"] != true || !address));
            merged = true;
            false
        });
        d["Key"] = json!(key(&d));
        d["transport"] = json!(match (lan, ble) {
            (Some(_), Some(_)) => "ble+lan",
            (None, _) => "ble",
            _ => "lan",
        });
        self.0.push(Entry {
            data: d,
            lan_until: lan,
            ble_until: ble,
        });
        !merged || improved
    }
    pub fn list(&mut self) -> Vec<Value> {
        self.expire();
        let mut list: Vec<_> = self
            .0
            .iter()
            .map(|row| {
                let mut d = row.data.clone();
                d["Waiting"] = json!(
                    (matches!(port(&d, "deviceType"), 0 | 5 | 6 | 7)
                        || d["shareDiscovery"] == true)
                        && row.ble_until.is_none()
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
    fn rotation_replaces_the_radio_route_without_borrowing_other_names() {
        let mut table = Peers::default();
        let hash = "AB".repeat(20);
        let mut ble = json!({"bleAddr":"01","summary":"111111111111","bleSummary":"111111111111",
             "nickname":"Phone","deviceHash":hash,"blePublish":true});
        table.update(ble.clone());
        ble["bleAddr"] = json!("02");
        ble["bleSummary"] = json!("222222222222");
        ble["summary"] = ble["bleSummary"].clone();
        ble["nickname"] = ble["bleSummary"].clone();
        table.update(ble.clone());
        let list = table.list();
        assert_eq!(list.len(), 1);
        assert_eq!(list[0]["nickname"], "Phone");
        assert_eq!(list[0]["bleAddr"], "02");
        ble["deviceHash"] = json!("");
        ble["bleSummary"] = json!("333333333333");
        ble["summary"] = ble["bleSummary"].clone();
        ble["nickname"] = ble["bleSummary"].clone();
        table.update(ble);
        assert_eq!(table.list().len(), 1);
        assert_eq!(table.list()[0]["nickname"], "333333333333");
    }
    #[test]
    fn scan_does_not_extend_a_dead_route_or_discard_a_live_one() {
        let mut table = Peers::default();
        let phone =
            json!({"deviceType":0,"summary":"lan","udid":"id","ip":"192.0.2.1","deviceHash":"aa"});
        table.update(phone.clone());
        table.update(json!({"summary":"ble","bleAddr":"01","deviceHash":"aa"}));
        let now = Instant::now();
        table.rescan(now);
        table.rescan(now + Duration::from_secs(2));
        table.update(phone);
        assert!(table.expire_at(now + RESCAN_GRACE));
        let list = table.list();
        assert_eq!(list.len(), 1);
        assert_eq!(list[0]["Waiting"], true);
        assert_eq!(list[0]["transport"], "lan");
        assert!(list[0]["bleAddr"].is_null());
    }
    #[test]
    fn shared_summary_or_nickname_does_not_join_two_devices() {
        let mut table = Peers::default();
        for uid in ["a", "b"] {
            table.update(json!({"summary":"123456789012345678","nickname":"Phone","udid":uid,"ip":"192.0.2.1"}));
        }
        table.update(json!({"summary":"123456789012345678","nickname":"Phone","bleSummary":"1122334455AA","bleAddr":"01"}));
        assert_eq!(table.list().len(), 3);
        assert!(table.list().iter().find(|p| p["bleAddr"] == "01").unwrap()["ip"].is_null());
    }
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
        table.0[0].lan_until = Some(Instant::now());
        let d = &table.list()[0];
        assert!(!real(d));
        assert_eq!(d["bleAddr"], "test")
    }
}
