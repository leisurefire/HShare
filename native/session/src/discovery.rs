// SPDX-License-Identifier: GPL-3.0-only
//! Policy is kept independent of WinRT so all fallback paths can be
//! exercised without turning on any hardware.
use crate::text;
use serde_json::Value;

#[derive(Clone, Copy)]
pub struct Ui(pub bool);
impl Ui {
    pub fn t<'a>(self, zh: &'a str, en: &'a str) -> &'a str {
        if self.0 {
            en
        } else {
            zh
        }
    }
}

const OEM: [(&str, &str, &str); 5] = [
    ("intel-ioctl", "Intel", "intel_ioctl_available"),
    ("realtek-ioctl", "Realtek", "realtek_ioctl_available"),
    ("qualcomm-hci", "Qualcomm", "qualcomm_hci_available"),
    ("mediatek-ioctl", "MediaTek", "mediatek_ioctl_available"),
    ("realtek-dll", "Realtek", "realtek_dll_available"),
];

pub fn native(id: &str) -> bool {
    OEM[..4].iter().any(|&(k, _, _)| k == id)
}

fn available(radio: &Value, vendor: &str, key: &str) -> bool {
    let actual = text(radio, "radio_vendor");
    radio[key] == true && (actual == vendor || actual.is_empty() && key != "realtek_dll_available")
}

pub fn driver_matches(choice: &str, radio: &Value) -> bool {
    OEM.iter().any(|&(id, vendor, key)| {
        (choice == "auto" || choice == id) && available(radio, vendor, key)
    })
}

pub fn normalize(mut radio: Value) -> Value {
    for (_, vendor, key) in OEM {
        let name = if key == "realtek_dll_available" {
            "realtek_available"
        } else {
            key
        };
        radio[name] = available(&radio, vendor, key).into();
    }
    if radio["wifi_freq"].as_u64().unwrap_or_default() == 0 {
        radio["wifi_freq"] = 5180.into();
    }
    radio
}

pub fn slots(status: &Value, backend: &str) -> usize {
    let key = format!("{}_slots", backend.split('-').next().unwrap_or_default());
    status[key].as_array().map_or(0, Vec::len)
}

pub fn validate(ui: Ui, backend: &str, profile: &str, status: &Value) -> Result<(), String> {
    let gatt = text(status, "gatt_status");
    let err = text(status, "gatt_error");
    if status["backend_used"] != backend {
        return Err(format!("{} {backend}", ui.t("未能启用", "Cannot enable")));
    }
    if !err.is_empty() {
        return Err(format!("GATT: {err}"));
    }
    let registered =
        backend != "winrt" && status["gatt_discoverable"] == false && gatt == "Registered";
    if !registered && !matches!(gatt, "Started" | "StartedWithoutAllAdvertisementData") {
        return Err(format!(
            "{} ({gatt})",
            ui.t("GATT 未就绪", "GATT not ready")
        ));
    }
    if backend == "winrt" {
        let single = text(status, "single_status");
        if !single.starts_with("Started(") {
            return Err(format!(
                "{} ({single})",
                ui.t("标准广播未就绪", "Standard advertising not ready")
            ));
        }
    } else if slots(status, backend) == 0 {
        return Err(ui
            .t(
                "驱动未启动任何广播通道",
                "The driver started no advertising channels.",
            )
            .into());
    }
    if profile == "compat" && gatt == "StartedWithoutAllAdvertisementData" {
        return Err(ui
            .t(
                "系统未能放入完整设备名",
                "Windows could not fit the full device name.",
            )
            .into());
    }
    Ok(())
}

pub fn ready(r: &Value) -> bool {
    let backend = text(r, "backend_used");
    if backend.is_empty() || r["stop_unconfirmed"] == true || !text(r, "gatt_error").is_empty() {
        return false;
    }
    let gatt = text(r, "gatt_status");
    if backend == "winrt" {
        matches!(gatt, "Started" | "StartedWithoutAllAdvertisementData")
            && text(r, "publish_status").starts_with("Started(")
    } else {
        matches!(
            gatt,
            "Registered" | "Started" | "StartedWithoutAllAdvertisementData"
        ) && r["slots"].as_u64().unwrap_or_default() > 0
    }
}

