use hshare_common::File;
use std::{
    collections::HashSet,
    fs,
    io::{self, BufWriter},
    os::windows::fs::{MetadataExt, OpenOptionsExt},
    path::{Path, PathBuf},
};
use tempfile::TempDir;
use walkdir::WalkDir;
use zip::{write::SimpleFileOptions, ZipWriter};

#[derive(Clone, Debug)]
pub struct Selection {
    pub file: File,
    pub directory: bool,
    pub id: u64,
}
pub fn inspect(path: &Path, id: u64) -> io::Result<Selection> {
    let path = std::path::absolute(path)?;
    let m = fs::symlink_metadata(&path)?;
    let name = path
        .file_name()
        .and_then(|n| n.to_str())
        .ok_or_else(|| io::Error::other("Select a specific folder"))?
        .to_owned();
    if m.file_attributes() & 0x400 != 0 || !(m.is_file() || m.is_dir()) || name.contains(':') {
        return Err(io::Error::other(format!(
            "Links and special files are unsupported: {}",
            path.display()
        )));
    }
    Ok(Selection {
        file: File {
            inline: None,
            name,
            path,
            size: if m.is_dir() { 0 } else { m.len() },
        },
        directory: m.is_dir(),
        id,
    })
}

pub struct Prepared {
    pub files: Vec<File>,
    _staging: Option<TempDir>,
}
impl Prepared {
    pub fn new(items: &[Selection]) -> io::Result<Self> {
        if items.is_empty() {
            return Err(io::Error::other("Add files or folders first."));
        }
        let mut used: HashSet<_> = items
            .iter()
            .filter(|i| !i.directory)
            .map(|i| i.file.name.to_lowercase())
            .collect();
        let stage = items
            .iter()
            .any(|i| i.directory)
            .then(|| tempfile::Builder::new().prefix("hshare-zip-").tempdir())
            .transpose()?;
        let mut files = Vec::with_capacity(items.len());
        for item in items {
            let current = inspect(&item.file.path, item.id)?;
            if current.directory != item.directory {
                return Err(io::Error::other("The item type changed. Select it again."));
            }
            if !current.directory {
                files.push(current.file);
                continue;
            }
            let folder = &current.file;
            let mut name = format!("{}.zip", folder.name);
            let mut i = 0;
            while !used.insert(name.to_lowercase()) {
                i += 1;
                name = format!("{} ({i}).zip", folder.name)
            }
            let target = stage.as_ref().unwrap().path().join(name);
            pack(&folder.path, &target)?;
            files.push(inspect(&target, 0)?.file)
        }
        Ok(Self {
            files,
            _staging: stage,
        })
    }
    pub fn text(text: &str) -> Self {
        Self {
            files: vec![File {
                name: "1.txt".into(),
                path: PathBuf::new(),
                inline: Some(text.as_bytes().into()),
                size: text.len() as u64,
            }],
            _staging: None,
        }
    }
}

fn options(meta: &fs::Metadata) -> io::Result<SimpleFileOptions> {
    use chrono::{Datelike, Local, Timelike};
    let t: chrono::DateTime<Local> = meta.modified()?.into();
    let stamp = zip::DateTime::from_date_and_time(
        t.year().clamp(1980, 2107) as u16,
        t.month() as u8,
        t.day() as u8,
        t.hour() as u8,
        t.minute() as u8,
        t.second() as u8,
    )
    .unwrap_or_default();
    Ok(SimpleFileOptions::default().last_modified_time(stamp))
}

fn is_incompressible(path: &Path) -> bool {
    let Some(ext) = path.extension().and_then(|e| e.to_str()) else {
        return false;
    };
    matches!(
        ext.to_ascii_lowercase().as_str(),
        "jpg"
            | "jpeg"
            | "png"
            | "gif"
            | "webp"
            | "heic"
            | "heif"
            | "avif"
            | "mp4"
            | "mov"
            | "mkv"
            | "webm"
            | "avi"
            | "m4v"
            | "mp3"
            | "m4a"
            | "aac"
            | "flac"
            | "ogg"
            | "opus"
            | "zip"
            | "7z"
            | "rar"
            | "gz"
            | "xz"
            | "bz2"
            | "zst"
            | "pdf"
            | "apk"
            | "ipa"
            | "docx"
            | "xlsx"
            | "pptx"
            | "dmg"
            | "woff"
            | "woff2"
    )
}

