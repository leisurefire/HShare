// SPDX-License-Identifier: GPL-3.0-only
//! Browsers strip directory components from multipart filenames. The
//! optional ordered manifest carries the relative paths, including empty
//! directories (a trailing slash). Each part is streamed to disk once.
use bytes::Bytes;
use futures_util::stream;
use std::{
    collections::HashSet,
    fs,
    io::{self, Read, Write},
    path::{Path, PathBuf},
};
use tempfile::{NamedTempFile, TempDir};

pub struct Upload {
    pub device: String,
    pub paths: Vec<PathBuf>,
    _stage: TempDir,
}
type Result<T> = std::result::Result<T, String>;
fn err(e: impl ToString) -> String {
    e.to_string()
}

pub fn read(reader: impl Read + Send, boundary: String) -> Result<Upload> {
    let body = stream::try_unfold(reader, |mut r| async move {
        // Multipart drains all immediately-ready input in a single poll.
        // Yield between reads so a large upload never becomes one buffer.
        tokio::task::yield_now().await;
        let mut block = vec![0; 64 * 1024];
        let n = r.read(&mut block)?;
        block.truncate(n);
        Ok::<_, io::Error>((n > 0).then(|| (Bytes::from(block), r)))
    });
    let mut form = multer::Multipart::new(body, boundary);
    let stage = tempfile::Builder::new()
        .prefix("honshare-send-")
        .tempdir()
        .map_err(err)?;
    let mut entries = String::new();
    let mut device = String::new();
    let mut files = vec![];
    let mut names = vec![];
    tokio::runtime::Builder::new_current_thread()
        .build()
        .map_err(err)?
        .block_on(async {
            while let Some(mut field) = form.next_field().await.map_err(err)? {
                match field.name().unwrap_or_default() {
                    "files" => {
                        let name = field
                            .file_name()
                            .ok_or("missing upload filename")?
                            .to_owned();
                        let mut file = NamedTempFile::new_in(stage.path()).map_err(err)?;
                        while let Some(bytes) = field.chunk().await.map_err(err)? {
                            file.write_all(&bytes).map_err(err)?;
                        }
                        names.push(name);
                        files.push(file.into_temp_path());
                    }
                    key @ ("entries" | "device") => {
                        let is_manifest = key == "entries";
                        let limit = if is_manifest { 16 << 20 } else { 16 << 10 };
                        let mut data = Vec::new();
                        while let Some(bytes) = field.chunk().await.map_err(err)? {
                            if data.len() + bytes.len() > limit {
                                return Err("upload field too large".to_owned());
                            }
                            data.extend(bytes);
                        }
                        let value = String::from_utf8(data).map_err(err)?;
                        if is_manifest {
                            entries = value
                        } else {
                            device = value
                        }
                    }
                    _ => (),
                }
            }
            Ok::<_, String>(())
        })?;
    if device.is_empty() || (files.is_empty() && entries.is_empty()) {
        return Err("device and files required".into());
    }
    if !entries.is_empty() {
        names = serde_json::from_str(&entries).map_err(err)?;
    }
    let paths = stage_files(stage.path(), &names, files)?;
    Ok(Upload {
        device,
        paths,
        _stage: stage,
    })
}

fn valid_component(part: &str) -> bool {
    if part.is_empty()
        || part.ends_with([' ', '.'])
        || part.chars().any(|c| c < ' ' || r#"<>:"\|?*"#.contains(c))
    {
        return false;
    }
    let stem = part
        .split('.')
        .next()
        .unwrap_or_default()
        .trim_end()
        .to_ascii_uppercase();
    !matches!(
        stem.as_str(),
        "CON" | "PRN" | "AUX" | "NUL" | "CONIN$" | "CONOUT$"
    ) && !["COM", "LPT"].iter().any(|prefix| {
        stem.strip_prefix(prefix).is_some_and(|suffix| {
            matches!(
                suffix,
                "0" | "1" | "2" | "3" | "4" | "5" | "6" | "7" | "8" | "9" | "¹" | "²" | "³"
            )
        })
    })
}

fn stage_files(
    root: &Path,
    entries: &[String],
    files: Vec<tempfile::TempPath>,
) -> Result<Vec<PathBuf>> {
    let stage = root.join("payload");
    let mut files = files.into_iter();
    let mut seen = HashSet::new();
    let mut paths = vec![];
    for entry in entries {
        let stripped = entry.strip_suffix('/');
        let name = stripped.unwrap_or(entry);
        if !name.split('/').all(valid_component) {
            return Err("invalid upload path".into());
        }
        let first = name.split('/').next().unwrap();
        if seen.insert(first.to_lowercase()) {
            paths.push(stage.join(first));
        }
        let path = stage.join(name);
        if stripped.is_some() {
            fs::create_dir_all(&path).map_err(err)?;
        } else {
            let file = files.next().ok_or("missing upload file")?;
            fs::create_dir_all(path.parent().unwrap()).map_err(err)?;
            file.persist_noclobber(path).map_err(err)?;
        }
    }
    if paths.is_empty() || files.next().is_some() {
        return Err("invalid upload manifest".into());
    }
    Ok(paths)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn browser_folders_and_legacy_upload() {
        let form = |entries: &str| {
            let body=format!("--abc\r\nContent-Disposition: form-data; name=\"device\"\r\n\r\nPhone\r\n--abc\r\nContent-Disposition: form-data; name=\"entries\"\r\n\r\n{entries}\r\n--abc\r\nContent-Disposition: form-data; name=\"files\"; filename=\"same.txt\"\r\n\r\none\r\n--abc\r\nContent-Disposition: form-data; name=\"files\"; filename=\"second.txt\"\r\n\r\ntwo\r\n--abc--\r\n");
            read(body.as_bytes(), "abc".into())
        };
        let up = form(r#"["资料/a/same.txt","资料/b/same.txt","空/"]"#).unwrap();
        assert_eq!(up.paths.len(), 2);
        assert_eq!(fs::read(up.paths[0].join("a/same.txt")).unwrap(), b"one");
        assert_eq!(fs::read(up.paths[0].join("b/same.txt")).unwrap(), b"two");
        assert!(up.paths[1].is_dir());
        assert!(form("").is_ok());
        for bad in [
            "../escape/",
            "/abs/",
            "C:/abs/",
            r"a\..\x/",
            "./",
            "NUL",
            "file:ads",
            "a./b",
            "a//b",
            "COM1.txt",
            "dup",
        ] {
            assert!(
                form(&serde_json::json!([bad, "dup"]).to_string()).is_err(),
                "{bad}"
            );
        }
    }
}
