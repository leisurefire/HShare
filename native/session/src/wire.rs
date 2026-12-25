// SPDX-License-Identifier: GPL-3.0-only
//! CCMP frames. EA quantities are little endian in groups of seven bits;
//! the high bit marks the final octet. BLE read boundaries are arbitrary.
use anyhow::{bail, ensure, Result};
use std::io::{self, Read};

pub fn ea(mut value: u32) -> Vec<u8> {
    let mut out = Vec::with_capacity(5);
    while value > 127 {
        out.push(value as u8 & 0x7f);
        value >>= 7;
    }
    out.push(value as u8 | 0x80);
    out
}

#[derive(Debug, PartialEq, Eq)]
pub enum WireError {
    More,
    Invalid,
}

impl std::fmt::Display for WireError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::More => f.write_str("ccmp: incomplete frame"),
            Self::Invalid => f.write_str("ccmp: invalid frame"),
        }
    }
}
impl std::error::Error for WireError {}

type Decoded<T> = std::result::Result<T, WireError>;

pub fn read_ea(bytes: &mut &[u8]) -> Decoded<u32> {
    let mut value = 0;
    for i in 0..5 {
        let (&b, tail) = bytes.split_first().ok_or(WireError::More)?;
        if i == 4 && b & 0x70 != 0 {
            return Err(WireError::Invalid);
        }
        *bytes = tail;
        value |= u32::from(b & 0x7f) << (7 * i);
        if b & 0x80 != 0 {
            return Ok(value);
        }
    }
    Err(WireError::Invalid)
}

pub fn tlv(tag: u32, data: &[u8]) -> Vec<u8> {
    let mut out = ea(tag);
    out.extend(ea(data.len() as u32));
    out.extend(data);
    out
}

pub fn take<'a>(buf: &mut &'a [u8], count: usize) -> Decoded<&'a [u8]> {
    let (value, rest) = buf.split_at_checked(count).ok_or(WireError::More)?;
    *buf = rest;
    Ok(value)
}

pub fn field<'a>(buf: &mut &'a [u8]) -> Decoded<&'a [u8]> {
    let len = read_ea(buf)?;
    take(buf, len as usize)
}

pub fn fields(mut buf: &[u8]) -> Decoded<Vec<(u32, &[u8])>> {
    let mut fields = Vec::new();
    while !buf.is_empty() {
        if fields.len() == 1024 {
            return Err(WireError::Invalid);
        }
        fields.push((read_ea(&mut buf)?, field(&mut buf)?));
    }
    Ok(fields)
}

pub fn first(buf: &[u8]) -> Result<(u32, &[u8])> {
    let values = fields(buf)?;
    if let Some(&item) = values.first() {
        Ok(item)
    } else {
        bail!("ccmp: missing command")
    }
}

pub fn find(buf: &[u8], tag: u32) -> Result<&[u8]> {
    for (t, data) in fields(buf)? {
        if t == tag {
            return Ok(data);
        }
    }
    bail!("ccmp: missing field {tag}")
}

fn crc16(bytes: &[u8]) -> u16 {
    let mut crc = 0u16;
    for &b in bytes {
        crc ^= b as u16;
        for _ in 0..8 {
            crc = (crc >> 1) ^ if crc & 1 != 0 { 0xa001 } else { 0 };
        }
    }
    crc
}

pub struct Frame {
    pub module: u32,
    pub flag: u32,
    pub meta: Vec<u8>,
    pub payload: Vec<u8>,
}
impl Frame {
    pub fn pack(&self) -> Result<Vec<u8>> {
        ensure!(
            self.payload.len() <= 1 << 20 && self.meta.len() <= 4096,
            "CCMP frame too large"
        );
        let mut out = vec![0x7f];
        out.extend(ea(self.module));
        out.extend(tlv(self.flag, &self.meta));
        out.extend(ea(self.payload.len() as u32));
        out.extend(&self.payload);
        out.extend(crc16(&out).to_le_bytes());
        Ok(out)
    }

    fn parse(all: &[u8]) -> Decoded<(Self, usize)> {
        let mut src = all;
        if take(&mut src, 1)? != [0x7f] {
            return Err(WireError::Invalid);
        }
        let module = read_ea(&mut src)?;
        let flag = read_ea(&mut src)?;
        let meta_len = read_ea(&mut src)?;
        if meta_len > 4096 {
            return Err(WireError::Invalid);
        }
        let meta = take(&mut src, meta_len as usize)?;
        let len = read_ea(&mut src)?;
        if len > 1 << 20 {
            return Err(WireError::Invalid);
        }
        let payload = take(&mut src, len as usize)?;
        let end = all.len() - src.len();
        if take(&mut src, 2)? != crc16(&all[..end]).to_le_bytes() {
            return Err(WireError::Invalid);
        }
        Ok((
            Self {
                module,
                flag,
                meta: meta.to_vec(),
                payload: payload.to_vec(),
            },
            end + 2,
        ))
    }
}

#[derive(Default)]
pub struct Frames(Vec<u8>);
impl Frames {
    pub fn read(&mut self, source: &mut impl Read) -> io::Result<Frame> {
        let mut tmp = [0u8; 4096];
        loop {
            let mut offset = 0;
            while let Some(skip) = self.0[offset..].iter().position(|&v| v == 0x7f) {
                offset += skip;
                match Frame::parse(&self.0[offset..]) {
                    Ok((frame, count)) => {
                        self.0.drain(..offset + count);
                        return Ok(frame);
                    }
                    Err(WireError::More) => break,
                    Err(WireError::Invalid) => offset += 1,
                }
            }
            if self.0.get(offset) != Some(&0x7f) {
                self.0.clear();
            } else if offset != 0 {
                self.0.drain(..offset);
            }
            let n = source.read(&mut tmp)?;
            if n == 0 {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "ccmp: connection closed",
                ));
            }
            self.0.extend(&tmp[..n]);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fields_and_constants() {
        for (value, expected) in [
            (0, "80"),
            (1, "81"),
            (33, "a1"),
            (158, "1e81"),
            (256, "0082"),
            (294, "2682"),
            (5220, "64a8"),
            (u32::MAX, "7f7f7f7f8f"),
        ] {
            let b = ea(value);
            assert_eq!(hex::encode(&b), expected);
            assert_eq!(read_ea(&mut &b[..]), Ok(value));
        }
        assert_eq!(crc16(b"123456789"), 0xbb3d);
        assert!(read_ea(&mut &[0, 0, 0, 0, 0xff][..]).is_err());
        assert!(field(&mut &[0x81][..]).is_err());
    }

    #[test]
    fn fragmented_and_corrupt() {
        let packet = Frame {
            module: 4,
            flag: 2,
            meta: vec![1; 18],
            payload: vec![3; 7777],
        }
        .pack()
        .unwrap();
        let mut corrupt = packet.clone();
        corrupt[10] ^= 1;
        let stream = [vec![9, 9, 9], corrupt, packet.clone(), packet].concat();
        let mut source = stream.as_slice();
        let mut frames = Frames::default();
        for _ in 0..2 {
            let f = frames.read(&mut source).unwrap();
            assert_eq!(f.payload, vec![3; 7777]);
            assert_eq!(f.module, 4);
        }
        assert!(frames.read(&mut source).is_err());
    }
}
