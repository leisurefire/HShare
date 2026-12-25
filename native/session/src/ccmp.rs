// SPDX-License-Identifier: GPL-3.0-only
//! The same CCMP channel runs on GATT and TCP. Each handshake has its
//! own nonce and session key. The radio identity is shared across both.
use crate::wire::{fields, find, first, tlv, Frame, Frames};
use aes::cipher::{AsyncStreamCipher, KeyIvInit};
use anyhow::{bail, ensure, Context, Result};
use hmac::{Hmac, Mac};
use hshare_lan::identity::{encrypt, peer_key, Identity};
use rand::{rngs::OsRng, RngCore};
use sha2::Sha256;
use std::io::{Read, Write};
use subtle::ConstantTimeEq;
use zeroize::Zeroizing;

pub const RESOURCE: u32 = 4;
pub const WIFI: u32 = 33;
const CONTROL: u32 = 0;
const PLAIN: u32 = 0;
const CFB: u32 = 1;
const SESSION: u32 = 2;
const VERSIONS: &[u8] = &[1, 2, 3, 4];
const CONTROL_KEY: &[u8] = &[
    0xd0, 0xbd, 0xf0, 0x01, 0xcd, 0xf8, 0x36, 0x39, 0x4b, 0x18, 0x21, 0x60, 0x6c, 0x58, 0xe3, 0xb8,
];

fn hmac(key: &[u8], data: &[u8]) -> Zeroizing<[u8; 32]> {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("any HMAC key size");
    mac.update(data);
    Zeroizing::new(mac.finalize().into_bytes().into())
}

type Key = Zeroizing<[u8; 32]>;

fn transform(f: &mut Frame, key: Option<&Key>, outgoing: bool) -> Result<()> {
    let data = &mut f.payload;
    match f.flag {
        PLAIN => (),
        CFB => {
            let salt = find(&f.meta, 1)?;
            ensure!(salt.len() == 8, "ccmp: bad salt");
            let h = hmac(CONTROL_KEY, salt);
            let k = (&h[..16]).into();
            let iv = (&h[16..]).into();
            if outgoing {
                cfb_mode::Encryptor::<aes::Aes128>::new(k, iv).encrypt(data);
            } else {
                cfb_mode::Decryptor::<aes::Aes128>::new(k, iv).decrypt(data);
            }
        }
        SESSION => {
            let key = key.context("ccmp: session not initialized")?;
            let iv = find(&f.meta, 1)?;
            ensure!(iv.len() == 16, "ccmp: bad IV");
            let k = hmac(&iv[..8], &key[..]);
            if outgoing {
                cfb_mode::Encryptor::<aes::Aes256>::new((&k[..]).into(), iv.into()).encrypt(data);
            } else {
                cfb_mode::Decryptor::<aes::Aes256>::new((&k[..]).into(), iv.into()).decrypt(data);
            }
        }
        _ => bail!("ccmp: invalid encryption mode"),
    }
    Ok(())
}

pub struct Channel<S> {
    pub stream: S,
    reader: Frames,
    flag: u32,
    key: Option<Key>,
    pub peer_summary: String,
    pub peer_public: Vec<u8>,
    pub peer_version: u8,
    mac: String,
}

fn summary(data: &[u8]) -> String {
    String::from_utf8_lossy(data)
        .trim_end_matches('\0')
        .trim()
        .to_owned()
}

impl<S: Read + Write> Channel<S> {
    pub fn new(stream: S, mac: &str) -> Self {
        Self {
            stream,
            reader: Frames::default(),
            flag: PLAIN,
            key: None,
            peer_summary: String::new(),
            peer_public: Vec::new(),
            peer_version: 0,
            mac: if mac.is_empty() {
                "00:00:00:00:00:00"
            } else {
                mac
            }
            .into(),
        }
    }

