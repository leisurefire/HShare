use super::*;
use anyhow::{bail, ensure};
use serde_json::json;
use std::{
    collections::HashSet,
    sync::atomic::{AtomicU64, Ordering},
    thread,
};
use windows::{
    core::Interface,
    Devices::{
        Bluetooth::{Advertisement::*, BluetoothAdapter, GenericAttributeProfile::*},
        Enumeration::DeviceInformation,
    },
    Foundation::{IPropertyValue, TypedEventHandler},
};

fn vendor(hardware: &str, name: &str, provider: &str) -> String {
    let hw = hardware.to_ascii_uppercase();
    let desc = format!("{name} {provider}").to_ascii_uppercase();
    if hw.starts_with(r"USB\VID_8087") || desc.contains("INTEL") {
        "Intel"
    } else if hw.starts_with(r"USB\VID_0BDA") || desc.contains("REALTEK") {
        "Realtek"
    } else if hw.starts_with(r"USB\VID_0E8D") || desc.contains("MEDIATEK") {
        "MediaTek"
    } else if desc.contains("QUALCOMM") || desc.contains("ATHEROS") {
        "Qualcomm"
    } else if desc.contains("BROADCOM") {
        "Broadcom"
    } else {
        provider
    }
    .into()
}

fn details(r: &mut Value) -> Result<()> {
    let ad = wait(BluetoothAdapter::GetDefaultAsync()?, 3000)?;
    r["bt_mac"] = mac(ad.BluetoothAddress()?).into();
    r["peripheral_supported"] = ad.IsPeripheralRoleSupported()?.into();
    r["ext_adv_supported"] = ad.IsExtendedAdvertisingSupported().unwrap_or(false).into();
    let prop = HSTRING::from("System.Devices.DeviceInstanceId");
    let props = windows_collections::IIterable::<HSTRING>::from(vec![prop.clone()]);
    let d = wait(
        DeviceInformation::CreateFromIdAsyncAdditionalProperties(&ad.DeviceId()?, &props)?,
        1500,
    )?;
    let mut name = d.Name()?.to_string();
    r["radio_name"] = name.clone().into();
    r["radio_vendor"] = vendor("", &name, "").into();
    let instance = d
        .Properties()?
        .Lookup(&prop)?
        .cast::<IPropertyValue>()?
        .GetString()?
        .to_string();
    let hw = instance.split('\\').take(2).collect::<Vec<_>>().join("\\");
    r["radio_hardware"] = hw.clone().into();
    r["radio_vendor"] = vendor(&hw, &name, "").into();
    let key = windows_registry::LOCAL_MACHINE.open(r"SYSTEM\CurrentControlSet")?;
    let driver = key
        .open(format!(r"Enum\{instance}"))?
        .get_string("Driver")?;
    let node = key.open(format!(r"Control\Class\{driver}"))?;
    name = node.get_string("DriverDesc").unwrap_or(name);
    r["radio_vendor"] = vendor(
        &hw,
        &name,
        &node.get_string("ProviderName").unwrap_or_default(),
    )
    .into();
    r["radio_driver"] = node.get_string("DriverVersion").unwrap_or_default().into();
    r["radio_name"] = name.into();
    Ok(())
}
pub(crate) fn info(dir: &str) -> Result<Value> {
    let (channel, freq) = wifi::channel();
    let (mac, ip) = wifi::p2p_adapter();
    let mut r = json!({"bt_mac":"","peripheral_supported":false,"ext_adv_supported":false,"radio_driver":"","radio_hardware":"","radio_name":"","radio_vendor":"","wifi_channel":channel,"wifi_freq":freq,"p2p_ip":ip,"p2p_mac":mac,"hostname":std::env::var("COMPUTERNAME").unwrap_or_default()});
    let _ = details(&mut r);
    oem::probe(dir, &mut r);
    Ok(r)
}
#[derive(Default)]
pub(crate) struct Advertising {
    driver: Option<oem::Driver>,
    service: Option<gatt::Server>,
    registered: bool,
    winrt_after: Option<std::time::Instant>,
    gatt_listener: Option<i64>,
    publishers: Vec<BluetoothLEAdvertisementPublisher>,
    generation: Arc<AtomicU64>,
}

