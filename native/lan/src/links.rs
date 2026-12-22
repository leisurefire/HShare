// SPDX-License-Identifier: GPL-3.0-only
//! Only adapters selected in this session participate in discovery.
use crate::{
    discovery::{Net, MULTICAST, PORT},
    receive,
};
use serde_json::Value;
use std::{
    future::poll_fn,
    io,
    net::{Ipv4Addr, SocketAddr},
    task::Poll,
};
use tokio::net::{TcpListener, TcpStream, UdpSocket};

pub struct Link {
    pub net: Net,
    pub port: u16,
    listener: TcpListener,
}

pub fn networks(rows: &Value) -> Vec<Net> {
    let mut result = Vec::<Net>::new();
    for row in rows.as_array().into_iter().flatten().take(16) {
        let Some(address) = row["Address"]
            .as_str()
            .and_then(|v| v.parse::<Ipv4Addr>().ok())
        else {
            continue;
        };
        let Some(prefix @ 1..=30) = row["Prefix"].as_u64() else {
            continue;
        };
        let net = Net {
            address,
            prefix: prefix as u8,
        };
        if address.is_private()
            && !result.iter().any(|n| {
                n.address == address || (n.prefix == net.prefix && n.broadcast() == net.broadcast())
            })
        {
            result.push(net);
        }
    }
    result
}

pub fn route(nets: impl Iterator<Item = Net> + Clone, ip: Ipv4Addr) -> Option<Net> {
    if nets.clone().any(|n| n.address == ip) {
        return None;
    }
    nets.filter(|n| n.admits(ip)).max_by_key(|n| n.prefix)
}

pub async fn sync(links: &mut Vec<Link>, udp: &UdpSocket, desired: &[Net]) {
    links.retain(|link| {
        if desired.contains(&link.net) {
            return true;
        }
        let _ = udp.leave_multicast_v4(MULTICAST, link.net.address);
        false
    });
    for &net in desired {
        if links.iter().any(|link| link.net == net) {
            continue;
        }
        let Ok(listener) = receive::listen(net.address).await else {
            continue;
        };
        let Ok(addr) = listener.local_addr() else {
            continue;
        };
        // Directed broadcast still works on adapters without multicast.
        let _ = udp.join_multicast_v4(MULTICAST, net.address);
        links.push(Link {
            net,
            port: addr.port(),
            listener,
        });
    }
}

pub async fn announce(udp: &UdpSocket, net: Net, packet: &[u8]) -> bool {
    let directed = udp.send_to(packet, (net.broadcast(), PORT)).await.is_ok();
    if socket2::SockRef::from(udp)
        .set_multicast_if_v4(&net.address)
        .is_ok()
    {
        return udp.send_to(packet, (MULTICAST, PORT)).await.is_ok() || directed;
    }
    directed
}

pub async fn accept(links: &[Link]) -> io::Result<(TcpStream, SocketAddr, Net)> {
    poll_fn(|cx| {
        for link in links {
            if let Poll::Ready(result) = link.listener.poll_accept(cx) {
                return Poll::Ready(result.map(|(stream, peer)| (stream, peer, link.net)));
            }
        }
        Poll::Pending
    })
    .await
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    #[tokio::test]
    async fn independent_listeners_follow_adapter_changes() {
        let udp = UdpSocket::bind((Ipv4Addr::LOCALHOST, 0)).await.unwrap();
        let mut links = vec![];
        let a = Net {
            address: Ipv4Addr::LOCALHOST,
            prefix: 24,
        };
        let b = Net {
            address: Ipv4Addr::new(127, 0, 1, 1),
            prefix: 24,
        };
        sync(&mut links, &udp, &[a, b]).await;
        assert_eq!(links.len(), 2);
        let port = links[1].port;
        let _client = TcpStream::connect((b.address, port)).await.unwrap();
        let (_, _, via) = tokio::time::timeout(std::time::Duration::from_secs(2), accept(&links))
            .await
            .unwrap()
            .unwrap();
        assert_eq!(via, b);
        sync(&mut links, &udp, &[b]).await;
        assert_eq!(links[0].port, port);
        sync(&mut links, &udp, &[]).await;
        assert!(links.is_empty());
        sync(&mut links, &udp, &[a]).await;
        assert_eq!(links[0].net, a);
    }
    #[test]
    fn only_selected_private_subnets_with_real_masks() {
        let rows = json!([
            {"Address":"10.0.4.1","Prefix":16},
            {"Address":"10.0.1.2","Prefix":16},
            {"Address":"10.0.3.1","Prefix":24},
            {"Address":"192.168.4.1","Prefix":23},
            {"Address":"8.8.8.8","Prefix":24},
            {"Address":"172.16.0.1","Prefix":0}
        ]);
        let nets = networks(&rows);
        assert_eq!(nets.len(), 3);
        let find = |s: &str| route(nets.iter().copied(), s.parse().unwrap());
        assert_eq!(find("10.0.5.3"), Some(nets[0]));
        assert_eq!(find("10.0.3.3"), Some(nets[1]));
        assert_eq!(find("192.168.5.3"), Some(nets[2]));
        for ip in ["192.168.6.3", "10.0.3.1", "172.16.1.1"] {
            assert_eq!(find(ip), None);
        }
    }
}
