use serde_json::Value;
use std::{
    path::{Path, PathBuf},
    sync::{Arc, LazyLock, Mutex},
    time::{Duration, Instant},
};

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

type NetworkCache = Mutex<Option<(Instant, Vec<Value>)>>;

const NETWORKS_CACHE_TTL: Duration = Duration::from_millis(1500);
static NETWORKS_CACHE: LazyLock<NetworkCache> = LazyLock::new(|| Mutex::new(None));

/// Return one private unicast IPv4 address per active multicast adapter.
/// Cached briefly to avoid repeated Win32 GetAdaptersAddresses calls on hot
/// discovery paths. The names are persisted by the desktop, so use the
/// Windows friendly name.
pub fn networks() -> Vec<Value> {
    if let Ok(guard) = NETWORKS_CACHE.lock() {
        if let Some((at, cached)) = guard.as_ref() {
            if at.elapsed() < NETWORKS_CACHE_TTL {
                return cached.clone();
            }
        }
    }
    let result = query_networks();
    if let Ok(mut guard) = NETWORKS_CACHE.lock() {
        *guard = Some((Instant::now(), result.clone()));
    }
    result
}

fn query_networks() -> Vec<Value> {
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

/// Return free bytes available to the current user on the volume containing
/// `path` (or its nearest existing ancestor). Returns `None` if unavailable.
pub fn available_space(path: &Path) -> Option<u64> {
    #[cfg(windows)]
    {
        use std::os::windows::ffi::OsStrExt;
        #[link(name = "kernel32")]
        extern "system" {
            fn GetDiskFreeSpaceExW(
                lp_directory_name: *const u16,
                lp_free_bytes_available_to_caller: *mut u64,
                lp_total_number_of_bytes: *mut u64,
                lp_total_number_of_free_bytes: *mut u64,
            ) -> i32;
        }
        let mut target = path;
        while !target.exists() {
            target = target.parent()?;
        }
        let wide: Vec<u16> = target
            .as_os_str()
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();
        let mut free_available = 0u64;
        let ok = unsafe {
            GetDiskFreeSpaceExW(
                wide.as_ptr(),
                &mut free_available,
                std::ptr::null_mut(),
                std::ptr::null_mut(),
            )
        };
        (ok != 0).then_some(free_available)
    }
    #[cfg(not(windows))]
    {
        let _ = path;
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn available_space_reports_temp_volume() {
        let free = available_space(&std::env::temp_dir());
        #[cfg(windows)]
        assert!(free.is_some_and(|bytes| bytes > 0));
        #[cfg(not(windows))]
        assert!(free.is_none());
    }
}