impl Advertising {
    pub fn stop(&mut self, keep: bool) -> Result<()> {
        self.generation.fetch_add(1, Ordering::AcqRel);
        let mut failures = vec![];
        if let Some(driver) = self.driver.as_mut() {
            if let Err(e) = driver.stop() {
                failures.push(e.to_string())
            } else {
                if driver.is_intel() {
                    // The controller still owns the previous sets briefly after release.
                    // Starting GATT inside that window can leave it Aborted indefinitely.
                    self.winrt_after =
                        Some(std::time::Instant::now() + Duration::from_millis(2500));
                }
                self.driver = None
            }
        }
        self.publishers.retain(|p| match stop(p) {
            Ok(()) => false,
            Err(e) => {
                failures.push(e.to_string());
                true
            }
        });
        if !keep {
            if let Some(s) = &self.service {
                let provider = &s.provider;
                if self.registered {
                    if let Err(e) = provider.StopAdvertising() {
                        let state = provider.AdvertisementStatus()?;
                        if matches!(
                            state,
                            GattServiceProviderAdvertisementStatus::Aborted
                                | GattServiceProviderAdvertisementStatus::Stopped
                        ) {
                            self.registered = false;
                        } else {
                            failures.push(e.to_string());
                        }
                    } else {
                        // WinRT may keep returning Started after a successful stop.
                        // A second StopAdvertising on this handle fails with E_ILLEGAL_METHOD_CALL.
                        self.registered = false;
                    }
                }
                if !self.registered {
                    if let Some(token) = self.gatt_listener.take() {
                        let _ = provider.RemoveAdvertisementStatusChanged(token);
                    }
                }
            }
            if !self.registered {
                // A provider that aborted can keep returning Aborted across starts.
                // Drop its characteristics and handlers before registering FE35 again.
                self.service = None;
            }
        }
        ensure!(
            failures.is_empty(),
            "Cannot confirm Bluetooth advertising stopped: {}",
            failures.join("; ")
        );
        Ok(())
    }
    pub fn rearm(&mut self) -> Result<()> {
        let Some(driver) = self.driver.as_ref() else {
            bail!("driver advertising did not restart")
        };
        driver.rearm()
    }
    pub fn start(
        &mut self,
        req: &AdvStartReq,
        dir: &str,
        tx: &Sender<Event>,
        state: &Arc<Mutex<Self>>,
    ) -> Result<Value> {
        self.stop(false)?;
        let dir = if req.drivers_dir.is_empty() {
            dir
        } else {
            &req.drivers_dir
        };
        let backend = match req.backend.as_str() {
            "auto-oem" => {
                let mut adapter = info(dir)?;
                if !req.realtek_dll.is_empty() && oem::realtek_available(&req.realtek_dll, dir) {
                    adapter["realtek_dll_available"] = true.into();
                }
                oem::auto(&adapter)
            }
            "" => "winrt",
            name => name,
        };
        let enhanced = backend != "winrt";
        if !enhanced {
            if let Some(until) = self.winrt_after.take() {
                thread::sleep(until.saturating_duration_since(std::time::Instant::now()));
            }
        }
        let current = self.generation.load(Ordering::Acquire);
        let mut result = json!({"backend_used":backend,"adv_generation":current});
        if !enhanced && req.backend == "auto-oem" {
            result["fallback_reason"] = "no OEM BT multi-adv driver detected".into();
        }
        if req.gatt_server {
            if self.service.is_none() {
                self.service = Some(gatt::Server::new(tx, state)?);
            }
            let provider = &self.service.as_ref().unwrap().provider;
            let visible = req.gatt_discoverable.unwrap_or(!enhanced);
            let params = GattServiceProviderAdvertisingParameters::new()?;
            params.SetIsConnectable(true)?;
            params.SetIsDiscoverable(visible)?;
            if !enhanced && !req.gatt_service_data.is_empty() {
                params.SetServiceData(&buf(&req.gatt_service_data)?)?;
                result["gatt_svc_len"] = req.gatt_service_data.len().into();
            }
            let events = tx.clone();
            let epoch = self.generation.clone();
            let (ready, rx) = mpsc::channel();
            let handler = TypedEventHandler::<
                GattServiceProvider,
                GattServiceProviderAdvertisementStatusChangedEventArgs,
            >::new(move |_, args| {
                if let Some(e) = args
                    .as_ref()
                    .filter(|_| epoch.load(Ordering::Acquire) == current)
                {
                    let status = gatt::gatt_state(e.Status()?);
                    let error = bt_error(e.Error()?.0);
                    let _ = ready.send((status, error));
                    if visible || status == "Aborted" {
                        let _=events.send(Event::Status(json!({"adv_generation":current,"gatt_status":status,"gatt_error":error})));
                    }
                }
                Ok(())
            });
            self.gatt_listener = Some(provider.AdvertisementStatusChanged(&handler)?);
            provider.StartAdvertisingWithParameters(&params)?;
            self.registered = true;
            let mut status = gatt::gatt_state(provider.AdvertisementStatus()?);
            let mut error = "Success";
            if visible {
                let until = std::time::Instant::now() + Duration::from_millis(1500);
                // On Intel, WinRT reports Aborted(Success), then partial data,
                // then Started. Only treat the settled state as authoritative.
                while status != "Started" {
                    let wait = until.saturating_duration_since(std::time::Instant::now());
                    if wait.is_zero() {
                        break;
                    }
                    match rx.recv_timeout(wait) {
                        Ok((state, reason)) => {
                            status = state;
                            error = reason;
                        }
                        Err(_) => break,
                    }
                }
                status = gatt::gatt_state(provider.AdvertisementStatus()?);
                if !matches!(status, "Started" | "StartedWithoutAllAdvertisementData") {
                    if error == "Success" {
                        bail!("GATT {status}")
                    }
                    bail!("GATT {status} ({error})")
                }
            }
            result["gatt_status"] = if visible { status } else { "Registered" }.into();
            result["gatt_discoverable"] = visible.into();
        }
        if enhanced {
            self.driver = Some(oem::Driver::open(backend, req, dir, &mut result)?);
            let driver = self.driver.as_mut().unwrap();
            if let Err(e) = driver.start(&mut result) {
                self.stop(false)?;
                return Err(e);
            }
            return Ok(result);
        }
        let mut publish =
            |mfg: &[u8], svc: &[u8], ext: bool, ms: u64, primary: bool| -> Result<String> {
                let p = BluetoothLEAdvertisementPublisher::new()?;
                if ext {
                    p.SetUseExtendedAdvertisement(true)?;
                }
                if !mfg.is_empty() {
                    p.Advertisement()?.ManufacturerData()?.Append(
                        &BluetoothLEManufacturerData::Create(req.company(), &buf(mfg)?)?,
                    )?;
                }
                if !svc.is_empty() {
                    let data = [&req.service().to_le_bytes()[..], svc].concat();
                    p.Advertisement()?.DataSections()?.Append(
                        &BluetoothLEAdvertisementDataSection::Create(0x16, &buf(&data)?)?,
                    )?;
                }
                let events = tx.clone();
                let epoch = self.generation.clone();
                let current = epoch.load(Ordering::Acquire);
                let (tx, rx) = mpsc::channel();
                p.StatusChanged(&TypedEventHandler::<
                    BluetoothLEAdvertisementPublisher,
                    BluetoothLEAdvertisementPublisherStatusChangedEventArgs,
                >::new(move |_, e| {
                    if let Some(e) = e.as_ref() {
                        let state = e.Status()?;
                        let name = [
                            "Created", "Waiting", "Started", "Stopping", "Stopped", "Aborted",
                        ]
                        .get(state.0 as usize)
                        .copied()
                        .unwrap_or("Unknown");
                        let status = format!("{name}({})", bt_error(e.Error()?.0));
                        if primary && epoch.load(Ordering::Acquire) == current {
                            let _ = events.send(Event::Status(
                                json!({"publish_status":status,"adv_generation":current}),
                            ));
                        }
                        if matches!(
                            state,
                            BluetoothLEAdvertisementPublisherStatus::Started
                                | BluetoothLEAdvertisementPublisherStatus::Aborted
                        ) {
                            let _ = tx.send(status);
                        }
                    }
                    Ok(())
                }))?;
                p.Start()?;
                let status = rx
                    .recv_timeout(Duration::from_millis(ms))
                    .unwrap_or_else(|_| "Created".into());
                if status.starts_with("Started(") || stop(&p).is_err() {
                    self.publishers.push(p);
                }
                Ok(status)
            };
        if req.single_legacy && !req.mfg_data.is_empty() {
            let svc = if req.single_svc_data.is_empty() {
                &req.svc_data
            } else {
                &req.single_svc_data
            };
            let mut status = publish(&req.mfg_data, svc, false, 1500, true);
            if !svc.is_empty() && !status.as_ref().is_ok_and(|s| s.starts_with("Started(")) {
                status = publish(&req.mfg_data, &[], false, 1500, true);
            }
            let primary = status?;
            if primary.starts_with("Started(") && !req.compatibility.is_empty() {
                let mut active = HashSet::new();
                let mut combined = false;
                let mut supplemental = json!({});
                for item in &req.compatibility {
                    if active.contains(&item.group) || (combined && item.group == "summary") {
                        continue;
                    }
                    let status =
                        publish(&item.manufacturer, &item.service, item.extended, 700, false)
                            .unwrap_or_else(|e| format!("Unavailable({e})"));
                    if status.starts_with("Started(") {
                        active.insert(item.group.clone());
                        combined |= item.group == "correlation" && item.extended;
                    }
                    supplemental[format!(
                        "{}_{}",
                        item.group,
                        if item.extended { "ext" } else { "legacy" }
                    )] = status.into();
                }
                result["supplemental"] = supplemental;
            }
            result["single_status"] = primary.into();
        }
        if req.mfg_legacy.unwrap_or(req.dual_legacy) && !req.mfg_data.is_empty() {
            result["mfg_status"] = publish(&req.mfg_data, &[], false, 1500, false)?.into();
        }
        if req
            .svc_legacy
            .unwrap_or(req.dual_legacy && req.gatt_service_data.is_empty())
            && !req.svc_data.is_empty()
        {
            result["svc_status"] = publish(&[], &req.svc_data, false, 1500, false)?.into();
        }
        let ext = if req.ext_mfg_data.is_empty() {
            &req.mfg_data
        } else {
            &req.ext_mfg_data
        };
        if req.use_extended && (!ext.is_empty() || !req.svc_data.is_empty()) {
            result["ext_status"] = publish(ext, &req.svc_data, true, 1500, false)?.into();
        }
        if !req.sec_mfg_data.is_empty() {
            result["sec_mfg_status"] = publish(&req.sec_mfg_data, &[], false, 1500, false)?.into();
        }
        if !req.sec_svc_data.is_empty() {
            result["sec_svc_status"] = publish(&[], &req.sec_svc_data, false, 1500, false)?.into();
        }
        Ok(result)
    }
}
fn stop(p: &BluetoothLEAdvertisementPublisher) -> Result<()> {
    use BluetoothLEAdvertisementPublisherStatus as S;
    match p.Status()? {
        S::Stopped | S::Aborted | S::Created => return Ok(()),
        S::Stopping => {}
        _ => p.Stop()?,
    }
    for _ in 0..30 {
        if matches!(p.Status()?, S::Stopped | S::Aborted) {
            return Ok(());
        }
        thread::sleep(Duration::from_millis(15));
    }
    bail!("WinRT publisher status {:?}", p.Status()?)
}
impl AdvStartReq {
    pub(crate) fn company(&self) -> u16 {
        if self.mfg_company > 0 {
            self.mfg_company as u16
        } else {
            0x027d
        }
    }
    pub(crate) fn service(&self) -> u16 {
        if self.svc_uuid > 0 {
            self.svc_uuid as u16
        } else {
            0xfe35
        }
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn classify() {
        assert_eq!(vendor(r"USB\VID_8087", "Bluetooth", ""), "Intel");
        assert_eq!(vendor("", "Atheros", ""), "Qualcomm");
        assert_eq!(vendor("", "Wireless", "Realtek"), "Realtek");
    }
}
