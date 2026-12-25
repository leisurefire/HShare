// SPDX-License-Identifier: GPL-3.0-only
//! Adapted from NekoDrop 33795c98d182 for HShare, 2026-12-21. In-process session, private queues.
use crate::{
    discovery::{self, Net, Peer, PORT},
    files,
    identity::Identity,
    links, receive, send,
};
use serde_json::{json, Value};
use std::{
    collections::HashMap,
    io,
    net::{Ipv4Addr, SocketAddr, SocketAddrV4},
    path::PathBuf,
    sync::Arc,
    time::{Duration, Instant},
};
use tokio::{
    net::{TcpStream, UdpSocket},
    sync::{mpsc, oneshot},
    task::JoinSet,
    time::{interval, timeout},
};
use uuid::Uuid;

pub struct Events(pub std::sync::mpsc::SyncSender<Value>);
impl Events {
    fn emit(&self, event: &str, mut data: Value) {
        data["event"] = event.into();
        data["protocol"] = "huawei".into();

        if event == "incoming" || data["state"] == "sending" {
            let _ = self.0.try_send(data);
        } else {
            let _ = self.0.send(data);
        }
    }
}
struct Host {
    events: Arc<Events>,
    me: Identity,
    name: String,
    folder: PathBuf,
}
struct Active {
    id: String,
    stop: oneshot::Sender<()>,
    answer: Option<oneshot::Sender<bool>>,
}
impl Host {
    async fn receive(
        &self,
        endpoints: (Ipv4Addr, Ipv4Addr),
        stream: TcpStream,
        sender: String,
        id: &str,
        answer: oneshot::Receiver<bool>,
        stop: oneshot::Receiver<()>,
    ) {
        let job = receive::Job {
            me: &self.me,
            name: &self.name,
            local: endpoints.0,
            phone: endpoints.1,
            folder: &self.folder,
        };
        let ask = |count: usize, total: u64| async move {
            self.events.emit(
                "asked",
                json!({"id":id,"sender":sender,"model":"Huawei","waits":true,"contact":false,"total":total,
        "files":vec![json!({"name":"","type":""});count.min(999)]}),
            );
            matches!(timeout(Duration::from_secs(45), answer).await, Ok(Ok(true)))
        };
        let progress = |done, total| {
            self.events
                .emit("incoming", json!({"id":id,"done":done,"total":total}))
        };
        match receive::receive(
            &job,
            stream,
            async {
                let _ = stop.await;
            },
            ask,
            progress,
        )
        .await
        {
            Ok(Some(paths)) => {
                let names: Vec<_> = paths
                    .iter()
                    .filter_map(|p| p.file_name())
                    .map(|s| s.to_string_lossy())
                    .collect();
                self.events.emit(
                    "stored",
                    json!({"id":id,"folder":self.folder,"names":names}),
                );
            }
            Ok(None) => self
                .events
                .emit("lost", json!({"id":id,"reason":"cancelled"})),
            Err(e) => self
                .events
                .emit("lost", json!({"id":id,"reason":e.to_string()})),
        }
    }
    async fn send(
        &self,
        local: Ipv4Addr,
        peer: Peer,
        paths: Vec<PathBuf>,
        id: &str,
        stop: oneshot::Receiver<()>,
    ) -> io::Result<()> {
        let files = files::outgoing(&paths)?;
        let total: u64 = files.iter().map(|f| f.size).sum();
        let job = send::Job {
            me: &self.me,
            name: &self.name,
            local,
            to: SocketAddrV4::new(peer.host, peer.port),
            files: &files,
        };
        self.events.emit("send", json!({"id":id,"state":"asking"}));
        let progress = |done| {
            self.events.emit(
                "send",
                json!({"id":id,"state":"sending","done":done,"total":total}),
            )
        };
        match send::send(
            &job,
            async {
                let _ = stop.await;
            },
            progress,
        )
        .await?
        {
            send::Sent::Delivered => self.events.emit(
                "send",
                json!({"id":id,"state":"sent","done":total,"total":total,"allFilesSent":true}),
            ),
            send::Sent::Declined => self
                .events
                .emit("send", json!({"id":id,"state":"declined"})),
            send::Sent::Cancelled => failed(&self.events, id, "cancelled"),
        }
        Ok(())
    }
    fn advert(&self, link: &links::Link, looking: bool) -> Vec<u8> {
        discovery::advertise(
            link.net.address,
            link.port,
            &self.me.udid(),
            &self.name,
            looking,
        )
    }
}
fn failed(events: &Events, id: &str, reason: &str) {
    events.emit("send", json!({"id":id,"state":"failed","reason":reason}))
}
fn socket() -> io::Result<UdpSocket> {
    use socket2::{Domain, Protocol, Socket, Type};
    let s = Socket::new(Domain::IPV4, Type::DGRAM, Some(Protocol::UDP))?;
    s.set_nonblocking(true)?;
    s.set_broadcast(true)?;
    s.bind(&SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, PORT).into())?;
    UdpSocket::from_std(s.into())
}
struct Seen {
    peer: Peer,
    net: Net,
    selection: String,
    last: Instant,
    expiry: Duration,
    confirm_by: Option<Instant>,
}
impl Seen {
    fn new(peer: Peer, net: Net, now: Instant) -> Self {
        Self {
            peer,
            net,
            selection: format!("hw:{}", Uuid::new_v4().simple()),
            last: now,
            expiry: Duration::from_secs(20),
            confirm_by: None,
        }
    }
    fn fresh(&self, now: Instant) -> bool {
        now.duration_since(self.last) < self.expiry && self.confirm_by.is_none_or(|t| now < t)
    }
    fn rescan(&mut self, now: Instant) {
        // Allow the immediate burst and the next four-second query to land.
        // Further clicks must not keep a vanished endpoint alive.
        self.confirm_by.get_or_insert(now + Duration::from_secs(6));
    }
    fn observe(&mut self, peer: Peer, net: Net, now: Instant) -> bool {
        // UDIDs are advertised in the clear. Never carry a pending selection
        // across a change of destination, even if the same UDID was claimed.
        if self.net != net
            || self.peer.host != peer.host
            || self.peer.port != peer.port
            || !self.fresh(now)
        {
            *self = Self::new(peer, net, now);
            return true;
        }
        let gap = now.duration_since(self.last);
        if gap >= Duration::from_millis(600) {
            self.expiry = (gap * 4).clamp(Duration::from_secs(6), Duration::from_secs(20));
        }
        self.last = now;
        self.confirm_by = None;
        let changed = self.peer != peer;
        self.peer = peer;
        changed
    }
    fn show(&self, events: &Events) {
        let p = &self.peer;
        events.emit(
            "peer",
            json!({"id":self.selection,"name":p.name,"model":format!("{} {}",p.brand,p.kind),
            "uncertain":!p.offers_share,"local":self.net.address}),
        );
    }
}

