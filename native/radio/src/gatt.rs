use super::*;
use anyhow::{bail, ensure, Context};
use serde_json::json;
use std::{
    collections::HashMap,
    io::{self, Read, Write},
    sync::{
        atomic::{AtomicU64, Ordering},
        Weak,
    },
    time::Instant,
};
use windows::{
    core::IInspectable,
    Devices::Bluetooth::{GenericAttributeProfile::*, *},
    Foundation::TypedEventHandler,
};

struct Client {
    device: BluetoothLEDevice,
    service: GattDeviceService,
    session: Option<GattSession>,
    write: GattCharacteristic,
    notify: GattCharacteristic,
    on_value: i64,
    on_status: i64,
}
impl Drop for Client {
    fn drop(&mut self) {
        let _ = self.notify.RemoveValueChanged(self.on_value);
        let _ = self.device.RemoveConnectionStatusChanged(self.on_status);
        if let Some(s) = self.session.take() {
            let _ = s.SetMaintainConnection(false);
            let _ = s.Close();
        }
        let _ = self.service.Close();
        let _ = self.device.Close();
    }
}

enum Writer {
    #[cfg(test)]
    Test,
    Client(Client),
    Server(GattLocalCharacteristic, Arc<()>),
}

pub struct GattStream {
    pub addr: String,
    pub mtu: usize,
    pub id: String,
    pub is_server: bool,
    writer: Writer,
    rx: Receiver<Vec<u8>>,
    pending: Vec<u8>,
    offset: usize,
    timeout: Mutex<Option<Duration>>,
}
impl GattStream {
    pub fn set_read_timeout(&self, timeout: Option<Duration>) -> io::Result<()> {
        *self.timeout.lock().unwrap() = timeout;
        Ok(())
    }
    fn transmit(&self, p: &[u8]) -> Result<()> {
        let max = |mtu: u16| usize::from(mtu.max(23)) - 3;
        match &self.writer {
            #[cfg(test)]
            Writer::Test => {}
            Writer::Client(c) => {
                let mtu = c
                    .session
                    .as_ref()
                    .and_then(|s| s.MaxPduSize().ok())
                    .unwrap_or(23);
                let flags = c.write.CharacteristicProperties()?;
                let opt = if !flags.contains(GattCharacteristicProperties::Write)
                    && flags.contains(GattCharacteristicProperties::WriteWithoutResponse)
                {
                    GattWriteOption::WriteWithoutResponse
                } else {
                    GattWriteOption::WriteWithResponse
                };
                for chunk in p.chunks(max(mtu)) {
                    let r = wait(
                        c.write
                            .WriteValueWithResultAndOptionAsync(&buf(chunk)?, opt)?,
                        10_000,
                    )?;
                    ensure!(
                        r.Status()? == GattCommunicationStatus::Success,
                        "GATT write failed: {:?}",
                        r.Status()?
                    );
                }
            }
            Writer::Server(ch, _lifetime) => {
                // Never leak a transfer to another subscriber if the peer disconnected.
                for client in ch.SubscribedClients()? {
                    let s = client.Session()?;
                    if s.DeviceId()?.Id()? != self.id.as_str() {
                        continue;
                    }
                    for chunk in p.chunks(max(s.MaxPduSize()?)) {
                        let r = wait(
                            ch.NotifyValueForSubscribedClientAsync(&buf(chunk)?, &client)?,
                            5000,
                        )?;
                        ensure!(
                            r.Status()? == GattCommunicationStatus::Success,
                            "GATT notify failed: {:?}",
                            r.Status()?
                        );
                    }
                    return Ok(());
                }
                bail!("no subscribed GATT client");
            }
        }
        Ok(())
    }
}
impl Read for GattStream {
    fn read(&mut self, out: &mut [u8]) -> io::Result<usize> {
        if out.is_empty() {
            return Ok(0);
        }
        if self.pending.len() == self.offset {
            let item = match *self.timeout.lock().unwrap() {
                None => self.rx.recv().ok(),
                Some(t) => match self.rx.recv_timeout(t) {
                    Ok(v) => Some(v),
                    Err(mpsc::RecvTimeoutError::Disconnected) => None,
                    Err(_) => return Err(io::ErrorKind::TimedOut.into()),
                },
            };
            let Some(data) = item else { return Ok(0) };
            self.pending = data;
            self.offset = 0;
        }
        let n = out.len().min(self.pending.len() - self.offset);
        out[..n].copy_from_slice(&self.pending[self.offset..self.offset + n]);
        self.offset += n;
        Ok(n)
    }
}
impl Write for GattStream {
    fn write(&mut self, p: &[u8]) -> io::Result<usize> {
        if p.is_empty() {
            return Ok(0);
        }
        self.transmit(p).map_err(io::Error::other)?;
        Ok(p.len())
    }
    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn remaining(end: Instant) -> Result<u64> {
    let left = end.saturating_duration_since(Instant::now()).as_millis() as u64;
    ensure!(left > 0, "GATT connect timeout");
    Ok(left)
}
fn service(
    device: &BluetoothLEDevice,
    end: Instant,
) -> Result<(GattDeviceService, GattCharacteristic, GattCharacteristic)> {
    let cache = BluetoothCacheMode::Uncached;
    let mut res = wait(
        device.GetGattServicesForUuidWithCacheModeAsync(uuid(0xfe35), cache)?,
        remaining(end)?,
    )?;
    if res.Status()? != GattCommunicationStatus::Success || res.Services()?.Size()? == 0 {
        res = wait(
            device.GetGattServicesWithCacheModeAsync(cache)?,
            remaining(end)?,
        )?;
    }
    ensure!(
        res.Status()? == GattCommunicationStatus::Success,
        "GetGattServices status={:?}",
        res.Status()?
    );
    for svc in res.Services()? {
        if svc.Uuid()? == uuid(0xfe35) {
            let r = wait(
                svc.GetCharacteristicsWithCacheModeAsync(cache)?,
                remaining(end)?,
            )?;
            if r.Status()? == GattCommunicationStatus::Success {
                let (mut w, mut n) = (None, None);
                for ch in r.Characteristics()? {
                    let id = ch.Uuid()?;
                    if id == uuid(0x2a00) {
                        w = Some(ch)
                    } else if id == uuid(0x2a01) {
                        n = Some(ch)
                    }
                }
                if let (Some(w), Some(n)) = (w, n) {
                    return Ok((svc, w, n));
                }
            }
        }
        let _ = svc.Close();
    }
    bail!("FE35 service with 2A00/2A01 not found")
}
fn bluetooth_address(addr: &str) -> Result<u64> {
    let hex = addr.trim().replace([':', '-'], "");
    ensure!(
        hex.len() == 12 && hex.bytes().all(|b| b.is_ascii_hexdigit()),
        "invalid Bluetooth address"
    );
    let num = u64::from_str_radix(&hex, 16)?;
    ensure!(num != 0, "invalid Bluetooth address");
    Ok(num)
}
pub(crate) fn connect(addr: &str, ty: &str, timeout_ms: u32) -> Result<GattStream> {
    let num = bluetooth_address(addr)?;
    let end = Instant::now() + Duration::from_millis(timeout_ms as u64);
    use BluetoothAddressType as A;
    let types = match ty.to_ascii_lowercase().as_str() {
        "public" => [A::Public, A::Random, A::Unspecified],
        "unspecified" => [A::Unspecified, A::Random, A::Public],
        _ => [A::Random, A::Public, A::Unspecified],
    };
    let mut last = anyhow::anyhow!("No Bluetooth device");
    for ty in types {
        let d = match wait(
            BluetoothLEDevice::FromBluetoothAddressWithBluetoothAddressTypeAsync(num, ty)?,
            remaining(end)?,
        ) {
            Ok(d) => d,
            Err(e) => {
                last = e;
                continue;
            }
        };
        let (svc, write, notify) = match service(&d, end) {
            Ok(v) => v,
            Err(e) => {
                last = e;
                let _ = d.Close();
                continue;
            }
        };
        let session = (|| -> Result<_> {
            let s = wait(
                GattSession::FromDeviceIdAsync(&d.BluetoothDeviceId()?)?,
                5000.min(remaining(end)?),
            )?;
            let _ = s.SetMaintainConnection(true);
            Ok(s)
        })()
        .ok();
        let mtu = session
            .as_ref()
            .and_then(|s| s.MaxPduSize().ok())
            .unwrap_or(23)
            .max(23) as usize;
        // A stalled parser must not hold up a WinRT callback or allow an
        // unbounded receive queue. An overflow terminates this byte stream.
        let (tx, rx) = mpsc::sync_channel(256);
        let input = Arc::new(Mutex::new(Some(tx)));
        let sink = input.clone();
        let on_value = notify.ValueChanged(&TypedEventHandler::<
            GattCharacteristic,
            GattValueChangedEventArgs,
        >::new(move |_, args| {
            if let Some(e) = args.as_ref() {
                let v = bytes(e.CharacteristicValue()?)?;
                if !v.is_empty() {
                    let mut guard = sink.lock().unwrap();
                    if guard.as_ref().is_some_and(|tx| tx.try_send(v).is_err()) {
                        guard.take();
                    }
                }
            }
            Ok(())
        }))?;
        let on_status = d.ConnectionStatusChanged(&TypedEventHandler::<
            BluetoothLEDevice,
            IInspectable,
        >::new(move |d, _| {
            if d.as_ref().is_some_and(|d| {
                d.ConnectionStatus().ok() == Some(BluetoothConnectionStatus::Disconnected)
            }) {
                input.lock().unwrap().take();
            }
            Ok(())
        }))?;
        let c = Client {
            device: d,
            service: svc,
            write,
            notify,
            session,
            on_value,
            on_status,
        };
        let status = wait(
            c.notify
                .WriteClientCharacteristicConfigurationDescriptorAsync(
                    GattClientCharacteristicConfigurationDescriptorValue::Notify,
                )?,
            remaining(end)?,
        )?;
        ensure!(
            status == GattCommunicationStatus::Success,
            "Subscribe 2A01 failed: {status:?}"
        );
        static NEXT: AtomicU64 = AtomicU64::new(1);
        return Ok(GattStream {
            addr: mac(num),
            id: format!("gc{}", NEXT.fetch_add(1, Ordering::Relaxed)),
            is_server: false,
            mtu,
            writer: Writer::Client(c),
            rx,
            pending: vec![],
            offset: 0,
            timeout: Mutex::new(None),
        });
    }
    Err(last).context("GATT connect failed")
}

pub(crate) struct Server {
    pub provider: GattServiceProvider,
    _channels: Vec<GattLocalCharacteristic>,
    _links: Vec<Arc<Link>>,
    streams: Arc<Mutex<HashMap<String, Input>>>,
}
struct Input {
    channel: u16,
    live: Weak<()>,
    sender: mpsc::SyncSender<Vec<u8>>,
}
struct Link {
    event: Sender<Event>,
    notify: GattLocalCharacteristic,
    channel: u16,
    streams: Arc<Mutex<HashMap<String, Input>>>,
    adv: Weak<Mutex<advert::Advertising>>,
}
impl Link {
    fn changed(&self, ms: u64) {
        let adv = self.adv.clone();
        std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(ms));
            if let Some(adv) = adv.upgrade() {
                let _ = adv.lock().unwrap().rearm();
            }
        });
    }
    fn open(&self, s: GattSession, data: Option<Vec<u8>>) -> windows::core::Result<String> {
        let id = s.DeviceId()?.Id()?.to_string();
        let mtu = s.MaxPduSize()?.max(23) as usize;
        let mut streams = self.streams.lock().unwrap();
        // A single peer may subscribe to both 2A01 and 2A03. Opening two
        // concurrent CCMP sessions would invalidate the first handshake.
        // Weak ownership also lets a retry reuse a still-subscribed peer.
        streams.retain(|_, stream| stream.live.strong_count() != 0);
        let input = streams.entry(id.clone()).or_insert_with(|| {
            let (tx, rx) = mpsc::sync_channel(256);
            let token = Arc::new(());
            let live = Arc::downgrade(&token);
            let stream = GattStream {
                id: id.clone(),
                addr: String::new(),
                mtu,
                is_server: true,
                writer: Writer::Server(self.notify.clone(), token),
                rx,
                pending: vec![],
                offset: 0,
                timeout: Mutex::new(None),
            };
            let _ = self.event.send(Event::Incoming(stream));
            self.changed(400);
            Input {
                channel: self.channel,
                live,
                sender: tx,
            }
        });
        if let Some(payload) = data.filter(|v| !v.is_empty()) {
            if input.sender.try_send(payload).is_err() {
                streams.remove(&id);
            }
        }
        Ok(id)
    }
}

