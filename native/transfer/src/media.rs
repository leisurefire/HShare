//! Advisory media metadata. It never participates in admission or file paths.
use base64::{engine::general_purpose::STANDARD, Engine as _};
use hshare_common::File;
use serde_json::{json, Value};

pub(crate) const MAX_THUMB: usize = 512 * 1024;

pub fn mime(name: &str) -> &'static str {
    let ext = name.rsplit_once('.').map_or("", |(_, e)| e);
    match ext.to_ascii_lowercase().as_str() {
        "jpg" | "jpeg" | "jpe" | "png" | "gif" | "bmp" | "webp" | "heic" | "heif" | "avif"
        | "tif" | "tiff" => "image/*",
        "mp4" | "mov" | "avi" | "mkv" | "3gp" | "webm" | "m4v" | "wmv" | "flv" | "mpeg" | "mpg" => {
            "video/*"
        }
        "mp3" | "wav" | "ogg" | "opus" | "flac" | "aac" | "m4a" | "wma" | "amr" => "audio/*",
        _ => "notMedia",
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Media {
    pub images: u32,
    pub videos: u32,
    pub audio: u32,
    pub thumbnail: Option<String>,
}

impl Media {
    pub fn add(&mut self, name: &str, declared: &str, count: u32) {
        let ty = match mime(name) {
            "notMedia" if !name.contains('.') => declared,
            ty => ty,
        };
        match ty.split('/').next().unwrap_or("") {
            "image" => self.images += count,
            "video" => self.videos += count,
            "audio" => self.audio += count,
            _ => {}
        }
    }

    pub fn counts(&self) -> Value {
        json!({"images":self.images,"videos":self.videos,"audio":self.audio})
    }

    pub(crate) fn read_counts(&mut self, mut tlv: &[u8], n: u32) {
        let mut counts = [None; 3];
        while !tlv.is_empty() {
            let [tag, len @ ..] = tlv else { return };
            let Some(bytes) = len.get(..4) else { return };
            let size = u32::from_be_bytes(bytes.try_into().unwrap()) as usize;
            let Some((value, next)) = len[4..].split_at_checked(size) else {
                return;
            };
            tlv = next;
            if (1..=3).contains(tag) {
                let Ok(v) = value.try_into() else { return };
                if counts[usize::from(*tag) - 1]
                    .replace(u32::from_be_bytes(v))
                    .is_some()
                {
                    return;
                }
            }
        }
        let [Some(images), Some(videos), apk] = counts else {
            return;
        };
        // Keep explicit non-media files visible if the optional counters disagree.
        if images.checked_add(videos) == Some(n)
            && apk.unwrap_or(0) == 0
            && self.images <= images
            && self.videos <= videos
            && self.audio == 0
        {
            self.images = images;
            self.videos = videos;
        }
    }

    pub(crate) fn set_thumbnail(&mut self, bytes: &[u8]) {
        if let Some(kind) = raster(bytes) {
            self.thumbnail = Some(format!(
                "data:image/{kind};base64,{}",
                STANDARD.encode(bytes)
            ));
        }
    }
}

// Only pass bounded PNG/JPEG thumbnails to the webview. Never accept a URI
// or active content from the preview stream.
fn raster(data: &[u8]) -> Option<&'static str> {
    if data.len() > MAX_THUMB {
        return None;
    }
    let valid = |n: u32| (1..=2048).contains(&n);
    if data.starts_with(b"\x89PNG\r\n\x1a\n\0\0\0\rIHDR") {
        let w = u32::from_be_bytes(data.get(16..20)?.try_into().ok()?);
        let h = u32::from_be_bytes(data.get(20..24)?.try_into().ok()?);
        return (valid(w) && valid(h)).then_some("png");
    }
    let mut stream = data.strip_prefix(&[255, 216])?;
    loop {
        stream = stream.strip_prefix(&[255])?;
        while stream.first() == Some(&255) {
            stream = &stream[1..]
        }
        let (&marker, segment) = stream.split_first()?;
        let word = |i: usize| Some(u16::from_be_bytes(segment.get(i..i + 2)?.try_into().ok()?));
        let len = usize::from(word(0)?);
        if len < 2 || segment.len() < len {
            return None;
        }
        if matches!(marker, 0xc0..=0xc2) {
            return (len >= 8 && valid(word(3)?.into()) && valid(word(5)?.into()))
                .then_some("jpeg");
        }
        if matches!(marker, 0xd9 | 0xda) {
            return None;
        }
        stream = &segment[len..];
    }
}

