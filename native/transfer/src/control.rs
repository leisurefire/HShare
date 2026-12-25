//! Original honshare LAN control channel. The established X25519 exchange,
//! CFB128 and HMAC wire format must remain interoperable with Go peers.
use aes::{
    cipher::{AsyncStreamCipher, KeyIvInit},
    Aes256,
};
use anyhow::{anyhow, ensure, Result};
use byteorder::{BigEndian as BE, ReadBytesExt, WriteBytesExt};
use ring::{
    agreement::{self, EphemeralPrivateKey, UnparsedPublicKey, X25519},
    hmac,
    rand::{SecureRandom, SystemRandom},
};
use serde_json::Value;
use std::{
    io::{Read, Write},
    net::TcpStream,
    time::Duration,
};

pub(crate) const CHECK: u16 = 16;
pub(crate) const CONNECT: u16 = 1;
pub(crate) const ACCEPT: u16 = 2;
pub(crate) const READY: u16 = 4;
pub(crate) const DATA: u16 = 7;
pub(crate) const DATA_OK: u16 = 8;
pub(crate) const REJECT: u16 = 9;
pub(crate) const CLOSE: u16 = 11;

pub(crate) struct Channel {
    stream: TcpStream,
    sender: u8,
    tx: u32,
    rx: u32,
    key: [u8; 32],
    base: [u8; 16],
}

fn secure<T>(res: Result<T, ring::error::Unspecified>) -> Result<T> {
    res.map_err(|_| anyhow!("honshare key exchange failed"))
}

fn mac(key: &[u8], data: &[u8]) -> hmac::Tag {
    hmac::sign(&hmac::Key::new(hmac::HMAC_SHA256, key), data)
}

fn verify(key: &[u8], data: &[u8], tag: &[u8]) -> Result<()> {
    hmac::verify(&hmac::Key::new(hmac::HMAC_SHA256, key), data, tag)
        .map_err(|_| anyhow!("honshare authentication failed"))
}

fn read_handshake(stream: &mut TcpStream, len: usize) -> Result<Vec<u8>> {
    let n = stream.read_u32::<BE>()? as usize;
    ensure!(n == len, "invalid honshare handshake length");
    let mut bytes = vec![0; n];
    stream.read_exact(&mut bytes)?;
    Ok(bytes)
}

fn send_handshake(stream: &mut TcpStream, data: &[u8]) -> Result<()> {
    stream.write_u32::<BE>(data.len() as u32)?;
    stream.write_all(data)?;
    Ok(())
}

impl Channel {
    pub fn handshake(mut stream: TcpStream, initiator: bool) -> Result<Self> {
        stream.set_nonblocking(false)?;
        stream.set_nodelay(true)?;
        stream.set_read_timeout(Some(Duration::from_secs(10)))?;
        stream.set_write_timeout(Some(Duration::from_secs(10)))?;
        let rng = SystemRandom::new();
        let private = secure(EphemeralPrivateKey::generate(&X25519, &rng))?;
        let public = secure(private.compute_public_key())?;
        let (hello, mut ack) = if initiator {
            let mut hello = [0u8; 80];
            hello[..32].copy_from_slice(public.as_ref());
            secure(rng.fill(&mut hello[32..]))?;
            send_handshake(&mut stream, &hello)?;
            (hello.to_vec(), read_handshake(&mut stream, 96)?)
        } else {
            (read_handshake(&mut stream, 80)?, public.as_ref().to_vec())
        };
        let peer =
            UnparsedPublicKey::new(&X25519, if initiator { &ack[..32] } else { &hello[..32] });
        let binding = [&hello[48..], &ack[..32]].concat();
        let root = secure(agreement::agree_ephemeral(private, &peer, |secret| {
            mac(
                secret,
                &[&b"honshare-root"[..], binding.as_slice()].concat(),
            )
        }))?;
        let key: [u8; 32] = mac(root.as_ref(), b"honshare-session")
            .as_ref()
            .try_into()?;
        let base = mac(root.as_ref(), b"honshare-iv").as_ref()[..16].try_into()?;
        if initiator {
            verify(&key, &binding, &ack[32..64])?;
            verify(&key, b"honshare", &ack[64..])?;
        } else {
            ack.extend_from_slice(mac(&key, &binding).as_ref());
            ack.extend_from_slice(mac(&key, b"honshare").as_ref());
            send_handshake(&mut stream, &ack)?;
        }
        Ok(Self {
            stream,
            sender: if initiator { 1 } else { 2 },
            tx: 0,
            rx: 0,
            key,
            base,
        })
    }

    fn iv(&self, seq: u32, dir: u8) -> [u8; 16] {
        let mut iv = self.base;
        iv[11] ^= dir;
        for (b, mask) in iv[12..].iter_mut().zip(seq.to_be_bytes()) {
            *b ^= mask;
        }
        iv
    }

