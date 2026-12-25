//! Big-endian DTCP:Data stream. Unlike the legacy TCP stream, the strings
//! carry byte counts, including for UTF-8 names.
use anyhow::{bail, ensure, Result};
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

fn decode(input: &mut impl Read) -> Result<Preview> {
    let mut input = input.take(96 << 20);
    let r = &mut input;
    let session = string(r)?;
    let total = r.read_u64::<BE>()?;
    let _share = r.read_u32::<BE>()?;
    let kind = r.read_u32::<BE>()?;
    let sender = string(r)?;
    for _ in 0..4 {
        string(r)?;
    } // label, content, source and first name
    r.read_u64::<BE>()?;
    let count = r.read_u32::<BE>()?;
    match kind {
        1 => {
            ensure!(count <= 64, "DTCP:Data too many thumbnails");
            for _ in 0..count {
                skip_blob(r)?;
            }
            skip_blob(r)?; // media TLV (image, video, APK counts)
        }
        2 => (),
        _ => bail!("DTCP:Data unknown preview type {kind}"),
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
    })
}

pub fn read_preview(data: &mut TcpStream) -> Result<Preview, String> {
    fn read(data: &mut TcpStream) -> Result<Preview> {
        data.set_read_timeout(Some(Duration::from_secs(20)))?;
        let preview = decode(data)?;
        data.set_write_timeout(Some(Duration::from_secs(5)))?;
        data.write_u32::<BE>(0)?; // no avatar
        Ok(preview)
    }
    read(data).map_err(|e| e.to_string())
}

pub(crate) fn encode(session: &str, sender: &str, files: &[File]) -> Result<Vec<u8>> {
    fn put(out: &mut Vec<u8>, s: &str) -> Result<()> {
        out.write_u16::<BE>(s.len().try_into()?)?;
        out.write_all(s.as_bytes())?;
        Ok(())
    }
    ensure!(
        !files.is_empty() && files.len() <= 1024,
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
        let preview = decode(&mut bytes.as_slice()).unwrap();
        assert_eq!(preview.files, [("分享.png".into(), 206)]);
        assert!(bytes.ends_with(b"image/*"));
        let mut media = bytes.clone();
        media[21] = 1;
        let offset = bytes.len() - (2 + 10 + 2 + 2 + 10 + 8 + 2 + 7 + 4);
        media.splice(
            offset..offset,
            [0, 0, 0, 2, 255, 216, 0, 0, 0, 9, 1, 0, 0, 0, 4, 0, 0, 0, 1],
        );
        assert_eq!(decode(&mut media.as_slice()).unwrap().files, preview.files);
        for n in 0..bytes.len() {
            assert!(decode(&mut &bytes[..n]).is_err());
        }
    }
}
