use crate::{tr, Result};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    io::{self, Write},
    path::{Path, PathBuf},
};

pub const ALLOW: &str = "always-allow-receive";
pub const FOCUS: &str = "focus-during-fullscreen";
pub const HIDDEN: &str = "hidden";
pub const MODES: &[&str] = &[
    "auto",
    "intel-ioctl",
    "realtek-ioctl",
    "qualcomm-hci",
    "mediatek-ioctl",
    "realtek-dll",
];
pub fn saved_mode(saved: &str) -> &'static str {
    MODES
        .iter()
        .copied()
        .find(|&m| m == saved.trim())
        .unwrap_or("auto")
}

#[derive(Clone, Deserialize, Serialize, Debug, PartialEq)]
#[serde(rename_all = "PascalCase")]
pub struct Profile {
    #[serde(default)]
    pub alias: String,
    #[serde(default)]
    pub share_nickname: String,
    pub device: String,
    pub folder: PathBuf,
}
impl Profile {
    pub fn validate(&self) -> Result<()> {
        if self.device.trim().is_empty() {
            return Err(tr("请输入设备名称", "Enter a device name.").into());
        }
        for name in [&self.device, &self.alias, &self.share_nickname] {
            if name.chars().count() > 40 || name.chars().any(char::is_control) {
                return Err(tr(
                    "昵称和设备名称限 40 个字符，不能包含控制字符",
                    "Names must be 40 characters or fewer and cannot include control characters.",
                )
                .into());
            }
        }
        let path = self.folder.to_string_lossy();
        if !self.folder.is_absolute()
            || path.replace('\\', "/").starts_with("//")
            || path.contains('\0')
        {
            return Err(tr(
                "请使用本机文件夹的完整路径",
                "Enter a full path to a local folder.",
            )
            .into());
        }
        Ok(())
    }
    pub fn nickname(&self) -> &str {
        if self.share_nickname.is_empty() {
            &self.device
        } else {
            &self.share_nickname
        }
    }
    pub fn load(dir: &Path, default: Profile) -> (Self, &'static str) {
        let bytes = match fs::read(dir.join("profile.json")) {
            Ok(b) => b,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return (default, ""),
            _ => vec![],
        };
        if let Ok(p) = serde_json::from_slice::<Self>(&bytes) {
            if p.validate().is_ok() {
                return (p, "");
            }
        }
        (
            default,
            tr(
                "无法读取本机资料，已使用默认设置，请核对接收目录",
                "Could not load your profile. Check the default inbox location.",
            ),
        )
    }
    pub fn save(&self, dir: &Path) -> Result<()> {
        self.validate()?;
        fs::create_dir_all(&self.folder).map_err(|e| e.to_string())?;
        tempfile::NamedTempFile::new_in(&self.folder)
            .and_then(|t| t.close())
            .map_err(|e| e.to_string())?;
        let bytes = serde_json::to_vec(&self).map_err(|e| e.to_string())?;
        atomic(dir, "profile.json", &bytes)
    }
}
pub fn atomic(dir: &Path, name: &str, bytes: &[u8]) -> Result<()> {
    fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    let mut tmp = tempfile::NamedTempFile::new_in(dir).map_err(|e| e.to_string())?;
    tmp.write_all(bytes)
        .and_then(|()| tmp.as_file().sync_all())
        .map_err(|e| e.to_string())?;
    tmp.persist(dir.join(name)).map_err(|e| e.to_string())?;
    Ok(())
}
pub fn enabled(dir: &Path, key: &str) -> bool {
    fs::symlink_metadata(dir.join(key)).is_ok_and(|m| m.is_file())
}
pub fn marker(dir: &Path, key: &str, value: bool) -> Result<()> {
    if value {
        fs::create_dir_all(dir).map_err(|e| e.to_string())?;
        if !enabled(dir, key) {
            fs::File::create_new(dir.join(key)).map_err(|e| e.to_string())?;
        }
    } else if let Err(e) = fs::remove_file(dir.join(key)) {
        if e.kind() != io::ErrorKind::NotFound {
            return Err(e.to_string());
        }
    }
    Ok(())
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn saved_mode_only_selects_supported_drivers() {
        for legacy in ["", "winrt", "winrt-compat", "winrt-compact", "unknown"] {
            assert_eq!(saved_mode(legacy), "auto");
        }
        assert_eq!(saved_mode("intel-ioctl\r\n"), "intel-ioctl");
    }
    #[test]
    fn old_alias_is_private() {
        let old: Profile =
            serde_json::from_str(r#"{"Alias":"secret","Device":"PC","Folder":"C:\\Downloads"}"#)
                .unwrap();
        assert_eq!(old.nickname(), "PC");
        assert!(old.validate().is_ok());
        let mut invalid = old.clone();
        invalid.folder = r"\\server\share".into();
        assert!(invalid.validate().is_err());
        invalid = old;
        invalid.share_nickname = "x\nx".into();
        assert!(invalid.validate().is_err())
    }
    #[test]
    fn preferences_and_auto_accept_are_explicit() {
        let profile = tempfile::tempdir().unwrap();
        let dir = profile.path();
        assert!(!enabled(dir, ALLOW));
        marker(dir, ALLOW, true).unwrap();
        assert!(enabled(dir, ALLOW));
        marker(dir, ALLOW, false).unwrap();
        assert!(!enabled(dir, ALLOW));
        let p = Profile {
            device: "电脑".into(),
            alias: "private".into(),
            share_nickname: "分享".into(),
            folder: dir.join("inbox"),
        };
        p.save(dir).unwrap();
        assert_eq!(Profile::load(dir, p.clone()), (p, ""));
    }
}