    fn write(&mut self, module: u32, flag: u32, payload: Vec<u8>) -> Result<()> {
        let meta = if flag == PLAIN {
            vec![]
        } else {
            let mut salt = [0u8; 16];
            OsRng.try_fill_bytes(&mut salt)?;
            tlv(1, &salt[..if flag == CFB { 8 } else { 16 }])
        };
        let mut frame = Frame {
            module,
            flag,
            meta,
            payload,
        };
        transform(&mut frame, self.key.as_ref(), true)?;
        self.stream.write_all(&frame.pack()?)?;
        Ok(())
    }
    pub fn send(&mut self, module: u32, payload: Vec<u8>) -> Result<()> {
        self.write(module, self.flag, payload)
    }
    fn read(&mut self) -> Result<Frame> {
        let mut f = self.reader.read(&mut self.stream)?;
        transform(&mut f, self.key.as_ref(), false)?;
        Ok(f)
    }
    fn control(&mut self) -> Result<Frame> {
        let f = self.read()?;
        ensure!(f.module == CONTROL, "ccmp: expected control packet");
        Ok(f)
    }
    pub fn recv(&mut self) -> Result<(u32, Vec<u8>)> {
        loop {
            let f = self.read()?;
            match f.module {
                CONTROL => {
                    if let Ok(items) = fields(&f.payload) {
                        if items.iter().any(|(tag, _)| *tag == 7) {
                            self.send(CONTROL, tlv(8, self.mac.as_bytes()))?;
                        }
                    }
                }
                RESOURCE if matches!(first(&f.payload), Ok((5, _))) => {
                    self.send(RESOURCE, tlv(5, &[]))?;
                }
                _ => return Ok((f.module, f.payload)),
            }
        }
    }

    pub fn initiate(&mut self, id: &Identity, local: &str) -> Result<()> {
        let intro = [tlv(1, &[4]), tlv(3, local.as_bytes()), tlv(5, &[2])].concat();
        self.write(CONTROL, PLAIN, intro)?;
        for (tag, value) in fields(&self.control()?.payload)? {
            match tag {
                2 => self.peer_version = value.first().copied().unwrap_or_default(),
                4 => self.peer_summary = summary(value),
                _ => (),
            }
        }
        self.write(CONTROL, CFB, tlv(11, VERSIONS))?;
        self.control()?;
        self.write(CONTROL, CFB, tlv(9, &id.public))?;
        self.peer_public = find(&self.control()?.payload, 10)?.to_vec();
        let peer = peer_key(&self.peer_public)?;
        let mut challenge = Zeroizing::new([0u8; 16]);
        OsRng.try_fill_bytes(&mut challenge[..])?;
        self.write(
            CONTROL,
            CFB,
            tlv(13, &encrypt(&peer, &challenge[..], true)?),
        )?;
        let packet = self.control()?;
        let opened = Zeroizing::new(id.decrypt(find(&packet.payload, 14)?, true)?);
        ensure!(
            opened.len() == 48 && bool::from(opened[32..].ct_eq(&challenge[..])),
            "ccmp: challenge mismatch"
        );
        self.key = Some(Zeroizing::new(opened[..32].try_into()?));
        self.flag = SESSION;
        Ok(())
    }