    pub fn send(&mut self, kind: u16, body: &[u8]) -> Result<()> {
        ensure!(body.len() <= (16 << 20) - 34, "control message too large");
        let mut record = Vec::with_capacity(7 + body.len() + 32);
        record.write_u32::<BE>(self.tx)?;
        record.push(self.sender);
        record.write_u16::<BE>(kind)?;
        record.extend_from_slice(body);
        let iv = self.iv(self.tx, self.sender);
        cfb_mode::Encryptor::<Aes256>::new((&self.key).into(), (&iv).into())
            .encrypt(&mut record[5..]);
        let tag = mac(&self.key, &record);
        record.extend_from_slice(tag.as_ref());
        self.stream.write_u32::<BE>((record.len() - 5) as u32)?;
        self.stream.write_all(&record[..4])?;
        self.stream.write_all(&record[5..])?;
        self.tx = self
            .tx
            .checked_add(1)
            .ok_or_else(|| anyhow!("control sequence exhausted"))?;
        Ok(())
    }

    pub fn json(&mut self, kind: u16, value: Value) -> Result<()> {
        self.send(kind, &serde_json::to_vec(&value)?)
    }

    pub fn expect(&mut self, kind: u16, secs: u64) -> Result<Vec<u8>> {
        self.stream
            .set_read_timeout(Some(Duration::from_secs(secs)))?;
        let n = self.stream.read_u32::<BE>()? as usize;
        ensure!(
            (34..=16 << 20).contains(&n),
            "invalid control record length"
        );
        let seq = self.stream.read_u32::<BE>()?;
        ensure!(seq == self.rx, "unexpected control sequence");
        let dir = 3 - self.sender;
        let mut record = vec![0; 5 + n];
        record[..4].copy_from_slice(&seq.to_be_bytes());
        record[4] = dir;
        self.stream.read_exact(&mut record[5..])?;
        let (signed, tag) = record.split_at_mut(5 + n - 32);
        verify(&self.key, signed, tag)?;
        let iv = self.iv(seq, dir);
        cfb_mode::Decryptor::<Aes256>::new((&self.key).into(), (&iv).into())
            .decrypt(&mut signed[5..]);
        self.rx = self
            .rx
            .checked_add(1)
            .ok_or_else(|| anyhow!("control sequence exhausted"))?;
        let actual = u16::from_be_bytes([signed[5], signed[6]]);
        ensure!(actual != REJECT, "receiver rejected transfer");
        ensure!(
            actual == kind,
            "expected control type {kind}, received {actual}"
        );
        Ok(signed[7..].to_vec())
    }
}

fn tlv(out: &mut Vec<u8>, tag: u8, value: &[u8]) {
    out.push(tag);
    let mut n = value.len();
    while n >= 128 {
        out.push((n as u8) | 128);
        n >>= 7;
    }
    out.push(n as u8);
    out.extend_from_slice(value);
}

pub fn abilities(config: &Value, error: bool) -> Vec<u8> {
    let mut out = Vec::new();
    for (tag, k) in [(0, "summary"), (2, "nickname"), (3, "device")] {
        tlv(&mut out, tag, config[k].as_str().unwrap_or("").as_bytes());
    }
    tlv(&mut out, 5, &[3]); // WiFi and P2P
    tlv(&mut out, 6, &[u8::from(error)]);
    tlv(&mut out, 7, b"Windows");
    out
}

/// Unsigned LEB128 length, little-endian minimal numeric fields. The protocol
/// bounds each value at 16 KiB, so no valid length needs more than three bytes.
pub fn capability(mut bytes: &[u8]) -> Result<(String, u8, u16)> {
    let (mut id, mut channels, mut flags) = (None, None, None);
    while !bytes.is_empty() {
        let tag = bytes.read_u8()?;
        let mut length = 0;
        for shift in [0, 7, 14] {
            let byte = bytes.read_u8()?;
            length |= ((byte & 127) as usize) << shift;
            if byte < 128 {
                break;
            }
            ensure!(shift != 14, "overlong capability field");
        }
        ensure!(
            length <= 16384 && length <= bytes.len(),
            "invalid capability length"
        );
        let (value, remaining) = bytes.split_at(length);
        bytes = remaining;
        match tag {
            0 => id = Some(std::str::from_utf8(value)?.to_owned()),
            5 if (1..=8).contains(&length) => channels = Some(value[0]),
            6 if (1..=8).contains(&length) => {
                flags = Some(u16::from_le_bytes([
                    value[0],
                    value.get(1).copied().unwrap_or(0),
                ]))
            }
            _ => (),
        }
    }
    match (id, channels, flags) {
        (Some(id), Some(c), Some(f)) => Ok((id, c, f)),
        _ => anyhow::bail!("incomplete peer capability"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn tlv_long_name_and_invalid_lengths() {
        let config =
            serde_json::json!({"summary":"abcd","nickname":"测试".repeat(80),"device":"test"});
        let mut bytes = abilities(&config, false);
        tlv(&mut bytes, 99, b"ignored");
        assert_eq!(capability(&bytes).unwrap(), ("abcd".into(), 3, 0));
        bytes.extend_from_slice(&[9, 0x80, 0x80, 0x80, 0]);
        assert!(capability(&bytes).is_err());
        assert!(capability(&[0, 2, 1]).is_err());
        assert!(capability(&[0, 0]).is_err());
    }
}
