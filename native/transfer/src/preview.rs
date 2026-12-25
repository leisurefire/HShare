//! Big-endian DTCP:Data stream. Unlike the legacy TCP stream, the strings
//! carry byte counts, including for UTF-8 names.
use anyhow::{ensure, Result};
use byteorder::{BigEndian as BE, ReadBytesExt, WriteBytesExt};
use hshare_common::File;
use std::{
    io::{self, Read, Write},
    net::TcpStream,
    time::Duration,
};

#[derive(Debug, Clone)]
pub struct Preview {
    pub session: String,
    pub sender: String,
    pub total: u64,
    pub files: Vec<(String, u64)>,
    pub text: Option<String>,
}

fn string(input: &mut impl Read) -> Result<String> {
    let mut bytes = vec![0; input.read_u16::<BE>()? as usize];
    input.read_exact(&mut bytes)?;
    Ok(String::from_utf8(bytes)?)
}

/// Consume optional thumbnails, media counts and avatar without retaining them.
pub(crate) fn skip_blob(input: &mut impl Read) -> Result<()> {
    let length = u64::from(input.read_u32::<BE>()?);
    ensure!(length <= 32 << 20, "DTCP:Data blob too large");
    ensure!(
        io::copy(&mut input.take(length), &mut io::sink())? == length,
        "DTCP:Data truncated blob"
    );
    Ok(())
}

fn decode(input: &mut impl Read, peer_version: u32) -> Result<Preview> {
    let mut input = input.take(96 << 20);
    let r = &mut input;
    let session = string(r)?;
    let total = r.read_u64::<BE>()?;
    let share = r.read_u32::<BE>()?;
    let kind = r.read_u32::<BE>()?;
    let sender = string(r)?;
    string(r)?; // label
    let content = string(r)?;
    string(r)?; // source
    if share == 5 && kind == 3 {
        // TextPreviewInfo adds a single string to the four base strings.
        // Keep the message private until the recipient accepts the request.
        let message = string(r)?;
        let text = if message.is_empty() { content } else { message };
        ensure!(!text.is_empty(), "DTCP:Data empty text");
        return Ok(Preview {
            session,
            sender,
            total: text.len() as u64,
            files: Vec::new(),
            text: Some(text),
        });
    }
    ensure!(
        matches!(kind, 1 | 2),
        "DTCP:Data unknown preview type {kind}"
    );
    string(r)?; // first name
    r.read_u64::<BE>()?; // preview size
    r.read_u32::<BE>()?; // file count, also present in MediaPreviewInfo
    if kind == 1 {
        skip_blob(r)?; // a single thumbnail byte buffer for the whole selection
        if peer_version >= 400 {
            skip_blob(r)?; // optional media count TLVs introduced in version 400
        }
    }
    let n = r.read_u32::<BE>()?;
    ensure!(
        (1..=10_000).contains(&n),
        "DTCP:Data invalid file count {n}"
    );
    let mut files = Vec::with_capacity(n as usize);
    for _ in 0..n {
        let name = string(r)?;
        string(r)?; // relative path
        string(r)?; // display name
        let size = r.read_u64::<BE>()?;
        string(r)?; // MIME
        ensure!(
            !name.is_empty() && size <= crate::dfile::MAX_FILE_SIZE,
            "invalid DFile entry"
        );
        files.push((name, size));
    }
    let bytes = files
        .iter()
        .try_fold(0u64, |acc, (_, size)| acc.checked_add(*size))
        .ok_or_else(|| anyhow::anyhow!("DTCP:Data file sizes overflow"))?;
    ensure!(total == bytes, "DTCP:Data file sizes do not match preview");
    Ok(Preview {
        session,
        sender,
        total,
        files,
        text: None,
    })
}

pub fn read_preview(data: &mut TcpStream) -> Result<Preview, String> {
    read_preview_for_version(data, 700)
}

pub fn read_preview_for_version(
    data: &mut TcpStream,
    peer_version: u32,
) -> Result<Preview, String> {
    fn read(data: &mut TcpStream, peer_version: u32) -> Result<Preview> {
        data.set_read_timeout(Some(Duration::from_secs(20)))?;
        let preview = decode(data, peer_version)?;
        data.set_write_timeout(Some(Duration::from_secs(5)))?;
        data.write_u32::<BE>(0)?; // no avatar
        Ok(preview)
    }
    read(data, peer_version).map_err(|e| e.to_string())
}