#[cfg(windows)]
pub(crate) fn local_thumbnail(file: &File) -> Option<Vec<u8>> {
    use windows::{
        core::HSTRING,
        Graphics::Imaging::{BitmapAlphaMode, BitmapDecoder, BitmapEncoder, BitmapPixelFormat},
        Storage::{
            FileProperties::{ThumbnailMode, ThumbnailOptions, ThumbnailType},
            StorageFile,
            Streams::{DataReader, InMemoryRandomAccessStream},
        },
    };
    if file.inline.is_some() || !file.path.is_absolute() {
        return None;
    }
    fn wait<T: windows::core::RuntimeType + 'static>(
        op: windows_future::IAsyncOperation<T>,
        deadline: std::time::Instant,
    ) -> Option<T> {
        let (tx, rx) = std::sync::mpsc::channel();
        op.SetCompleted(&windows_future::AsyncOperationCompletedHandler::<T>::new(
            move |_, _| {
                let _ = tx.send(());
                Ok(())
            },
        ))
        .ok()?;
        if rx
            .recv_timeout(deadline.saturating_duration_since(std::time::Instant::now()))
            .is_err()
        {
            let _ = op.Cancel();
            return None;
        }
        op.GetResults().ok()
    }
    let deadline = std::time::Instant::now() + std::time::Duration::from_millis(1800);
    let file = wait(
        StorageFile::GetFileFromPathAsync(&HSTRING::from(file.path.as_os_str())).ok()?,
        deadline,
    )?;
    let thumb = wait(
        file.GetThumbnailAsync(
            ThumbnailMode::SingleItem,
            320,
            ThumbnailOptions::ResizeThumbnail,
        )
        .ok()?,
        deadline,
    )?;
    if thumb.Type().ok()? != ThumbnailType::Image || thumb.Size().ok()? > 4 << 20 {
        return None;
    }
    // Windows thumbnail providers often return BGRA bitmaps. Re-encode
    // only the thumbnail as a portable JPEG, without any source metadata.
    let decoder = wait(BitmapDecoder::CreateAsync(&thumb).ok()?, deadline)?;
    if decoder.PixelWidth().ok()? > 1024 || decoder.PixelHeight().ok()? > 1024 {
        return None;
    }
    let bitmap = wait(
        decoder
            .GetSoftwareBitmapConvertedAsync(BitmapPixelFormat::Bgra8, BitmapAlphaMode::Ignore)
            .ok()?,
        deadline,
    )?;
    let out = InMemoryRandomAccessStream::new().ok()?;
    let encoder = wait(
        BitmapEncoder::CreateAsync(BitmapEncoder::JpegEncoderId().ok()?, &out).ok()?,
        deadline,
    )?;
    encoder.SetSoftwareBitmap(&bitmap).ok()?;
    encoder.FlushAsync().ok()?.join().ok()?;
    let size = usize::try_from(out.Size().ok()?).ok()?;
    if !(1..=MAX_THUMB).contains(&size) {
        return None;
    }
    let reader = DataReader::CreateDataReader(&out.GetInputStreamAt(0).ok()?).ok()?;
    if wait(reader.LoadAsync(size as u32).ok()?, deadline)? as usize != size {
        return None;
    }
    let mut data = vec![0; size];
    reader.ReadBytes(&mut data).ok()?;
    raster(&data)?;
    Some(data)
}

#[cfg(not(windows))]
pub(crate) fn local_thumbnail(_: &File) -> Option<Vec<u8>> {
    None
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn optional_preview_never_allows_uris_or_unbounded_rasters() {
        assert!(raster(b"https://remote/preview").is_none());
        assert!(raster(b"<svg/>").is_none());
        let mut png = include_bytes!("../../../desktop/icon.png").to_vec();
        assert_eq!(raster(&png), Some("png"));
        png[16..20].copy_from_slice(&4096u32.to_be_bytes());
        assert_eq!(raster(&png), None);
        assert!(raster(&[255, 216, 255, 224, 0, 0]).is_none());
    }
    #[test]
    fn counter_extensions_are_optional_and_consistent() {
        let mut media = Media::default();
        let tlv = [1, 0, 0, 0, 4, 0, 0, 0, 2, 2, 0, 0, 0, 4, 0, 0, 0, 1];
        media.read_counts(&tlv, 1);
        media.read_counts(&tlv[..16], 3);
        assert_eq!(media, Media::default());
        media.read_counts(&tlv, 3);
        assert_eq!((media.images, media.videos), (2, 1));
    }
    #[cfg(windows)]
    #[test]
    #[ignore = "Requires Windows thumbnail providers"]
    fn windows_thumbnail_roundtrip() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .parent()
            .unwrap()
            .parent()
            .unwrap()
            .join("desktop")
            .join("icon.png");
        let file = File {
            name: "icon.png".into(),
            size: path.metadata().unwrap().len(),
            path,
            inline: None,
        };
        let thumbnail = crate::thumbnail(&file).expect("Windows did not return a thumbnail");
        assert!(thumbnail.starts_with("data:image/"));
        println!("preview={} bytes={}", &thumbnail[..22], thumbnail.len());
        let buf = crate::preview::encode("-1", "test", &[file], 700).unwrap();
        let preview = crate::preview::decode(&mut &buf[..], 700).unwrap();
        assert_eq!(preview.media.images, 1);
        assert_eq!(preview.media.thumbnail, Some(thumbnail));
    }
}
