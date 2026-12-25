use crate::{s, shell, show, tr, Desktop};
use serde_json::Value;
use std::{
    collections::HashMap,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
};
use tauri::{AppHandle, Manager};
use windows::{
    core::{IInspectable, Interface, HSTRING},
    Data::Xml::Dom::XmlDocument,
    Foundation::TypedEventHandler,
    UI::Notifications::{
        ToastActivatedEventArgs, ToastNotification, ToastNotificationManager, ToastNotifier,
    },
};

const APP_ID: &str = "org.hshare.desktop";
struct Offer {
    active: Arc<AtomicBool>,
    toast: Option<ToastNotification>,
}
impl Offer {
    fn expire(&mut self, notifier: Option<&ToastNotifier>) {
        self.active.store(false, Ordering::Release);
        if let (Some(t), Some(n)) = (self.toast.take(), notifier) {
            let _ = n.Hide(&t);
        }
    }
}
#[derive(Default)]
pub struct Alerts {
    offers: HashMap<String, Offer>,
    notifier: Option<ToastNotifier>,
}
fn xml_name(name: &str) -> String {
    let text:String=name.chars().filter(|c|!c.is_control()&&!matches!(c,'\u{200b}'..='\u{200f}'|'\u{202a}'..='\u{202e}'|'\u{2060}'..='\u{206f}')).take(36).collect();
    let name = if text.trim().is_empty() {
        tr("附近设备", "Nearby device")
    } else {
        text.trim()
    };
    name.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
}
fn notify(
    app: &AppHandle,
    req: &Value,
    active: Arc<AtomicBool>,
    notifier: &mut Option<ToastNotifier>,
) -> windows::core::Result<ToastNotification> {
    if notifier.is_none() {
        let reg = windows_registry::CURRENT_USER
            .create(format!(r"Software\Classes\AppUserModelId\{APP_ID}"))?;
        reg.set_string("DisplayName", "HShare")?;
        *notifier = Some(ToastNotificationManager::CreateToastNotifierWithId(
            &HSTRING::from(APP_ID),
        )?);
    }
    let title = xml_name(s(req, "peer"));
    let body = if req["kind"] == "text" {
        tr("请求发送文字", "Wants to send text").to_owned()
    } else {
        format!(
            "{} · {} {}",
            tr("请求发送文件", "Wants to send files"),
            req["size"],
            tr("字节", "bytes")
        )
    };
    let warning = tr(
        "仅接收你正在等待的内容。",
        "Only accept content you expect.",
    );
    let yes = tr("接收", "Accept");
    let no = tr("拒绝", "Decline");
    let doc = XmlDocument::new()?;
    doc.LoadXml(&HSTRING::from(format!(r#"<toast launch="open"><visual><binding template="ToastGeneric"><text>HShare · {title}</text><text>{body}. {warning}</text></binding></visual><actions><action content="{yes}" arguments="accept"/><action content="{no}" arguments="reject"/></actions></toast>"#)))?;
    let toast = ToastNotification::CreateToastNotification(&doc)?;
    let weak = Arc::downgrade(&app.state::<Arc<Desktop>>());
    let id = s(req, "id").to_owned();
    let handle = app.clone();
    toast.Activated(&TypedEventHandler::<ToastNotification, IInspectable>::new(
        move |_, args| {
            let Some(d) = weak.upgrade() else {
                return Ok(());
            };
            let Some(args) = args.as_ref() else {
                return Ok(());
            };
            let action = args
                .cast::<ToastActivatedEventArgs>()?
                .Arguments()?
                .to_string();
            if !active.swap(false, Ordering::AcqRel)
                || !d.core.pending().iter().any(|p| p["id"] == id)
            {
                return Ok(());
            }
            match action.as_str() {
                "open" => show(&handle),
                "accept" | "reject" => {
                    let _ = d.core.decide(&id, action == "accept");
                }
                _ => {}
            }
            Ok(())
        },
    ))?;
    notifier.as_ref().unwrap().Show(&toast)?;
    Ok(toast)
}
impl Alerts {
    pub fn sync(&mut self, app: &AppHandle, d: &Desktop) {
        let requests = d.core.pending();
        let opened = d.opened.swap(false, Ordering::AcqRel);
        self.offers.retain(|id, offer| {
            let pending = requests.iter().any(|p| p["id"] == *id);
            if opened || !pending {
                offer.expire(self.notifier.as_ref())
            }
            pending
        });
        for req in requests {
            let id = s(&req, "id").to_owned();
            if self.offers.contains_key(&id) {
                continue;
            }
            let mut offer = Offer {
                active: Arc::new(AtomicBool::new(true)),
                toast: None,
            };
            if d.hidden.load(Ordering::Acquire)
                || (d.respect.load(Ordering::Acquire) && shell::fullscreen())
            {
                match notify(app, &req, offer.active.clone(), &mut self.notifier) {
                    Ok(toast) => offer.toast = Some(toast),
                    Err(e) => d.core.event(
                        "error",
                        serde_json::json!(format!(
                            "{}: {e}",
                            tr(
                                "系统通知不可用，请查看主窗口",
                                "Notifications unavailable. Open HShare to check requests"
                            )
                        )),
                    ),
                }
            } else {
                show(app)
            }
            self.offers.insert(id, offer);
        }
    }
}
impl Drop for Alerts {
    fn drop(&mut self) {
        for offer in self.offers.values_mut() {
            offer.expire(self.notifier.as_ref())
        }
    }
}

pub fn status(m: &Value) -> String {
    let mut label = activity(m);
    if m["AlwaysAllow"] == true {
        label.push_str(tr(" · 始终允许接收", " · Auto-accept on"));
    }
    label
}
fn activity(m: &Value) -> String {
    if m["Failure"] != "" {
        return tr("启动失败", "Startup failed").into();
    }
    if m["Ready"] != true {
        return tr("正在启动", "Starting").into();
    }
    if let Some(n) = m["Requests"].as_array().map(Vec::len).filter(|&n| n > 0) {
        return format!("{} · {n}", tr("接收请求待确认", "Pending requests"));
    }
    if m["LANFailed"] == true {
        return tr("同 WLAN · 已断开", "Same WLAN · Disconnected").into();
    }
    if let Some(t) = m["Tasks"].as_array().and_then(|tasks| {
        tasks
            .iter()
            .rev()
            .find(|t| matches!(s(t, "state"), "running" | "pending" | "accepted"))
    }) {
        let title = if t["direction"] == "recv" {
            tr("正在接收", "Receiving")
        } else {
            tr("正在发送", "Sending")
        };
        let bytes = t["bytes"].as_f64().unwrap_or(0.);
        return if bytes > 0. {
            format!(
                "{title} · {:.0}%",
                100. * t["done"].as_f64().unwrap_or(0.) / bytes
            )
        } else {
            title.into()
        };
    }
    let radio = &m["Radio"];
    if m["LANWaiting"] == true {
        tr("同 WLAN · 等待网络", "Same WLAN · Waiting for network")
    } else if m["LAN"] != "" {
        tr("同 WLAN · 可发现", "Same WLAN · Discoverable")
    } else if radio["stop_unconfirmed"] == true {
        tr(
            "广播停止未确认",
            "Could not confirm that advertising stopped",
        )
    } else if m["Invisible"] == true {
        tr("不可发现", "Hidden")
    } else if radio["scan_status"] == "Retrying" {
        tr("蓝牙扫描恢复中", "Restarting Bluetooth scan")
    } else if m["Bluetooth"] != true {
        tr("蓝牙未就绪", "Bluetooth unavailable")
    } else {
        match s(radio, "backend_used") {
            "intel-ioctl" => tr("Intel 增强 · 公开发现", "Intel enhanced · Discoverable"),
            "realtek-ioctl" => tr(
                "Realtek 驱动增强 · 公开发现",
                "Realtek driver · Discoverable",
            ),
            "realtek-dll" => tr("Realtek 组件增强 · 公开发现", "Realtek DLL · Discoverable"),
            "qualcomm-hci" => tr(
                "Qualcomm 增强 · 公开发现",
                "Qualcomm enhanced · Discoverable",
            ),
            "mediatek-ioctl" => tr(
                "MediaTek 增强 · 公开发现",
                "MediaTek enhanced · Discoverable",
            ),
            _ => tr("WLAN 直连 · 公开发现", "Wi-Fi Direct · Discoverable"),
        }
    }
    .to_owned()
}
#[cfg(test)]
mod tests {
    #[test]
    fn auto_accept_is_visible_in_all_tray_states() {
        for mut m in [
            serde_json::json!({}),
            serde_json::json!({"Ready":true,"Failure":"","LAN":"WLAN"}),
        ] {
            let label = super::status(&m);
            m["AlwaysAllow"] = serde_json::json!(true);
            assert_eq!(
                super::status(&m),
                label + super::tr(" · 始终允许接收", " · Auto-accept on")
            );
        }
    }
    #[test]
    fn untrusted_device_name() {
        assert_eq!(super::xml_name("\u{202e}<ab&c>\n"), "&lt;ab&amp;c&gt;")
    }
}