pub async fn run(
    config: Value,
    mut commands: mpsc::Receiver<Value>,
    events: Arc<Events>,
) -> Result<(), Box<dyn std::error::Error>> {
    let text = |key: &str| config[key].as_str().ok_or("missing configuration");
    let folder = PathBuf::from(text("folder")?);
    let identity = PathBuf::from(text("identity")?);
    if !folder.is_absolute() || !identity.is_absolute() {
        return Err("expected absolute path".into());
    }
    std::fs::create_dir_all(&folder)?;
    let host = Arc::new(Host {
        events: events.clone(),
        me: Identity::load(&identity)?,
        name: text("name")?.to_owned(),
        folder,
    });
    let udp = socket()?;
    let mut links = Vec::new();
    let mut peers: HashMap<String, Seen> = HashMap::new();
    let mut active: Option<Active> = None;
    let mut transfers = JoinSet::new();
    events.emit("ready", json!({}));
    let (mut visible, mut looking) = (false, false);
    let mut timer = interval(Duration::from_secs(1));
    timer.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    let mut ticks = 0u64;
    let mut buf = [0; 8193];
    let mut replies = HashMap::new();
    let mut status = None;
    let mut broadcast_failed = false;
    loop {
        tokio::select! {
        biased;
        Some(result)=transfers.join_next(), if !transfers.is_empty()=>{
            active=None;
            result?;
        }
        cmd=commands.recv()=>{
            let Some(cmd)=cmd else{break};
            let id=cmd["id"].as_str().unwrap_or_default();
            match cmd["do"].as_str().unwrap_or_default(){
                "networks"=>{
                    let wanted=links::networks(&cmd["nets"]);
                    links::sync(&mut links,&udp,&wanted).await;
                    let next:Vec<_>=links.iter().map(|l|l.net).collect();
                    if status.as_ref()!=Some(&next) {
                        peers.retain(|_,s|{
                            let keep=links::route(next.iter().copied(),s.peer.host)==Some(s.net);
                            if !keep && looking {events.emit("peer_gone",json!({"id":s.selection}));}
                            keep
                        });
                        events.emit("networks",json!({"addresses":next.iter().map(|n|n.address).collect::<Vec<_>>()}));
                        status=Some(next);
                        replies.clear();
                        ticks=0;
                        timer.reset_immediately();
                    }
                }
                "config"=>{visible=cmd["values"]["discoverable"]==true;ticks=0;timer.reset_immediately();}
                "look"=>{
                    let rescan=looking && cmd["on"]==true;
                    looking=cmd["on"]==true;
                    let now=Instant::now();
                    peers.retain(|_,s|{
                        let fresh=s.fresh(now);
                        if !fresh || !looking {events.emit("peer_gone",json!({"id":s.selection}));}
                        else if rescan {s.rescan(now);}
                        else {s.show(&events);}
                        fresh
                    });
                    ticks=0;
                    timer.reset_immediately();
                }
                "answer"=>if let Some(job)=active.as_mut().filter(|a|a.id==id){
                    if let Some(tx)=job.answer.take(){let _=tx.send(cmd["accept"]==true);}
                }
                "cancel"=>if active.as_ref().is_some_and(|a|a.id==id){
                    if let Some(job)=active.take(){let _=job.stop.send(());}
                }
                "send"=>{
                    if !transfers.is_empty(){failed(&events,id,"busy");continue;}
                    let key=cmd["peer"].as_str().unwrap_or_default();
                    let Some(seen)=peers.values().find(|s|s.selection==key && s.fresh(Instant::now())) else {failed(&events,id,"peer_gone");continue;};
                    let (peer,local)=(seen.peer.clone(),seen.net.address);
                    let Ok(paths)=serde_json::from_value::<Vec<PathBuf>>(cmd["files"].clone()) else {failed(&events,id,"invalid files");continue;};
                    let (stop,rx)=oneshot::channel();
                    let id=id.to_owned();
                    active=Some(Active{id:id.clone(),stop,answer:None});
                    let host=host.clone();
                    transfers.spawn(async move{if let Err(e)=host.send(local,peer,paths,&id,rx).await{failed(&host.events,&id,&e.to_string())}});
                }
                _=>{}
            }
        }
        _=timer.tick()=>{
            let now=Instant::now();
            peers.retain(|_,s|{
                let fresh=s.fresh(now);
                if !fresh && looking{events.emit("peer_gone",json!({"id":s.selection}));}
                fresh
            });
            replies.retain(|_,at:&mut Instant|now.duration_since(*at)<Duration::from_secs(3));
            if (looking||visible) && (ticks<3 || ticks.is_multiple_of(4)) {
                let mut failed=false;
                for link in &links {
                    let data=host.advert(link,looking);
                    if !links::announce(&udp,link.net,&data).await {failed=true;}
                }
                if failed!=broadcast_failed {
                    events.emit("broadcast",json!({"failed":failed}));
                    broadcast_failed=failed;
                }
            }
            ticks=ticks.wrapping_add(1);
        }
        incoming=links::accept(&links)=>{
            let (stream,addr,net)=match incoming {
                Ok(incoming)=>incoming,
                Err(_)=>{
                    links::sync(&mut links,&udp,&[]).await;
                    if looking {for s in peers.values(){events.emit("peer_gone",json!({"id":s.selection}));}}
                    peers.clear();
                    events.emit("networks",json!({"addresses":[]}));
                    status=None;
                    continue
                }
            };
            let SocketAddr::V4(addr)=addr else{continue};
            let phone=*addr.ip();
            if !visible||links::route(links.iter().map(|l|l.net),phone)!=Some(net)||!transfers.is_empty(){continue;}
            let sender=peers.values().find(|s|s.net==net && s.peer.host==phone).map(|s|s.peer.name.clone()).unwrap_or_else(||"Huawei".into());
            let id=format!("hr:{}",Uuid::new_v4().simple());
            let (stop,rx)=oneshot::channel(); let (tx,answer)=oneshot::channel();
            active=Some(Active{id:id.clone(),stop,answer:Some(tx)});
            let host=host.clone();
            transfers.spawn(async move{host.receive((net.address,phone),stream,sender,&id,answer,rx).await;});
        }
        packet=udp.recv_from(&mut buf)=>{
            let (n,src)=match packet {
                Err(e) if matches!(e.kind(),io::ErrorKind::ConnectionReset|io::ErrorKind::ConnectionRefused|io::ErrorKind::NetworkUnreachable)=>continue,
                other=>other?
            };
            let SocketAddr::V4(src)=src else{continue};
            if !visible&&!looking{continue;}
            let ip=*src.ip();
            let Some(net)=links::route(links.iter().map(|l|l.net),ip) else {continue};
            let Ok(ad)=discovery::parse(&buf[..n],ip,&net) else{continue;};
            if let Some(token)=ad.confirm{let _=udp.send_to(&discovery::acknowledge(token),src).await;}
            let now=Instant::now();
            if visible&&replies.len()<256&&!replies.contains_key(&ip){
                replies.insert(ip,now);
                if let Some(link)=links.iter().find(|l|l.net==net) {
                    let _=udp.send_to(&host.advert(link,false),(ip,PORT)).await;
                }
            }
            let key=ad.peer.id.clone();
            // An address may have been reassigned to a different device.
            peers.retain(|id,s|{
                let keep=*id==key || s.peer.host!=ip;
                if !keep && looking{events.emit("peer_gone",json!({"id":s.selection}));}
                keep
            });
            if let Some(s)=peers.get_mut(&key) {
                let old=s.selection.clone();
                if s.observe(ad.peer,net,now)&&looking {
                    if old!=s.selection {events.emit("peer_gone",json!({"id":old}));}
                    s.show(&events);
                }
            } else if peers.len()<256 {
                let s=Seen::new(ad.peer,net,now);
                if looking {s.show(&events);}
                peers.insert(key,s);
            }
        }
        }
    }
    if let Some(job) = active {
        let _ = job.stop.send(());
    }
    let _ = timeout(Duration::from_secs(2), transfers.join_next()).await;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn manual_search_needs_a_fresh_response_and_keeps_a_live_selection() {
        let net = Net {
            address: Ipv4Addr::new(192, 168, 1, 1),
            prefix: 24,
        };
        let ip = Ipv4Addr::new(192, 168, 1, 4);
        let data = discovery::advertise(ip, 38790, "ABCDEF123456", "Phone", true);
        let mut peer = discovery::parse(&data, ip, &net).unwrap().peer;
        peer.offers_share = false;
        let now = Instant::now();
        let mut s = Seen::new(peer.clone(), net, now);
        let key = s.selection.clone();
        s.rescan(now);
        s.rescan(now + Duration::from_secs(2));
        assert!(!s.fresh(now + Duration::from_secs(6)));
        assert!(!s.observe(peer, net, now + Duration::from_secs(3)));
        assert!(s.fresh(now + Duration::from_secs(7)));
        assert_eq!(key, s.selection);
    }
    #[test]
    fn changes_in_readiness_keep_selection_but_a_new_destination_does_not() {
        let net = Net {
            address: Ipv4Addr::new(192, 168, 1, 1),
            prefix: 24,
        };
        let ip = Ipv4Addr::new(192, 168, 1, 4);
        let data = discovery::advertise(ip, 38790, "ABCDEF123456", "Phone", true);
        let mut peer = discovery::parse(&data, ip, &net).unwrap().peer;
        let t = Instant::now();
        let mut s = Seen::new(peer.clone(), net, t);
        let first = s.selection.clone();
        peer.offers_share = false;
        assert!(s.observe(peer.clone(), net, t + Duration::from_secs(1)));
        assert_eq!(s.selection, first);
        assert!(!s.fresh(t + Duration::from_secs(8)));
        peer.host = Ipv4Addr::new(192, 168, 1, 5);
        assert!(s.observe(peer.clone(), net, t + Duration::from_secs(2)));
        assert_ne!(s.selection, first);
        let second = s.selection.clone();
        peer.port += 1;
        assert!(s.observe(peer, net, t + Duration::from_secs(3)));
        assert_ne!(s.selection, second);
    }
}
