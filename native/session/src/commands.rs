// SPDX-License-Identifier: GPL-3.0-only
//! CCMP ResourceCommand and Wi-Fi Direct command payloads.
use crate::wire::{ea, field, fields, read_ea, take, tlv};
use anyhow::{bail, ensure, Context, Result};
use hshare_radio::P2pInfo;
use std::net::Ipv4Addr;

#[derive(Default, Debug)]
pub struct Ability {
    pub business: u32,
    pub kind: u32,
    pub channel: u32,
    pub go: bool,
    pub gc: bool,
    pub band5: bool,
    pub band5_p2: bool,
    pub rsdb: bool,
    pub frequency: u32,
    pub role: u32,
    pub group_freq: u32,
    pub huawei: bool,
    pub summary: String,
}
impl Ability {
    /// A classic negotiation has one header field. HarmonyOS v5 adds a
    /// business pair. Match a complete list of channels before choosing.
    pub fn parse(bytes: &[u8]) -> Result<Self> {
        for count in [1, 3, 2, 4] {
            let mut rest = bytes;
            let mut headers = [0; 4];
            for h in &mut headers[..count] {
                *h = read_ea(&mut rest)?;
            }
            let Ok(channels) = fields(rest) else { continue };
            if channels.iter().any(|(_, body)| body.is_empty())
                || !channels.iter().any(|(tag, _)| *tag == 3)
            {
                continue;
            }
            let mut result = Self {
                business: if count == 2 || count == 3 {
                    headers[0]
                } else {
                    0
                },
                kind: if count == 3 { headers[1] } else { 0 },
                channel: if count == 4 {
                    headers[0]
                } else {
                    headers[count - 1]
                },
                ..Self::default()
            };
            for (tag, body) in channels {
                if tag == 3 {
                    result.parse_caps(body)?;
                }
            }
            return Ok(result);
        }
        bail!("ccmp: missing P2P ability")
    }

    fn parse_caps(&mut self, mut body: &[u8]) -> Result<()> {
        while !body.is_empty() {
            let tag = read_ea(&mut body)?;
            match tag {
                13 => {
                    let data = if body.first().is_some_and(|v| *v < 128) {
                        let len = take(&mut body, 1)?[0];
                        take(&mut body, len as usize)?
                    } else {
                        field(&mut body)?
                    };
                    if data.len() >= 6 {
                        self.summary = hex::encode_upper(&data[..6]);
                    }
                }
                0x77 | 0x78 => {
                    field(&mut body)?;
                }
                _ => {
                    let v = read_ea(&mut body)?;
                    match tag {
                        1 => self.go = v != 0,
                        2 => self.gc = v != 0,
                        3 => self.band5 = v != 0,
                        4 => self.band5_p2 = v != 0,
                        6 => self.rsdb = v != 0,
                        7 => self.frequency = v,
                        9 => self.role = v,
                        11 => self.group_freq = v,
                        12 => self.huawei |= v != 0,
                        15 => self.huawei |= v == 1,
                        _ => (),
                    }
                }
            }
        }
        Ok(())
    }

    pub fn response(&self, role: u8, freq: u32) -> Vec<u8> {
        let params = [vec![role], ea(freq), ea(3), ea(0)].concat();
        tlv(2, &[ea(self.channel), ea(1), tlv(3, &params)].concat())
    }
}

pub struct SocketRequest<'a> {
    business: u32,
    kind: u32,
    pub tag: &'a str,
    channel: u32,
}
impl<'a> SocketRequest<'a> {
    pub fn parse(mut value: &'a [u8]) -> Result<Self> {
        let business = read_ea(&mut value)?;
        let kind = read_ea(&mut value)?;
        let tag = std::str::from_utf8(field(&mut value)?)?;
        let channel = read_ea(&mut value)?;
        Ok(Self {
            business,
            kind,
            tag,
            channel,
        })
    }
    pub fn request(tag: &str) -> Vec<u8> {
        tlv(
            3,
            &[
                ea(1),
                ea(1),
                ea(tag.len() as u32),
                tag.as_bytes().to_vec(),
                ea(3),
                ea(0),
            ]
            .concat(),
        )
    }
    pub fn response(&self, port: u16) -> Vec<u8> {
        tlv(
            4,
            &[
                ea(u32::from(port == 0)),
                ea(port.into()),
                ea(self.business.max(1)),
                ea(self.kind.max(1)),
                ea(self.tag.len() as u32),
                self.tag.as_bytes().to_vec(),
                ea(if self.channel == 0 { 3 } else { self.channel }),
                ea(0),
            ]
            .concat(),
        )
    }
    pub fn port(mut bytes: &[u8], tag: &str) -> Result<u16> {
        let result = read_ea(&mut bytes)?;
        let port = u16::try_from(read_ea(&mut bytes)?)?;
        ensure!(
            result == 0 && port != 0,
            "socket create {tag} failed (result {result}, port {port})"
        );
        read_ea(&mut bytes)?;
        read_ea(&mut bytes)?;
        let reply_tag = field(&mut bytes)?;
        ensure!(
            reply_tag.is_empty() || reply_tag == tag.as_bytes(),
            "ccmp: unexpected socket tag"
        );
        Ok(port)
    }
}

