//! Wi-Fi Direct group owner, temporary Windows hotspot and group client.
//! Only undo changes owned by this session; a manual network change wins.
use super::*;
use anyhow::{bail, ensure, Context};
use std::{net::Ipv4Addr, thread::sleep, time::Instant};
use windows::{
    core::PCWSTR,
    Devices::WiFiDirect::*,
    Foundation::TypedEventHandler,
    Networking::{Connectivity::NetworkInformation, NetworkOperators::*},
    Security::Credentials::PasswordCredential,
    Win32::{
        Foundation::HANDLE,
        NetworkManagement::{IpHelper::*, Ndis::IfOperStatusUp, WiFi::*},
        Networking::WinSock::{AF_INET, SOCKADDR_IN},
    },
};

struct Wlan(HANDLE);
impl Drop for Wlan {
    fn drop(&mut self) {
        unsafe {
            WlanCloseHandle(self.0, None);
        }
    }
}
fn wide(v: &[u16]) -> String {
    String::from_utf16_lossy(v.split(|c| *c == 0).next().unwrap_or_default())
}
impl Wlan {
    fn open() -> Result<Self> {
        let mut h = HANDLE::default();
        let r = unsafe { WlanOpenHandle(2, None, &mut 0, &mut h) };
        ensure!(r == 0, "WlanOpenHandle failed: {r}");
        Ok(Self(h))
    }
    fn interfaces(&self) -> Result<Vec<WLAN_INTERFACE_INFO>> {
        let mut p = std::ptr::null_mut();
        let r = unsafe { WlanEnumInterfaces(self.0, None, &mut p) };
        ensure!(r == 0 && !p.is_null(), "WlanEnumInterfaces failed: {r}");
        // WLAN_INTERFACE_INFO_LIST ends with dwNumberOfItems contiguous items.
        unsafe {
            let list = std::slice::from_raw_parts(
                std::ptr::addr_of!((*p).InterfaceInfo).cast::<WLAN_INTERFACE_INFO>(),
                (*p).dwNumberOfItems as usize,
            )
            .to_vec();
            WlanFreeMemory(p.cast());
            Ok(list)
        }
    }
    fn query(&self, id: &GUID, op: WLAN_INTF_OPCODE) -> Result<Vec<u8>> {
        let mut p = std::ptr::null_mut();
        let mut n = 0;
        let rc = unsafe { WlanQueryInterface(self.0, id, op, None, &mut n, &mut p, None) };
        if rc == 5023 {
            return Ok(vec![]);
        }
        ensure!(rc == 0 && !p.is_null(), "WlanQueryInterface: {rc}");
        unsafe {
            let data = std::slice::from_raw_parts(p.cast::<u8>(), n as usize).to_vec();
            WlanFreeMemory(p);
            Ok(data)
        }
    }
    fn profile(&self, id: &GUID) -> Result<String> {
        let data = self.query(id, wlan_intf_opcode_current_connection)?;
        if data.is_empty() {
            return Ok(String::new());
        }
        ensure!(data.len() >= 520, "Cannot read current WLAN profile");
        if data[0..4] != 1_u32.to_le_bytes() {
            return Ok(String::new());
        }
        Ok(wide(
            &data[8..520]
                .as_chunks::<2>()
                .0
                .iter()
                .copied()
                .map(u16::from_le_bytes)
                .collect::<Vec<_>>(),
        ))
    }
    fn select(&self, id: &GUID, name: &str) -> Result<()> {
        let name = HSTRING::from(name);
        let params = WLAN_CONNECTION_PARAMETERS {
            wlanConnectionMode: wlan_connection_mode_profile,
            strProfile: PCWSTR(name.as_ptr()),
            dot11BssType: dot11_BSS_type_infrastructure,
            ..Default::default()
        };
        let rc = unsafe { WlanConnect(self.0, id, &params, None) };
        ensure!(rc == 0, "WlanConnect failed: {rc}");
        Ok(())
    }
}
fn freq(ch: i32) -> i32 {
    match ch {
        1..=13 => 2407 + ch * 5,
        14 => 2484,
        32..=177 => 5000 + ch * 5,
        _ => 0,
    }
}
pub fn channel() -> (i32, i32) {
    let Ok(h) = Wlan::open() else { return (0, 0) };
    let mut found = (0, 0);
    for item in h.interfaces().unwrap_or_default() {
        if let Ok(data) = h.query(&item.InterfaceGuid, wlan_intf_opcode_channel_number) {
            if data.len() < 4 {
                continue;
            }
            let c = i32::from_le_bytes(data[..4].try_into().unwrap());
            if freq(c) != 0 {
                found = (c, freq(c));
                if item.isState == wlan_interface_state_connected {
                    break;
                }
            }
        }
    }
    found
}
struct Adapter {
    label: String,
    id: String,
    mac: String,
    up: bool,
    ips: Vec<Ipv4Addr>,
}
fn adapters() -> Vec<Adapter> {
    let mut size = 16384u32;
    let mut list = vec![];
    for _ in 0..3 {
        // The Windows adapter list contains pointers into this aligned buffer.
        let mut buf = vec![0u64; (size as usize).div_ceil(8)];
        let mut p = buf.as_mut_ptr().cast::<IP_ADAPTER_ADDRESSES_LH>();
        let rc = unsafe {
            GetAdaptersAddresses(
                AF_INET.0 as u32,
                GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER,
                None,
                Some(p),
                &mut size,
            )
        };
        if rc == 111 {
            continue;
        }
        if rc != 0 {
            break;
        }
        unsafe {
            while let Some(item) = p.as_ref() {
                let mut ips = vec![];
                let mut uni = item.FirstUnicastAddress;
                while let Some(u) = uni.as_ref() {
                    let sock = u.Address;
                    if !sock.lpSockaddr.is_null()
                        && sock.iSockaddrLength as usize >= std::mem::size_of::<SOCKADDR_IN>()
                        && (*sock.lpSockaddr).sa_family == AF_INET
                    {
                        let ip = Ipv4Addr::from(
                            (*sock.lpSockaddr.cast::<SOCKADDR_IN>())
                                .sin_addr
                                .S_un
                                .S_addr
                                .to_ne_bytes(),
                        );
                        if !ip.is_link_local() && !ip.is_unspecified() {
                            ips.push(ip)
                        }
                    }
                    uni = u.Next;
                }
                let name = if item.FriendlyName.is_null() {
                    String::new()
                } else {
                    item.FriendlyName.to_string().unwrap_or_default()
                };
                let desc = if item.Description.is_null() {
                    String::new()
                } else {
                    item.Description.to_string().unwrap_or_default()
                };
                let id = if item.AdapterName.is_null() {
                    String::new()
                } else {
                    item.AdapterName.to_string().unwrap_or_default()
                };
                let mac = if item.PhysicalAddressLength == 6 {
                    mac_bytes(&item.PhysicalAddress[..6]).to_ascii_lowercase()
                } else {
                    String::new()
                };
                list.push(Adapter {
                    label: format!("{name} {desc}").to_ascii_lowercase(),
                    id,
                    mac,
                    up: item.OperStatus == IfOperStatusUp,
                    ips,
                });
                p = item.Next;
            }
        }
        break;
    }
    list
}

