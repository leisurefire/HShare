use serde_json::Value;
use std::{path::PathBuf, sync::Arc};

pub type EventSink = Arc<dyn Fn(&str, Value) + Send + Sync>;

#[derive(Clone)]
pub struct Host {
    pub event: EventSink,
    pub decide: Arc<dyn Fn(Value) -> bool + Send + Sync>,
    pub config: Arc<dyn Fn() -> Value + Send + Sync>,
    pub peers: Arc<dyn Fn() -> Vec<Value> + Send + Sync>,
}

#[derive(Clone, Debug)]
pub struct File {
    pub path: PathBuf,
    /// Text travels as a virtual 1.txt on DFile. It never needs a disk copy.
    pub inline: Option<Arc<[u8]>>,
    pub name: String,
    pub size: u64,
}

/// Return one private unicast IPv4 address per active multicast adapter.
/// The names are persisted by the desktop, so use the Windows friendly name.
pub fn networks() -> Vec<Value> {
    use std::net::Ipv4Addr;
    use windows_sys::Win32::{NetworkManagement::IpHelper::*, Networking::WinSock::*};
    let mut result = vec![];
    let mut bytes = 16384u32;
    for _ in 0..3 {
        let mut buf = vec![0u64; (bytes as usize).div_ceil(8)];
        let mut adapter = buf.as_mut_ptr().cast::<IP_ADAPTER_ADDRESSES_LH>();
        // All pointers returned by GetAdaptersAddresses live in this aligned buffer.
        unsafe {
            match GetAdaptersAddresses(
                AF_INET as u32,
                GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER,
                std::ptr::null(),
                adapter,
                &mut bytes,
            ) {
                111 => continue,
                0 => (),
                _ => break,
            }
            while let Some(a) = adapter.as_ref() {
                adapter = a.Next;
                if a.OperStatus != 1
                    || a.IfType == 24
                    || a.Anonymous2.Flags & 0x10 != 0
                    || a.FriendlyName.is_null()
                {
                    continue;
                }
                let mut n = 0;
                while *a.FriendlyName.add(n) != 0 {
                    n += 1;
                }
                let name = String::from_utf16_lossy(std::slice::from_raw_parts(a.FriendlyName, n));
                let mut cursor = a.FirstUnicastAddress;
                while let Some(unicast) = cursor.as_ref() {
                    cursor = unicast.Next;
                    let Some(addr) = unicast.Address.lpSockaddr.cast::<SOCKADDR_IN>().as_ref()
                    else {
                        continue;
                    };
                    if addr.sin_family != AF_INET {
                        continue;
                    }
                    let ip = Ipv4Addr::from(addr.sin_addr.S_un.S_addr.to_ne_bytes());
                    let prefix = unicast.OnLinkPrefixLength;
                    if ip.is_private() && (1..=30).contains(&prefix) {
                        result.push(serde_json::json!({"Name":name,"Address":ip.to_string(),"Prefix":prefix}));
                        break;
                    }
                }
            }
        }
        break;
    }
    result.sort_by_key(|n| {
        !matches!(
            n["Name"].as_str().unwrap_or("").to_lowercase().as_str(),
            "wi-fi" | "wlan" | "无线局域网"
        )
    });
    result
}