// Manual changes must either activate the selected profile or report failure.
// Startup and "auto" may choose another backend.
pub fn apply(
    ui: Ui,
    choice: &str,
    radio: &Value,
    conflict: bool,
    mut start: impl FnMut(&str, &str) -> Result<Value, String>,
) -> (String, Result<(), String>) {
    let requested = match choice {
        "auto" => return run(ui, choice, radio, conflict, start),
        "winrt" => ("winrt", "single-legacy"),
        "winrt-compat" => ("winrt", "compat"),
        "winrt-compact" => ("winrt", "compact"),
        id if !conflict
            && OEM
                .iter()
                .any(|&(k, vendor, key)| k == id && available(radio, vendor, key)) =>
        {
            (id, "single-legacy")
        }
        _ => {
            return (
                String::new(),
                Err(ui
                    .t(
                        "当前适配器无法启用此广播方式",
                        "Advertising mode unavailable on this adapter.",
                    )
                    .into()),
            )
        }
    };
    let mut attempt = |backend: &str, mode: &str| {
        start(backend, mode).and_then(|s| validate(ui, backend, mode, &s))
    };
    let Err(error) = attempt(requested.0, requested.1) else {
        return (String::new(), Ok(()));
    };
    let mut note = error;
    if ready(radio) {
        let backend = text(radio, "backend_used");
        if !conflict || backend == "winrt" {
            match attempt(backend, text(radio, "adv_mode")) {
                Ok(()) => note.push_str(ui.t(
                    "。已恢复原广播方式。",
                    ". Restored previous advertising mode.",
                )),
                Err(reason) => note.push_str(&format!(
                    " · {} {reason}",
                    ui.t("原广播也未能恢复", "Could not restore advertising")
                )),
            }
        }
    }
    (note.clone(), Err(note))
}