// Credentials only travel inside the negotiated control channel.
pub struct Credentials<'a> {
    pub go: Ipv4Addr,
    pub ssid: &'a str,
    pub password: &'a str,
    pub port: u16,
}
impl<'a> Credentials<'a> {
    pub fn encode(go: &P2pInfo, port: u16, huawei: bool) -> Vec<u8> {
        let a = if huawei { "" } else { "\n1" };
        let b = if huawei { "" } else { "##0" };
        let text = format!(
            "{}##{}\n{}\n{}\n{}{a}##version:3##{port}{b}",
            go.go_ip,
            go.ssid,
            go.p2p_mac.to_ascii_lowercase(),
            go.passphrase,
            go.freq
        );
        tlv(3, text.as_bytes())
    }
    pub fn parse(bytes: &'a [u8]) -> Result<Self> {
        let mut parts = std::str::from_utf8(bytes)?.trim().split("##");
        let go = parts
            .next()
            .context("missing peer address")?
            .trim()
            .parse()?;
        let mut lines = parts.next().context("missing GO credentials")?.lines();
        let ssid = lines.next().context("missing SSID")?.trim();
        lines.next().context("missing BSSID")?;
        let password = lines.next().context("missing passphrase")?.trim();
        lines
            .next()
            .context("missing frequency")?
            .trim()
            .parse::<u32>()?;
        parts.next().context("missing GO version")?;
        let port = parts
            .next()
            .context("missing peer port")?
            .trim()
            .parse::<u16>()?;
        ensure!(
            port != 0 && !ssid.is_empty() && !password.is_empty(),
            "invalid Wi-Fi Direct credentials"
        );
        Ok(Self {
            go,
            ssid,
            password,
            port,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::wire::first;

    #[test]
    fn harmony_v5_capabilities() -> Result<()> {
        let bytes=hex::decode("e56d15868383b08e808f81818082808381848186818c7fbf857f838764a889808b808a80918192808d0d1122334455aa45423937393680")?;
        let ab = Ability::parse(&bytes)?;
        assert_eq!((ab.business, ab.kind, ab.channel), (101, 101101, 3));
        assert!(ab.huawei && ab.band5 && ab.band5_p2 && ab.rsdb);
        assert_eq!(ab.summary, "1122334455AA");
        assert_eq!(ab.frequency, 5220);
        Ok(())
    }

    #[test]
    fn classic_caps_and_sockets() -> Result<()> {
        let ab = Ability::parse(&[0x83, 0x83, 0x84, 0x81, 0x81, 0x82, 0x81])?;
        assert!(ab.go && ab.gc && !ab.huawei);
        assert_eq!(hex::encode(ab.response(2, 5220)), "8289838183850264a88380");
        let command = SocketRequest::request("DTCP:Cmd");
        let req = SocketRequest::parse(first(&command)?.1)?;
        assert_eq!(req.tag, "DTCP:Cmd");
        assert_eq!(
            SocketRequest::port(first(&req.response(57849))?.1, req.tag)?,
            57849
        );
        assert!(SocketRequest::port(first(&req.response(0))?.1, req.tag).is_err());
        Ok(())
    }

    #[test]
    fn honor_and_huawei_networks() -> Result<()> {
        let info = P2pInfo {
            go_ip: "192.168.49.1".into(),
            ssid: "DIRECT-AB-Phone".into(),
            p2p_mac: "AA:BB:CC:DD:EE:FF".into(),
            passphrase: "pass1234".into(),
            freq: 5180,
            ..Default::default()
        };
        for huawei in [true, false] {
            let packet = Credentials::encode(&info, 57849, huawei);
            let (_, s) = first(&packet)?;
            assert_eq!(s.ends_with(b"##0"), !huawei);
            assert!(std::str::from_utf8(s)?.contains("\naa:bb:cc:dd:ee:ff\n"));
            let link = Credentials::parse(s)?;
            assert_eq!(link.port, 57849);
            assert_eq!(link.ssid, info.ssid);
            assert_eq!(link.password, info.passphrase);
        }
        Ok(())
    }
}