fn pack(root: &Path, dest: &Path) -> io::Result<()> {
    use std::io::{Read, Write};
    let mut zip = ZipWriter::new(BufWriter::with_capacity(
        256 << 10,
        fs::File::create_new(dest)?,
    ));
    let mut buf = vec![0u8; 256 << 10];
    let stage = dest.parent().unwrap().canonicalize()?;
    let mut walk = WalkDir::new(root)
        .follow_root_links(false)
        .sort_by_file_name()
        .into_iter();
    while let Some(entry) = walk.next() {
        let entry = entry?;
        let path = entry.path();
        let item = inspect(path, 0)?;
        if item.directory && path.canonicalize()? == stage {
            walk.skip_current_dir();
            continue;
        }
        let rel = path
            .strip_prefix(root.parent().unwrap())
            .unwrap()
            .to_str()
            .ok_or_else(|| io::Error::other("Invalid ZIP path"))?
            .replace('\\', "/");
        if item.directory {
            zip.add_directory(rel, options(&fs::symlink_metadata(path)?)?)?;
            continue;
        }
        // Open the entry itself. Never follow a junction or symbolic link inserted during traversal.
        let mut input = fs::OpenOptions::new()
            .read(true)
            .custom_flags(0x00200000)
            .open(path)?;
        let meta = input.metadata()?;
        if meta.file_attributes() & 0x400 != 0 || !meta.is_file() {
            return Err(io::Error::other("File replaced"));
        }
        let method = if meta.len() == 0 || is_incompressible(path) {
            zip::CompressionMethod::Stored
        } else {
            zip::CompressionMethod::Deflated
        };
        let opts = options(&meta)?
            .large_file(meta.len() >= u32::MAX as u64)
            .compression_method(method);
        zip.start_file(rel, opts)?;
        let mut copied = 0u64;
        loop {
            let n = input.read(&mut buf)?;
            if n == 0 {
                break;
            }
            zip.write_all(&buf[..n])?;
            copied += n as u64;
        }
        if copied != meta.len() {
            return Err(io::Error::other("File size changed"));
        }
    }
    zip.finish()?.flush()
}

pub fn select(paths: &[PathBuf]) -> io::Result<Vec<Selection>> {
    paths
        .iter()
        .enumerate()
        .map(|(i, p)| inspect(p, i as u64))
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn directory_keeps_empty_and_resolves_collisions() {
        let tmp = tempfile::tempdir().unwrap();
        let folder = tmp.path().join("照片");
        fs::create_dir_all(folder.join("空目录")).unwrap();
        fs::write(folder.join("hello.txt"), "hello").unwrap();
        fs::write(folder.join("photo.JPG"), b"\xff\xd8\xff\xe0test").unwrap();
        let original = tmp.path().join("照片.zip");
        fs::write(&original, b"old").unwrap();
        let paths = select(&[folder, original.clone()]).unwrap();
        let ready = Prepared::new(&paths).unwrap();
        assert_eq!(ready.files[0].name, "照片 (1).zip");
        let path = ready.files[0].path.clone();
        let mut archive = zip::ZipArchive::new(fs::File::open(&path).unwrap()).unwrap();
        for name in ["照片/空目录/", "照片/hello.txt", "照片/photo.JPG"] {
            let stamp = archive.by_name(name).unwrap().last_modified().unwrap();
            assert!(stamp.year() > 1980);
        }
        assert_eq!(
            archive.by_name("照片/hello.txt").unwrap().compression(),
            zip::CompressionMethod::Deflated
        );
        assert_eq!(
            archive.by_name("照片/photo.JPG").unwrap().compression(),
            zip::CompressionMethod::Stored
        );
        assert!(archive.file_names().any(|n| n == "照片/空目录/"));
        assert!(archive.file_names().any(|n| n == "照片/hello.txt"));
        drop(archive);
        drop(ready);
        assert!(!path.exists());
        assert_eq!(fs::read(original).unwrap(), b"old")
    }
}