// Never fall back from a driver to an uncorrelated WinRT advertisement. Only "auto"
// authorizes trying another available OEM backend on the same radio.
pub fn run(
    ui: Ui,
    choice: &str,
    radio: &Value,
    conflict: bool,
    mut start: impl FnMut(&str, &str) -> Result<Value, String>,
) -> (String, Result<(), String>) {
    let mut order = vec![];
    let mut notes = vec![];
    match choice {
        "winrt" => order.push(("winrt", "single-legacy")),
        "winrt-compact" => order.extend([("winrt", "compact"), ("winrt", "single-legacy")]),
        _ => {
            if !matches!(choice, "winrt-compat" | "") {
                if choice != "auto" && !OEM.iter().any(|&(key, _, _)| choice == key) {
                    return (
                        String::new(),
                        Err(ui.t("未知的发现模式", "Unknown discovery mode").into()),
                    );
                }
                for (id, vendor, key) in OEM {
                    if !conflict
                        && (choice == "auto" || choice == id)
                        && available(radio, vendor, key)
                    {
                        order.push((id, "single-legacy"));
                    }
                }
                if conflict {
                    notes.push(
                        ui.t(
                            "其他分享服务正在运行，跳过增强模式",
                            "Other sharing services are running. Skipping enhanced mode.",
                        )
                        .to_owned(),
                    );
                } else if order.is_empty() && choice != "auto" {
                    notes.push(
                        ui.t(
                            "当前蓝牙设备无法使用已保存的增强模式",
                            "The saved mode is unavailable on this adapter.",
                        )
                        .to_owned(),
                    );
                }
            }
            if matches!(choice, "winrt-compat" | "") {
                order.extend([("winrt", "compat"), ("winrt", "single-legacy")]);
            } else if order.is_empty() {
                let reason = notes
                    .first()
                    .map(String::as_str)
                    .unwrap_or_else(|| {
                        ui.t(
                            "没有匹配的蓝牙增强接口，可改用同 WLAN 分享文件。",
                            "No matching Bluetooth driver. Use Same WLAN to share files.",
                        )
                    })
                    .to_owned();
                return (reason.clone(), Err(reason));
            }
        }
    }
    let mut first = None;
    for (backend, mode) in order {
        let attempt = start(backend, mode).and_then(|status| validate(ui, backend, mode, &status));
        match attempt {
            Ok(()) => {
                return (notes.join(ui.t("。", ". ")), Ok(()));
            }
            Err(err) => {
                notes.push(format!("{backend}/{mode} · {err}"));
                first.get_or_insert(err);
            }
        }
    }
    (
        notes.join(ui.t("。", ". ")),
        Err(format!(
            "{}{}",
            ui.t("未能启动发现广播，", "Could not start advertising: "),
            first.unwrap_or_default()
        )),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn plugin_matrix() {
        let intel = json!({"radio_vendor":"Intel","intel_ioctl_available":true,"realtek_dll_available":true});
        let rtk = json!({"radio_vendor":"Realtek","intel_ioctl_available":true,"realtek_ioctl_available":true,"realtek_dll_available":true});
        let qcom = json!({"radio_vendor":"Qualcomm","qualcomm_hci_available":true});
        let mtk = json!({"radio_vendor":"MediaTek","mediatek_ioctl_available":true});
        let unknown = json!({"realtek_dll_available":true});
        for (choice, radio, conflict, fail, want) in [
            ("auto", &intel, false, "", "intel-ioctl"),
            ("auto", &rtk, false, "", "realtek-ioctl"),
            (
                "auto",
                &rtk,
                false,
                "realtek-ioctl",
                "realtek-ioctl realtek-dll",
            ),
            ("auto", &qcom, false, "", "qualcomm-hci"),
            ("auto", &mtk, false, "", "mediatek-ioctl"),
            ("winrt-compat", &intel, false, "", "compat"),
            ("winrt-compact", &intel, false, "", "compact"),
            ("auto", &intel, true, "", ""),
            ("intel-ioctl", &rtk, false, "", ""),
            ("realtek-dll", &intel, false, "", ""),
            ("auto", &unknown, false, "", ""),
            ("auto", &intel, false, "slots", "intel-ioctl"),
            ("realtek-dll", &rtk, false, "realtek-dll", "realtek-dll"),
            (
                "winrt-compat",
                &intel,
                false,
                "partial",
                "compat single-legacy",
            ),
            (
                "winrt-compat",
                &intel,
                false,
                "publisher",
                "compat single-legacy",
            ),
            ("auto", &intel, false, "all", "intel-ioctl"),
            ("invalid", &intel, false, "invalid", ""),
        ] {
            let mut calls = vec![];
            let (note, res) = run(Ui(false), choice, radio, conflict, |backend, mode| {
                let label = if backend == "winrt" { mode } else { backend };
                calls.push(label.to_owned());
                if label == fail || fail == "all" {
                    return Err("unavailable".into());
                }
                let mut status = json!({"backend_used":backend,"gatt_status":"Started","single_status":"Started(Success)"});
                if fail == "partial" && mode == "compat" {
                    status["gatt_status"] = "StartedWithoutAllAdvertisementData".into();
                }
                if fail == "publisher" {
                    status["single_status"] = "Aborted(ResourceInUse)".into();
                }
                if fail != "slots" && backend != "winrt" {
                    status[format!("{}_slots", backend.split('-').next().unwrap())] = json!(["ok"]);
                }
                Ok(status)
            });
            assert_eq!(calls.join(" "), want);
            assert_eq!(
                res.is_err(),
                want.is_empty()
                    || matches!(
                        fail,
                        "all" | "invalid" | "publisher" | "slots" | "realtek-dll"
                    )
            );
            assert!(calls.len() <= 1 || !note.is_empty());
        }
    }
    #[test]
    fn explicit_abort_restores_active_mode_and_does_not_claim_success() {
        let radio = json!({"backend_used":"intel-ioctl","adv_mode":"single-legacy","slots":2,"gatt_status":"Registered"});
        let mut calls = Vec::new();
        let (note, result) = apply(Ui(true), "winrt-compat", &radio, false, |backend, mode| {
            calls.push((backend.to_string(), mode.to_string()));
            if backend == "winrt" {
                return Err("GATT Aborted (ResourceInUse)".into());
            }
            Ok(
                json!({"backend_used":backend,"gatt_discoverable":false,"gatt_status":"Registered","intel_slots":[1,2]}),
            )
        });
        assert!(result.is_err());
        assert!(note.contains("ResourceInUse") && note.contains("Restored"));
        assert_eq!(calls.len(), 2);
        assert_eq!(calls[1].0, "intel-ioctl");
        assert!(!ready(
            &json!({"backend_used":"winrt","gatt_status":"Aborted","publish_status":"Started(Success)"})
        ));
        assert!(!ready(
            &json!({"backend_used":"winrt","gatt_status":"Started","publish_status":"Stopped(Success)"})
        ));
        assert!(
            apply(Ui(false), "invalid", &radio, false, |_, _| unreachable!())
                .1
                .is_err()
        );
    }
    #[test]
    fn oem_without_gatt_is_rejected() {
        let mut r = json!({"backend_used":"intel-ioctl","intel_slots":["a"]});
        let test = |value: &Value| validate(Ui(true), "intel-ioctl", "single-legacy", value);
        assert!(test(&r).is_err());
        r["gatt_status"] = "Registered".into();
        assert!(test(&r).is_err());
        r["gatt_discoverable"] = false.into();
        assert!(test(&r).is_ok());
    }
}