pub fn p2p_adapter() -> (String, String) {
    select_adapter(adapters())
}
fn select_adapter(adapters: Vec<Adapter>) -> (String, String) {
    let mut found = (String::new(), String::new());
    let mut rank = 0;
    for ad in adapters {
        if !["wi-fi direct", "local area connection*", "本地连接*"]
            .iter()
            .any(|n| ad.label.contains(n))
        {
            continue;
        }
        if found.0.is_empty() {
            found.0 = ad.mac.clone()
        }
        for ip in ad.ips {
            let common = matches!(ip.octets(), [192, 168, 137 | 49, _]);
            let score = 2 * (ad.up as i32) + common as i32;
            if score > rank {
                rank = score;
                found = (ad.mac.clone(), ip.to_string());
            }
        }
    }
    found
}

fn escape(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
        .replace('\'', "&apos;")
}
fn profile_xml(name: &str, ssid: &str, key: &str) -> String {
    format!(
        r#"<?xml version="1.0"?><WLANProfile xmlns="http://www.microsoft.com/networking/WLAN/profile/v1"><name>{}</name><SSIDConfig><SSID><name>{}</name></SSID><nonBroadcast>true</nonBroadcast></SSIDConfig><connectionType>ESS</connectionType><connectionMode>manual</connectionMode><MSM><security><authEncryption><authentication>WPA2PSK</authentication><encryption>AES</encryption><useOneX>false</useOneX></authEncryption><sharedKey><keyType>passPhrase</keyType><protected>false</protected><keyMaterial>{}</keyMaterial></sharedKey></security></MSM></WLANProfile>"#,
        escape(name),
        escape(ssid),
        escape(key)
    )
}
struct Guest {
    iface: GUID,
    profile: String,
    previous: String,
}
fn restore_profile(profile: &str, current: &str, previous: &str) -> bool {
    !previous.is_empty() && (current.is_empty() || current == profile)
}
impl Guest {
    fn release(&self) -> Result<()> {
        let h = Wlan::open()?;
        let active = h.profile(&self.iface)?;
        let ours = active == self.profile;
        if ours {
            unsafe {
                WlanDisconnect(h.0, &self.iface, None);
            }
        }
        let rc =
            unsafe { WlanDeleteProfile(h.0, &self.iface, &HSTRING::from(&self.profile), None) };
        if restore_profile(&self.profile, &active, &self.previous) {
            h.select(&self.iface, &self.previous)?;
        }
        ensure!(rc == 0 || rc == 1168, "WlanDeleteProfile failed: {rc}");
        Ok(())
    }
    fn join(&self, h: &Wlan, timeout: u32) -> Result<String> {
        h.select(&self.iface, &self.profile)?;
        let id = format!("{{{:?}}}", self.iface);
        let end = Instant::now()
            + Duration::from_millis(if timeout == 0 { 15_000 } else { timeout } as u64);
        let mut associated = false;
        while Instant::now() < end {
            associated = h.profile(&self.iface).is_ok_and(|v| v == self.profile);
            if associated {
                for a in adapters() {
                    if a.up && a.id.eq_ignore_ascii_case(&id) {
                        if let Some(ip) = a.ips.first() {
                            return Ok(ip.to_string());
                        }
                    }
                }
            }
            sleep(Duration::from_millis(200));
        }
        if associated {
            bail!("WLAN GC connected but DHCP IPv4 timed out")
        }
        bail!("WLAN GC association timed out")
    }
}
type Manager = NetworkOperatorTetheringManager;
type Config = NetworkOperatorTetheringAccessPointConfiguration;
struct Hotspot {
    mgr: windows::core::AgileReference<Manager>,
    original: Config,
    ssid: HSTRING,
    pass: HSTRING,
}
fn configure(mgr: &Manager, c: &Config) -> Result<()> {
    let op = mgr.ConfigureAccessPointAsync(c)?;
    let (tx, rx) = mpsc::channel();
    op.when(move |r| {
        let _ = tx.send(r);
    })?;
    match rx.recv_timeout(Duration::from_secs(5)) {
        Ok(r) => Ok(r?),
        Err(_) => {
            let _ = op.Cancel();
            bail!("hotspot configuration timed out")
        }
    }
}
impl Hotspot {
    fn save(ssid: &str, pass: &str) -> Result<Self> {
        let profile = NetworkInformation::GetInternetConnectionProfile()
            .or_else(|_| NetworkInformation::GetConnectionProfiles()?.GetAt(0))?;
        ensure!(
            Manager::GetTetheringCapabilityFromConnectionProfile(&profile)?
                == TetheringCapability::Enabled,
            "tethering unavailable"
        );
        let mgr = Manager::CreateFromConnectionProfile(&profile)?;
        ensure!(
            mgr.TetheringOperationalState()? == TetheringOperationalState::Off,
            "mobile hotspot already in use"
        );
        let original = mgr.GetCurrentAccessPointConfiguration()?;
        ensure!(
            !original.Ssid()?.is_empty() && !original.Passphrase()?.is_empty(),
            "cannot save hotspot configuration"
        );
        Ok(Self {
            mgr: windows::core::AgileReference::new(&mgr)?,
            original,
            ssid: ssid.into(),
            pass: pass.into(),
        })
    }
    fn owned(&self) -> Result<bool> {
        let c = self.mgr.resolve()?.GetCurrentAccessPointConfiguration()?;
        Ok(c.Ssid()? == self.ssid && c.Passphrase()? == self.pass)
    }
    fn enable(&self) -> Result<()> {
        let c = Config::new()?;
        c.SetSsid(&self.ssid)?;
        c.SetPassphrase(&self.pass)?;
        ensure!(
            self.mgr.resolve()?.TetheringOperationalState()? == TetheringOperationalState::Off,
            "mobile hotspot already in use"
        );
        configure(&self.mgr.resolve()?, &c)?;
        ensure!(self.owned()?, "hotspot configuration changed");
        let r = wait(self.mgr.resolve()?.StartTetheringAsync()?, 10000)?;
        ensure!(
            r.Status()? == TetheringOperationStatus::Success && self.owned()?,
            "StartTethering failed: {:?}",
            r.Status()?
        );
        Ok(())
    }
    fn restore(&self) -> Result<()> {
        if self.owned()? {
            if self.mgr.resolve()?.TetheringOperationalState()? != TetheringOperationalState::Off {
                wait(self.mgr.resolve()?.StopTetheringAsync()?, 5000)?;
            }
            ensure!(
                self.mgr.resolve()?.TetheringOperationalState()? == TetheringOperationalState::Off,
                "hotspot stop unconfirmed"
            );
            if self.owned()? {
                configure(&self.mgr.resolve()?, &self.original)?;
            }
        }
        Ok(())
    }
}
struct Group {
    publisher: WiFiDirectAdvertisementPublisher,
    _listener: WiFiDirectConnectionListener,
    devices: Arc<Mutex<Vec<WiFiDirectDevice>>>,
}
impl Group {
    fn start(ssid: &str, pass: &str) -> Result<Self> {
        let devices = Arc::new(Mutex::new(Vec::new()));
        let pending = Arc::downgrade(&devices);
        let listener = WiFiDirectConnectionListener::new()?;
        listener.ConnectionRequested(&TypedEventHandler::<
            WiFiDirectConnectionListener,
            WiFiDirectConnectionRequestedEventArgs,
        >::new(move |_, e| {
            if let (Some(e), Some(list)) = (e.as_ref(), pending.upgrade()) {
                let req = e.GetConnectionRequest()?;
                let id = req.DeviceInformation()?.Id()?;
                if let Ok(device) = wait(WiFiDirectDevice::FromIdAsync(&id)?, 5000) {
                    list.lock().unwrap().push(device)
                }
            }
            Ok(())
        }))?;
        let publisher = WiFiDirectAdvertisementPublisher::new()?;
        let ad = publisher.Advertisement()?;
        ad.SetIsAutonomousGroupOwnerEnabled(true)?;
        ad.SetListenStateDiscoverability(
            WiFiDirectAdvertisementListenStateDiscoverability::Normal,
        )?;
        let legacy = ad.LegacySettings()?;
        legacy.SetIsEnabled(true)?;
        legacy.SetSsid(&HSTRING::from(ssid))?;
        let password = PasswordCredential::new()?;
        password.SetPassword(&HSTRING::from(pass))?;
        legacy.SetPassphrase(&password)?;
        let group = Self {
            publisher,
            _listener: listener,
            devices,
        };
        group.publisher.Start()?;
        use WiFiDirectAdvertisementPublisherStatus as Status;
        for _ in 0..100 {
            match group.publisher.Status()? {
                Status::Started => return Ok(group),
                Status::Aborted => bail!("Wi-Fi Direct aborted"),
                _ => sleep(Duration::from_millis(50)),
            }
        }
        bail!("Wi-Fi Direct startup timed out")
    }
}
impl Drop for Group {
    fn drop(&mut self) {
        for d in self.devices.lock().unwrap().drain(..) {
            let _ = d.Close();
        }
        let _ = self.publisher.Stop();
    }
}
#[derive(Default)]
pub struct Wifi {
    owner: Option<Group>,
    hotspot: Option<Hotspot>,
    guest: Option<Guest>,
    pie: Option<oem::PreferredChannel>,
}
impl Wifi {
    pub fn connect(&mut self, ssid: &str, pass: &str, timeout: u32) -> Result<P2pGcInfo> {
        self.disconnect()?;
        ensure!(
            !ssid.is_empty() && !pass.is_empty(),
            "ssid and passphrase are required for GC connect"
        );
        let h = Wlan::open()?;
        let adapters = h.interfaces()?;
        let iface = adapters
            .iter()
            .filter(|a| {
                !wide(&a.strInterfaceDescription)
                    .to_ascii_lowercase()
                    .contains("wi-fi direct")
            })
            .max_by_key(|a| a.isState == wlan_interface_state_connected)
            .or_else(|| adapters.first())
            .context("no WLAN interface available")?
            .InterfaceGuid;
        let previous = h.profile(&iface)?;
        let profile = format!("HShareGC-{:08x}", GUID::new()?.data1);
        let xml = profile_xml(&profile, ssid, pass);
        let mut why = 0;
        let rc = unsafe {
            WlanSetProfile(
                h.0,
                &iface,
                2,
                &HSTRING::from(xml),
                PCWSTR::null(),
                false,
                None,
                &mut why,
            )
        };
        ensure!(rc == 0, "WlanSetProfile failed: rc={rc} reason={why}");
        let guest = self.guest.insert(Guest {
            iface,
            profile: profile.clone(),
            previous,
        });
        match guest.join(&h, timeout) {
            Ok(local_ip) => Ok(P2pGcInfo {
                local_ip,
                ssid: ssid.to_owned(),
                profile,
                connected: true,
            }),
            Err(e) => {
                self.disconnect()?;
                Err(e)
            }
        }
    }
    pub fn disconnect(&mut self) -> Result<()> {
        if let Some(g) = self.guest.as_ref() {
            g.release()?;
            self.guest = None;
        }
        Ok(())
    }
    pub fn start(&mut self, ssid: &str, pass: &str, dir: &str) -> Result<P2pInfo> {
        self.stop()?;
        let mut ssid = if ssid.is_empty() {
            format!("DIRECT-{:02x}-HonShare", GUID::new()?.data1 as u8)
        } else {
            ssid.to_owned()
        };
        let mut pass = if pass.len() < 8 {
            format!("{:016x}", GUID::new()?.to_u128() as u64)
        } else {
            pass.to_owned()
        };
        self.pie = oem::PreferredChannel::set(channel().0, dir).ok();
        let (transport, status) = match Group::start(&ssid, &pass) {
            Ok(owner) => {
                let config = owner.publisher.Advertisement()?.LegacySettings()?;
                ssid = config.Ssid()?.to_string();
                pass = config.Passphrase()?.Password()?.to_string();
                self.owner = Some(owner);
                ("wfd", "Started(Success)".to_owned())
            }
            Err(e) => {
                self.pie = None;
                let hs = Hotspot::save(&ssid, &pass).with_context(|| {
                    format!("Wi-Fi Direct failed ({e}); hotspot fallback unavailable")
                })?;
                self.hotspot = Some(hs);
                if let Err(err) = self.hotspot.as_ref().unwrap().enable() {
                    self.stop()?;
                    return Err(err).context(format!(
                        "Wi-Fi Direct failed ({e}); hotspot fallback failed"
                    ));
                }
                ("hotspot", format!("HotspotStarted (wfd fallback: {e})"))
            }
        };
        let (mut p2p_mac, mut go_ip) = (String::new(), String::new());
        for _ in 0..30 {
            (p2p_mac, go_ip) = p2p_adapter();
            if !p2p_mac.is_empty() && !go_ip.is_empty() {
                break;
            }
            sleep(Duration::from_millis(100));
        }
        if go_ip.is_empty() {
            go_ip = "192.168.137.1".into()
        }
        let (channel, freq) = match channel() {
            (_, 0) => (6, 2437),
            p => p,
        };
        Ok(P2pInfo {
            ssid,
            passphrase: pass,
            go_ip,
            p2p_mac,
            channel,
            freq,
            status,
            transport: transport.into(),
        })
    }
    pub fn stop(&mut self) -> Result<()> {
        self.owner = None;
        self.pie = None;
        if let Some(h) = self.hotspot.as_ref() {
            h.restore()?;
            self.hotspot = None;
        }
        Ok(())
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn manual_network_change_wins() {
        assert!(!restore_profile("HShareGC-test", "Manual", "Saved"));
        assert!(restore_profile("HShareGC-test", "HShareGC-test", "Saved"));
        assert!(restore_profile("HShareGC-test", "", "Saved"));
        assert!(!restore_profile("HShareGC-test", "", ""));
    }
    #[test]
    fn prefer_active_group_adapter() {
        let make = |label: &str, up: bool, ip: &str| Adapter {
            label: label.into(),
            id: String::new(),
            mac: "aa:bb:cc:dd:ee:ff".into(),
            up,
            ips: vec![ip.parse().unwrap()],
        };
        let (_, ip) = select_adapter(vec![
            make("ethernet", true, "192.168.137.15"),
            make("wi-fi direct", false, "192.168.49.2"),
            make("wi-fi direct", true, "10.1.1.1"),
            make("本地连接* 12", true, "192.168.137.1"),
        ]);
        assert_eq!(ip, "192.168.137.1");
    }
    #[test]
    fn frequencies() {
        assert_eq!(
            [1, 6, 14, 36, 165, 180].map(freq),
            [2412, 2437, 2484, 5180, 5825, 0]
        );
    }
    #[test]
    fn xml() {
        let xml = profile_xml("abc", "手机<1>", "abc'&\"");
        assert!(xml.contains("手机&lt;1&gt;"));
        assert!(xml.contains("abc&apos;&amp;&quot;"));
        assert!(xml.contains("<connectionMode>manual</connectionMode>"));
    }
}