pub(crate) fn encode(session: &str, sender: &str, files: &[File]) -> Result<Vec<u8>> {
    fn put(out: &mut Vec<u8>, s: &str) -> Result<()> {
        out.write_u16::<BE>(s.len().try_into()?)?;
        out.write_all(s.as_bytes())?;
        Ok(())
    }
    ensure!(
        !files.is_empty() && files.len() <= 10_000,
        "invalid DFile count"
    );
    let total = files
        .iter()
        .try_fold(0u64, |acc, f| acc.checked_add(f.size))
        .ok_or_else(|| anyhow::anyhow!("total size overflow"))?;
    let mut buf = Vec::new();
    put(&mut buf, session)?;
    buf.write_u64::<BE>(total)?;
    buf.write_u32::<BE>(6)?;
    buf.write_u32::<BE>(2)?;
    for s in [
        sender,
        "FileInfo",
        "{content:content}",
        "source",
        &files[0].name,
    ] {
        put(&mut buf, s)?;
    }
    buf.write_u64::<BE>(total)?;
    buf.write_u32::<BE>(files.len() as u32)?;
    buf.write_u32::<BE>(files.len() as u32)?;
    for file in files {
        put(&mut buf, &file.name)?;
        put(&mut buf, "")?;
        put(&mut buf, &file.name)?;
        buf.write_u64::<BE>(file.size)?;
        let mime = match file
            .name
            .rsplit('.')
            .next()
            .unwrap_or("")
            .to_ascii_lowercase()
            .as_str()
        {
            "jpg" | "jpeg" | "png" | "gif" | "bmp" | "webp" | "heic" => "image/*",
            "mp4" | "mov" | "avi" | "mkv" | "3gp" | "webm" => "video/*",
            _ => "notMedia",
        };
        put(&mut buf, mime)?;
    }
    Ok(buf)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn file_and_media_previews() {
        let file = File {
            inline: None,
            path: Default::default(),
            name: "分享.png".into(),
            size: 206,
        };
        let bytes = encode("-123", "test", &[file]).unwrap();
        let preview = decode(&mut bytes.as_slice(), 700).unwrap();
        assert_eq!(preview.files, [("分享.png".into(), 206)]);
        assert!(bytes.ends_with(b"image/*"));
        let mut media = bytes.clone();
        media[21] = 1;
        let offset = bytes.len() - (2 + 10 + 2 + 2 + 10 + 8 + 2 + 7 + 4);
        media.splice(
            offset..offset,
            [0, 0, 0, 2, 255, 216, 0, 0, 0, 9, 1, 0, 0, 0, 4, 0, 0, 0, 1],
        );
        assert_eq!(
            decode(&mut media.as_slice(), 700).unwrap().files,
            preview.files
        );
        for n in 0..bytes.len() {
            assert!(decode(&mut &bytes[..n], 700).is_err());
        }
    }

    #[test]
    fn media_has_one_thumbnail_buffer_even_for_large_selections() {
        let file = File {
            name: "图.jpg".into(),
            size: 17,
            path: Default::default(),
            inline: None,
        };
        let mut bytes = encode("-123", "test", &vec![file; 65]).unwrap();
        bytes[21] = 1;
        let count = 65u32.to_be_bytes();
        let offset = bytes
            .windows(8)
            .position(|p| p == [count, count].concat())
            .unwrap()
            + 4;
        let mut legacy = bytes.clone();
        legacy.splice(offset..offset, [0, 0, 0, 0]);
        let preview = decode(&mut legacy.as_slice(), 200).unwrap();
        assert_eq!(preview.files.len(), 65);
        assert_eq!(preview.total, 65 * 17);
        let mut thumbnail = vec![0, 0, 0, 3, 1, 2, 3, 0, 0, 0, 27];
        for (tag, value) in [(1, 65), (2, 0), (3, 0)] {
            thumbnail.extend([tag, 0, 0, 0, 4, 0, 0, 0, value]);
        }
        bytes.splice(offset..offset, thumbnail);
        for version in [400, 600, 700, 800, 900] {
            let mut input = bytes.as_slice();
            assert_eq!(decode(&mut input, version).unwrap().files, preview.files);
            assert!(input.is_empty());
        }
    }
}
