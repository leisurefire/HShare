//! DFile datagrams. All integer fields are big endian.
use anyhow::{ensure, Result};
use byteorder::{BigEndian as BE, ReadBytesExt, WriteBytesExt};

pub const BLOCK: usize = 1458;
pub const MIN_MTU: u16 = 512;

pub fn negotiated_stride(mtu: u16) -> Result<usize> {
    // Zero or an omitted MTU means use the legacy default. Keep the local
    // datagram ceiling even when the peer advertises a larger interface.
    if mtu == 0 {
        return Ok(BLOCK);
    }
    ensure!(mtu >= MIN_MTU, "DFile MTU too small");
    Ok((usize::from(mtu) - 14).min(BLOCK))
}
pub const MAX_FILE_SIZE: u64 = 64u64 << 30;
pub const LIST: u8 = 1;
pub const ACK: u8 = 2;
pub const DATA: u8 = 4;
pub const RETRY: u8 = 5;
pub const DONE: u8 = 6;
pub const FINISH: u8 = 7;
pub const SETTING: u8 = 8;
pub const RESPOND: u8 = 11;
pub const PRESSURE: [u8; 16] = [0, 0, 1, 31, 0, 0, 1, 31, 255, 255, 255, 198, 0, 0, 0, 0];

pub fn setting(mtu: u16) -> [u8; 8] {
    let [a, b] = mtu.to_be_bytes();
    [a, b, 0, 1, 0, 0, 0, 1]
}

pub struct Packet<'a> {
    pub kind: u8,
    pub flags: u8,
    pub session: u16,
    pub payload: &'a [u8],
}

pub fn packet(kind: u8, session: u16, payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(8 + payload.len());
    out.extend_from_slice(&[kind, 0, 0, 0]);
    out.extend_from_slice(&session.to_be_bytes());
    out.extend_from_slice(&(payload.len() as u16).to_be_bytes());
    out.extend_from_slice(payload);
    out
}

pub fn decode(b: &[u8]) -> Result<Packet<'_>> {
    ensure!(
        b.len() >= 8 && b.len() - 8 == usize::from(u16::from_be_bytes([b[6], b[7]])),
        "bad DFile packet length"
    );
    Ok(Packet {
        kind: b[0],
        flags: b[1],
        session: u16::from_be_bytes([b[4], b[5]]),
        payload: &b[8..],
    })
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Entry {
    pub id: u16,
    pub size: u64,
    pub name: String,
}

pub fn list(entries: &[Entry]) -> Result<Vec<u8>> {
    ensure!((1..=1024).contains(&entries.len()), "invalid DFile count");
    let mut out = Vec::new();
    out.write_u16::<BE>(entries.len() as u16)?;
    for f in entries {
        ensure!(!f.name.is_empty(), "missing file name");
        out.write_u16::<BE>(f.id)?;
        out.write_u64::<BE>(f.size)?;
        out.write_u16::<BE>(f.name.len().try_into()?)?;
        out.extend_from_slice(f.name.as_bytes());
        ensure!(out.len() <= 65499, "DFile header exceeds UDP packet limit");
    }
    Ok(out)
}

pub fn parse_list(mut b: &[u8]) -> Result<Vec<Entry>> {
    let count = b.read_u16::<BE>()?;
    ensure!((1..=1024).contains(&count), "invalid DFile file count");
    let mut entries = Vec::new();
    let mut ids = std::collections::HashSet::new();
    for i in 1..=count {
        let id = match b.read_u16::<BE>()? {
            0 => i,
            n => n,
        };
        ensure!(ids.insert(id), "duplicate DFile ID");
        let size = b.read_u64::<BE>()?;
        ensure!(size <= MAX_FILE_SIZE, "DFile size exceeds 64 GiB");
        let n = b.read_u16::<BE>()? as usize;
        ensure!(n > 0 && n <= b.len(), "invalid DFile name length");
        entries.push(Entry {
            id,
            size,
            name: std::str::from_utf8(&b[..n])?.to_owned(),
        });
        b = &b[n..];
    }
    Ok(entries)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn captured_setting_and_list() {
        let frame = packet(SETTING, 0, &setting(1472));
        assert_eq!(frame, [8, 0, 0, 0, 0, 0, 0, 8, 5, 192, 0, 1, 0, 0, 0, 1]);
        assert!(decode(&frame[..15]).is_err());
        let entries = [Entry {
            id: 1,
            size: 148,
            name: "1.txt".into(),
        }];
        let payload = list(&entries).unwrap();
        assert_eq!(
            payload,
            b"\x00\x01\x00\x01\x00\x00\x00\x00\x00\x00\x00\x94\x00\x051.txt"
        );
        assert_eq!(parse_list(&payload).unwrap(), entries);
        for len in 0..payload.len() {
            assert!(parse_list(&payload[..len]).is_err());
        }
        let large = [Entry {
            id: 1,
            size: 6u64 << 30,
            name: "video.mp4".into(),
        }];
        let large_payload = list(&large).unwrap();
        assert_eq!(parse_list(&large_payload).unwrap(), large);
        let huge = [Entry {
            id: 1,
            size: MAX_FILE_SIZE + 1,
            name: "too_big.bin".into(),
        }];
        assert!(parse_list(&list(&huge).unwrap()).is_err());
    }
}