impl Server {
    pub fn new(tx: &Sender<Event>, adv: &Arc<Mutex<advert::Advertising>>) -> Result<Self> {
        let r = wait(GattServiceProvider::CreateAsync(uuid(0xfe35))?, 5000)?;
        ensure!(
            r.Error()? == BluetoothError::Success,
            "FE35 service creation: {}",
            bt_error(r.Error()?.0)
        );
        let provider = r.ServiceProvider()?;
        let tx1 = tx.clone();
        provider.AdvertisementStatusChanged(&TypedEventHandler::<
            GattServiceProvider,
            GattServiceProviderAdvertisementStatusChangedEventArgs,
        >::new(move |_, args| {
            if let Some(e) = args.as_ref() {
                let _ = tx1.send(Event::Status(json!({
                    "gatt_status":gatt_state(e.Status()?),
                    "gatt_error":bt_error(e.Error()?.0)
                })));
            }
            Ok(())
        }))?;
        let mut s = Self {
            provider,
            _channels: Vec::new(),
            _links: Vec::new(),
            streams: Default::default(),
        };
        s.pair(0x2a00, tx, adv)?;
        let _ = s.pair(0x2a02, tx, adv);
        Ok(s)
    }
    fn pair(
        &mut self,
        base: u16,
        tx: &Sender<Event>,
        adv: &Arc<Mutex<advert::Advertising>>,
    ) -> Result<()> {
        use GattCharacteristicProperties as P;
        let make = |id, flags| -> Result<GattLocalCharacteristic> {
            let params = GattLocalCharacteristicParameters::new()?;
            params.SetCharacteristicProperties(P::Read | P::Write | flags)?;
            params.SetReadProtectionLevel(GattProtectionLevel::Plain)?;
            params.SetWriteProtectionLevel(GattProtectionLevel::Plain)?;
            let r = wait(
                self.provider
                    .Service()?
                    .CreateCharacteristicAsync(uuid(id), &params)?,
                5000,
            )?;
            ensure!(
                r.Error()? == BluetoothError::Success,
                "CreateCharacteristic {id:x}: {}",
                bt_error(r.Error()?.0)
            );
            Ok(r.Characteristic()?)
        };
        let write = make(base, P::WriteWithoutResponse)?;
        let notify = make(base + 1, P::Notify | P::Indicate)?;
        let link = Arc::new(Link {
            event: tx.clone(),
            notify: notify.clone(),
            channel: base + 1,
            streams: self.streams.clone(),
            adv: Arc::downgrade(adv),
        });
        let weak = Arc::downgrade(&link);
        write.WriteRequested(&TypedEventHandler::<
            GattLocalCharacteristic,
            GattWriteRequestedEventArgs,
        >::new(move |_, e| {
            let (Some(args), Some(link)) = (e.as_ref(), weak.upgrade()) else {
                return Ok(());
            };
            let def = args.GetDeferral()?;
            let result = (|| -> Result<()> {
                let req = wait(args.GetRequestAsync()?, 3000)?;
                let payload = bytes(req.Value()?)?;
                if req.Option()? == GattWriteOption::WriteWithResponse {
                    req.Respond()?;
                }
                link.open(args.Session()?, Some(payload))?;
                Ok(())
            })();
            if let Err(error) = result {
                let _ = link.event.send(Event::Status(
                    json!({"log":format!("GATT WriteRequested: {error:#}")}),
                ));
            }
            def.Complete()
        }))?;
        notify.ReadRequested(&TypedEventHandler::<
            GattLocalCharacteristic,
            GattReadRequestedEventArgs,
        >::new(move |_, e| {
            if let Some(e) = e.as_ref() {
                let def = e.GetDeferral()?;
                let _ = (|| -> Result<()> {
                    wait(e.GetRequestAsync()?, 2000)?.RespondWithValue(&buf(&[])?)?;
                    Ok(())
                })();
                def.Complete()?;
            }
            Ok(())
        }))?;
        let weak = Arc::downgrade(&link);
        notify.SubscribedClientsChanged(&TypedEventHandler::<
            GattLocalCharacteristic,
            IInspectable,
        >::new(move |ch, _| {
            if let (Some(ch), Some(link)) = (ch.as_ref(), weak.upgrade()) {
                let mut seen = vec![];
                for c in ch.SubscribedClients()? {
                    seen.push(link.open(c.Session()?, None)?);
                }
                let mut streams = link.streams.lock().unwrap();
                let old = streams.len();
                streams.retain(|id, stream| stream.channel != link.channel || seen.contains(id));
                if streams.len() != old {
                    link.changed(200);
                }
            }
            Ok(())
        }))?;
        self._channels.extend([write, notify]);
        self._links.push(link);
        Ok(())
    }
}
pub fn gatt_state(s: GattServiceProviderAdvertisementStatus) -> &'static str {
    [
        "Created",
        "Stopped",
        "Started",
        "Aborted",
        "StartedWithoutAllAdvertisementData",
    ]
    .get(s.0 as usize)
    .copied()
    .unwrap_or("Unknown")
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn fragmented_gatt_timeout_and_disconnect() {
        let (tx, rx) = mpsc::channel();
        let mut stream = GattStream {
            writer: Writer::Test,
            id: String::new(),
            addr: String::new(),
            is_server: true,
            mtu: 23,
            rx,
            pending: vec![],
            offset: 0,
            timeout: Mutex::new(None),
        };
        stream
            .set_read_timeout(Some(Duration::from_millis(5)))
            .unwrap();
        let mut scratch = [0u8; 4];
        assert_eq!(
            stream.read(&mut scratch).unwrap_err().kind(),
            io::ErrorKind::TimedOut
        );
        tx.send(vec![1, 2, 3]).unwrap();
        tx.send(vec![4, 5]).unwrap();
        drop(tx);
        stream.read_exact(&mut scratch).unwrap();
        assert_eq!(scratch, [1, 2, 3, 4]);
        assert_eq!(stream.read(&mut scratch).unwrap(), 1);
        assert_eq!(scratch[0], 5);
        assert_eq!(stream.read(&mut scratch).unwrap(), 0);
    }
    #[test]
    fn ble_ids() {
        assert_eq!(
            uuid(0xfe35),
            GUID::from_u128(0x0000fe35_0000_1000_8000_00805f9b34fb)
        );
        assert_eq!(mac(0x123456789abc), "12:34:56:78:9A:BC");
        assert_eq!(
            bluetooth_address(" 12-34-56-78-9a-bc ").unwrap(),
            0x123456789abc
        );
        assert!(bluetooth_address("00:00:00:00:00:00").is_err());
        assert!(bluetooth_address("1").is_err());
        fn verify_send<T: Send>() {}
        fn verify_sync<T: Sync>() {}
        verify_send::<GattStream>();
        verify_send::<Bridge>();
        verify_sync::<Bridge>();
    }
}