    /// HONOR generally sends version, summary and flag together. Huawei
    /// may deliver them as separate plaintext frames before key exchange.
    pub fn respond(&mut self, id: &Identity, local: &str) -> Result<()> {
        let mut negotiated = false;
        for _ in 0..24 {
            let frame = self.control()?;
            let values = fields(&frame.payload)?;
            let mut mode = if frame.flag == PLAIN && values.len() == 1 {
                PLAIN
            } else {
                CFB
            };
            let mut reply = Vec::new();
            for (tag, value) in values {
                match tag {
                    1 => {
                        self.peer_version = value.first().copied().unwrap_or_default();
                        reply.extend(tlv(2, &[4]));
                    }
                    3 => {
                        self.peer_summary = summary(value);
                        reply.extend(tlv(4, local.as_bytes()));
                    }
                    5 => {
                        negotiated = true;
                        mode = CFB;
                        reply.extend(tlv(6, &[value.first().copied().unwrap_or(2)]));
                    }
                    11 => {
                        mode = CFB;
                        reply.extend(tlv(12, VERSIONS));
                    }
                    9 => {
                        peer_key(value)?;
                        self.peer_public = value.to_vec();
                        mode = CFB;
                        reply.extend(tlv(10, &id.public));
                    }
                    13 => {
                        let peer = peer_key(&self.peer_public)?;
                        let nonce = Zeroizing::new(id.decrypt(value, true)?);
                        ensure!(nonce.len() == 16, "ccmp: bad nonce length");
                        let mut opened = Zeroizing::new([0u8; 48]);
                        OsRng.try_fill_bytes(&mut opened[..32])?;
                        opened[32..].copy_from_slice(&nonce);
                        self.write(CONTROL, CFB, tlv(14, &encrypt(&peer, &opened[..], true)?))?;
                        self.key = Some(Zeroizing::new(opened[..32].try_into()?));
                        self.flag = SESSION;
                        self.send(CONTROL, tlv(7, self.mac.as_bytes()))?;
                        return Ok(());
                    }
                    7 => reply.extend(tlv(8, self.mac.as_bytes())),
                    _ => (),
                }
            }
            if !reply.is_empty() {
                self.write(CONTROL, mode, reply)?;
            }
            if negotiated && (1..4).contains(&self.peer_version) {
                self.flag = CFB;
                return Ok(());
            }
        }
        bail!("ccmp: handshake did not complete within 24 frames")
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{
        net::{TcpListener, TcpStream},
        thread,
        time::Duration,
    };

    fn pair() -> Result<(Channel<TcpStream>, Channel<TcpStream>)> {
        let listener = TcpListener::bind("127.0.0.1:0")?;
        let a = TcpStream::connect(listener.local_addr()?)?;
        let b = listener.accept()?.0;
        for stream in [&a, &b] {
            stream.set_read_timeout(Some(Duration::from_secs(10)))?;
        }
        Ok((
            Channel::new(a, "02:00:00:00:00:01"),
            Channel::new(b, "02:00:00:00:00:02"),
        ))
    }

    #[test]
    fn ccmp_over_tcp() -> Result<()> {
        let a = Identity::generate()?;
        let b = Identity::generate()?;
        let (mut client, mut server) = pair()?;
        let receiver = thread::spawn(move || -> Result<()> {
            server.respond(&b, "1122334455AA")?;
            assert_eq!(server.peer_summary, "7E91A9A914DD");
            let (module, msg) = server.recv()?;
            assert_eq!((module, msg), (RESOURCE, tlv(3, b"DTCP:Cmd")));
            server.send(WIFI, tlv(3, &[9; 73]))?;
            Ok(())
        });
        client.initiate(&a, "7E91A9A914DD")?;
        assert_eq!(client.peer_summary, "1122334455AA");
        client.send(RESOURCE, tlv(3, b"DTCP:Cmd"))?;
        assert_eq!(client.recv()?, (WIFI, tlv(3, &[9; 73])));
        receiver.join().unwrap()
    }

    #[test]
    fn legacy_sequential() -> Result<()> {
        let id = Identity::generate()?;
        let (mut client, mut server) = pair()?;
        let receiver = thread::spawn(move || -> Result<()> {
            server.respond(&id, "1122334455AA")?;
            assert_eq!(server.flag, CFB);
            Ok(())
        });
        for (tag, bytes, mode) in [
            (1, &[3u8][..], PLAIN),
            (3, b"7E91A9A914DD", PLAIN),
            (5, &[0], CFB),
        ] {
            client.write(CONTROL, PLAIN, tlv(tag, bytes))?;
            let frame = client.control()?;
            assert_eq!(frame.flag, mode);
            assert_eq!(first(&frame.payload)?.0, tag + 1);
        }
        receiver.join().unwrap()
    }
}
