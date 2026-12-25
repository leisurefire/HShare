use std::{
    fs,
    io::{self, ErrorKind, Write},
    path::{Path, PathBuf},
};
use tempfile::NamedTempFile;

/// Keep the two original protocols' differing handling of paths. Always
/// flatten to one Windows component, including on non-Windows test hosts.
pub fn safe_name(raw: &str, dfile: bool) -> String {
    let leaf = if dfile {
        raw.rsplit(['/', '\\']).next().unwrap_or("")
    } else {
        raw
    };
    let name: String = leaf
        .chars()
        .filter(|c| !dfile || *c >= ' ')
        .map(|c| {
            if c < ' ' || "<>:\"/\\|?*".contains(c) {
                '_'
            } else {
                c
            }
        })
        .collect();
    let name = name.trim().trim_end_matches(['.', ' ']);
    if name.is_empty() {
        return "unnamed".into();
    }
    let base = name
        .split('.')
        .next()
        .unwrap_or("")
        .trim_end()
        .to_ascii_uppercase();
    let reserved = matches!(
        base.as_str(),
        "CON" | "AUX" | "PRN" | "NUL" | "CONIN$" | "CONOUT$"
    ) || ["COM", "LPT"].iter().any(|p| {
        base.strip_prefix(p)
            .is_some_and(|s| s.chars().count() == 1 && "0123456789¹²³".contains(s))
    });
    if reserved {
        format!("_{name}")
    } else {
        name.to_string()
    }
}

pub fn partial(folder: &Path) -> io::Result<NamedTempFile> {
    fs::create_dir_all(folder)?;
    tempfile::Builder::new()
        .prefix(".hshare-")
        .suffix(".part")
        .tempfile_in(folder)
}

pub fn commit(mut tmp: NamedTempFile, name: &str) -> io::Result<PathBuf> {
    tmp.flush()?;
    let dir = tmp.path().parent().unwrap().to_owned();
    let (stem, ext) = name.split_at(name.rfind('.').filter(|i| *i > 0).unwrap_or(name.len()));
    for i in 0..10000 {
        let path = if i == 0 {
            dir.join(name)
        } else {
            dir.join(format!("{stem} ({i}){ext}"))
        };
        match tmp.persist_noclobber(&path) {
            Ok(_) => return Ok(path),
            Err(e) if e.error.kind() == ErrorKind::AlreadyExists => tmp = e.file,
            Err(e) => return Err(e.error),
        }
    }
    Err(io::Error::new(
        ErrorKind::AlreadyExists,
        "too many file name collisions",
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn names() {
        assert_eq!(safe_name("../dir\\a:b?.zip. ", true), "a_b_.zip");
        assert_eq!(safe_name("../dir\\a:b?.zip", false), ".._dir_a_b_.zip");
        assert_eq!(safe_name("../..", true), "unnamed");
        assert_eq!(safe_name("Con.txt", true), "_Con.txt");
    }
}
