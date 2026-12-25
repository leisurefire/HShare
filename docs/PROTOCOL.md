# HONOR Share & Huawei Share — Multi-Layer Wire Protocol Specification

This document describes the wire protocols implemented by `honshare` for interoperability with **HONOR Share (MagicOS)** and **Huawei Share (HarmonyOS)** devices, as well as the `honshare` LAN direct protocol.

---

## 1. End-to-End Transfer Architecture

The following sequence shows a BLE-negotiated transfer with the PC as group owner. The Rust sender can skip link setup when it uniquely matches a local peer by identifier and both DTCP and DFile ports are present. A failed TCP dial permits fallback to BLE. Once the session starts, rejection or failure does not trigger a second request.

The desktop **Same WLAN** mode uses [a separate Rust implementation](../native/lan) adapted from NekoDrop. It is distinct from both this local route and the PC-to-PC protocol in section 8.

```text
1. Discovery       BLE legacy multi-adv (0x027D / 0x09C6 MfgData + 0xFE35 ScanRsp)
                   + optional LAN CoAP (UDP 5684 / 5700) for full name/IP correlation
2. BLE Control     BLE GATT Service 0xFE35 (Write 0x2A00, Notify 0x2A01)
                   carrying encrypted CCMP v4/v5 frames (RSA-2048 OAEP + AES-256-CFB)
3. Link Setup      CCMP ModResource (4) NegoReq + ModWifiP2p (33) SendGcInfo
                   -> PC starts Wi-Fi Direct Legacy AP Group Owner (192.168.137.1)
4. P2P Control     TCP CCMP v4/v5 over Wi-Fi Direct link
                   -> ModResource SocketCreateReq allocates DTCP:Cmd and DTCP:Data ports
5. Session Setup   DTCP:Cmd (newline ASCII) + DTCP:Data (big-endian binary preview + avatar)
6. Bulk Transfer   DFile UDP (UDP 63127) with type-5 selective block retransmission
```

---

## 2. Layer 1: BLE Discovery Advertising

### 2.1 Identifiers & Service UUIDs

- **Manufacturer Company IDs**: `0x027D` (Huawei — shared across Huawei Share and HONOR Share discovery), `0x09C6` (HONOR).
- **16-bit Service UUID**: `0xFE35` (used both in `AD Type 0x16` Service Data inside `SCAN_RSP` and as the GATT control service).
- **GATT Characteristics under `0xFE35`**:
  - `0x2A00`: Client-to-Server write channel (`Write` / `WriteWithoutResponse`).
  - `0x2A01`: Server-to-Client notification channel (`Notify` / `Indicate`).
  - `0x2A02` / `0x2A03`: Secondary write/notify pair (registered for compatibility).

### 2.2 Compact Advertisement TLV Encoding

Payload fields inside `0x0E`, `0x0F`, `0x1E`, `0x1F`, and `0x2F` use a 1-byte compact header:

```text
byte 0:  [ type (bits 7..5, 0..7) | length (bits 4..0, 0..31) ]
bytes 1..length: value
```

| Type | Meaning |
| --- | --- |
| `0` | 6-byte device summary (`12` uppercase hex chars) |
| `1` | Account hash |
| `2` | Short nickname (UTF-8) |
| `3` | Bluetooth / display device name (UTF-8) |
| `4` | Capability / ability bytes |
| `7` | 20-byte RSA public-key `DeviceHash` |

### 2.3 Primary Discovery Frame (`0x0E` in `ADV_IND`, `0x0F` in `SCAN_RSP`)

**`ADV_IND` Manufacturer Data (`0xFF`, Company `0x027D`):**

```text
[0x0E] [flagsHi] [flagsLo] [businessData (6 bytes)] [TLV 0: 0x06 + 6B summary]
```

- **Capability Flags (`flagsHi << 8 | flagsLo`)**:
  - `0x5389`: HONOR Share PC profile (device type PC, `nearbyVer = 9`).
  - `0x53F8`: Huawei Share PC profile (device type PC, 5 GHz + NoGC full capability bits `0xF8`).
  - `0x5289`: Huawei Share legacy PC profile.
  - `0x9080` / `0x9000`: HarmonyOS / Huawei phone profile.
- **Business Data (6 bytes)**:
  - `01 00 01 01 00 01`: Publish + Subscribe (active receiver & scanner).
  - `00 00 00 01 00 01`: Publish-only (waiting to receive).

**`SCAN_RSP` Service Data (`0x16`, UUID `0xFE35`):**
- HONOR profile: `[0x0F] [TLV3: (3<<5)|len | btName UTF-8]`
- Huawei / Dual profile: `[0x0F] [optional TLV2: distinct sharing nickname] [TLV3: device name]`, capped at 27 bytes so the full `0x16` AD section fits within a 31-byte legacy `SCAN_RSP` packet.

### 2.4 Secure Discovery & Correlation Frames (`0x1F`/`0x2F` and `0x1E`)

`DeviceHash` (20 bytes) is computed from the peer's X.509 SubjectPublicKeyInfo DER RSA-2048 public key:

```text
DeviceHash = HMAC-SHA256(key = rsaPubDER[0:16], msg = rsaPubDER)[0:20]
```

- **Slot 1 (`0x1F` + `0x2F`)**:
  - `ADV_IND` (`0x027D`): `[0x1F] [0xF4 (type=7, len=20)] [20-byte DeviceHash]`
  - `SCAN_RSP` (`0xFE35`): `[0x2F] [0x03 0x00 0x03] [6-byte summary] [3-byte CRC/salt]`
- **Slot 2 (`0x1E`, Huawei Share / Dual profile)**:
  - `ADV_IND` (`0x027D`): `[0x1E] [0xF4 (type=7, len=20)] [20-byte DeviceHash]`

### 2.5 Multi-Slot Advertising & Windows Constraints

- HarmonyOS / MagicOS phones require connectable legacy `ADV_IND` (`0x027D`) paired with `SCAN_RSP` (`0xFE35`) on the same Bluetooth address (`Public` MAC matching GATT `0xFE35`).
- Standard Windows WinRT `BluetoothLEAdvertisementPublisher` only emits non-connectable `ADV_NONCONN_IND` without custom `SCAN_RSP`, while `GattServiceProvider` limits custom service data and does not attach arbitrary `0x027D` manufacturer data.
- Native advertising backends are `intel-ioctl`, `realtek-ioctl`, `qualcomm-hci` and `mediatek-ioctl`. After a GATT connection, the node can re-arm their advertising slots. `realtek-dll` is an optional separate backend. Check that GATT is registered and advertising slots were started before reporting success.

---

## 3. Layer 2: LAN CoAP Discovery (UDP 5684 / 5700)

Nearby HarmonyOS / HONOR devices on the same LAN broadcast CoAP JSON discovery frames on UDP **5684** (device discovery) and UDP **5700** (share discovery).

- Payload carries `deviceName`, `deviceId` (UDID), `wlanIp`, `coapPort`, `capabilityBitmap`, and `extendServiceData` (which includes `summary:<40-hex DeviceHash>`).
- `honshare` correlates BLE advertisements (whose 24-byte `0x0F` names may be truncated with `"..."`) with CoAP LAN records using `DeviceHash`, `BLESummary`, `UDID`, and prefix matching to display full untruncated device names and enable multi-transport routing (`ble+lan`).

---

## 4. Layer 3: CCMP v4/v5 Control Channel

CCMP runs identically over **BLE GATT (`2A00`/`2A01`)** and over the **Wi-Fi Direct P2P TCP** control socket.

### 4.1 Wire Framing & EA Varints

Every CCMP frame begins with `0x7F`:

```text
[0x7F] [ver(EA)] [module(EA)] [flags(EA)] [encHeader...] [payloadLen(EA)] [payload...] [CRC-16/IBM (2B BE)]
```

- **EA Varint**: 7 bits per byte, LSB-first; MSB (`0x80`) is `0` on continuation bytes and `1` on the **final** byte (e.g., `0 -> 0x80`, `1 -> 0x81`, `4 -> 0x84`).
- **CRC-16/IBM**: Computed over the frame body excluding sync byte and CRC trailer (polynomial `0xA001`, init `0x0000`).

### 4.2 Encryption Modes

| `encFlag` | Header | Key Derivation & Cipher |
| --- | --- | --- |
| `0` (`EncPlain`) | `80 80` | Unencrypted (initial version/summary/encFlag negotiation) |
| `1` (`EncCFB`) | `81 8a 81 88 <8B salt>` | `K = HMAC-SHA256(RootKey, salt)[0:16]`, `IV = SHA256(salt)[0:16]`, AES-128-CFB128 |
| `2` (`EncSession`) | `82 92 81 90 <16B IV>` | `K = HMAC-SHA256(IV[0:8], sessionAesKey)`, AES-256-CFB128 |

### 4.3 Handshake State Machine (`ModControl = 0`)

Payload is a sequence of EA-encoded TLVs `[tag(EA)][len(EA)][value]`:

1. **Capabilities & Identity (`EncPlain`)**:
   - Initiator sends `TagVersionReq(1)` (`0x04` or `0x05`), `TagSummaryReq(3)` (12-ASCII summary), `TagEncryptFlagReq(5)` (`0x02`).
   - Responder accepts **both** combined multi-TLV frames (`[1,3,5] -> [2,4,6]`) and sequential single-TLV frames (`1->2`, `3->4`, `5->6`) for full HONOR + Huawei compatibility.
2. **RSA-2048 Session Key Exchange (`EncCFB`, CCMP v4/v5)**:
   - Initiator sends `TagSupportedVerReq(11)`, `TagPubKeyReq(9)` (X.509 DER RSA-2048 pubkey), and `TagBtMacReq(13)`.
   - Responder replies with `TagSupportedVerResp(12)`, `TagPubKeyResp(10)`, and `TagAesKeyResp(14)` containing a random 32-byte AES-256 session key encrypted with the peer's RSA public key using **RSAES-OAEP (SHA-256 digest, MGF1-SHA-1)**.
3. All subsequent messages on the session use `EncSession` (`encFlag = 2`).

### 4.4 Resource & Wi-Fi P2P Commands

- **`ModResource = 4`**:
  - `ResCmdNegoReq (1)` / `ResCmdNegoResp (2)`: Exchanges `businessId`, `businessType`, `reqChannel`, 5 GHz capability, current STA frequency (`apFreq`), peer BLE summary, and HarmonyOS/Huawei device markers (tags `12` / `15`).
  - `ResCmdSocketCreateReq (3)` / `ResCmdSocketCreateResp (4)`: Requests ephemeral TCP listener ports over the P2P link tagged `"DTCP:Cmd"` and `"DTCP:Data"`.
- **`ModWifiP2p = 33`**:
  - `P2pCmdSendPcSummary (9)`: Sent by PC initiator to identify its BLE summary.
  - `P2pCmdSendGcInfo (1)` / `(2)`: Delivers Wi-Fi Direct Legacy AP credentials (`IP`, `SSID`, `P2P MAC`, `Passphrase`, `Freq`, `P2P TCP Port`) in either **Huawei** (`FormatGcInfoHuawei`, 5-field + port payload) or **HONOR** (`FormatGcInfoHonor`, paired with `ResCmdNegoResp`) wire format.
  - `P2pCmdDisconnectReq` / `Resp`: Clean P2P teardown notification.

---

## 5. Layer 4: establishing the transfer link

- **PC as group owner (role 1).** The WinRT bridge starts `WiFiDirectAdvertisementPublisher` in legacy mode. An optional Intel Wi-Fi component can request a preferred 5 GHz channel. The bridge resets the hint on teardown.
- **Temporary hotspot.** If group owner setup fails, the bridge can start a Windows mobile hotspot with temporary credentials. It skips hotspots already in use and attempts to restore the previous configuration on stop.
- **PC as group client (role 2).** If the peer can host the group and the PC cannot, or the peer requires that role, the PC requests group credentials over BLE. It joins with a temporary WLAN profile, checks that the peer address is on the joined subnet and binds outgoing control and data sockets to that interface. On disconnect it removes its temporary profile and attempts to restore the previous connection unless the user selected a different network.

---

## 6. Layer 5: DTCP Command & Preview Channels

### 6.1 `DTCP:Cmd` (Newline-Terminated ASCII over TCP)

Typical Phone → PC transfer sequence:

```text
PC    -> Phone:  Huawei.DTCP.Version:700\n
Phone -> PC:     Huawei.DTCP.Version:900\n
PC    -> Phone:  -<randomSessionDigits>\n
   (Phone opens DTCP:Data TCP socket, sends preview; PC replies 0x00000000 header image)
PC    -> Phone:  previewOK\n
   (minimum 500 ms pacing gap before confirm so HarmonyOS SendSession enters WAIT_FOR_CONFIRM)
PC    -> Phone:  commonCmd#dfilePort:<port>\n  (optional, for a different UDP port)
PC    -> Phone:  confirm\n
Phone -> PC:     dfileCreateSocketServerReq\n
PC    -> Phone:  DfileStartServerOk\n
   (DFile UDP transfers file payload on the announced port or 63127 by default)
Phone -> PC:     DfileBatchFinishOk\n  (optional batch boundary, session stays open)
Phone -> PC:     DfileFinishOk\n
PC    -> Phone:  finish\n
Phone -> PC:     finishOK\n  (optional for peers that close immediately)
```

Additional control lines:
- `KeepAlive` → `KeepAliveACK` (handled both during user-confirmation waits and during long file transfers).
- `cancel` → `cancelOK` → `cancelACK`. A direct `cancelACK` also ends a cancellation. Stop sending data on cancellation, even during SETTING or a selective retry.
- `reject` → `rejectOK` (receiver refusal), `notEnoughSpace` → `spaceOK` (receiver storage check).
- `DfilePercent#<0..100>` reports progress. It cannot substitute for validation of the files saved against the preview.

HShare advertises PC version 700. The peer version is the first numeric field after `Huawei.DTCP.Version:`. Later colon-separated capabilities are tolerated and do not enable USB or DFTP. A valid in-session `commonCmd#dfilePort:<port>` updates the destination port for the TCP peer's IP. The PC receiver binds after acceptance and can advertise an ephemeral port when the configured port is occupied. The sender also tolerates numeric suffixes on `DfileStartServerOk` and a separate `dfilePort` line as compatibility inputs.

#### Evidence and scope

The following observations come from static inspection of the Windows components. Addresses are image-relative and fingerprints are the first 16 hexadecimal characters of SHA-256. The [scripted peer tests](../native/transfer/tests/network.rs) check the Rust traffic on loopback. They do not run vendor software.

| Component | Evidence | Scope |
| --- | --- | --- |
| HONOR TrustCircle `Dtcp.dll` · `BD723EC37BAB681F` | `OnMsgRecvConfirm` at `0x966C0`, `GetDfilePort` at `0xAB0E0`, `HandleCmd` at `0xB2EC0` | The conditional port announcement combines `commonCmd`, `#`, `dfilePort`, `:` and a decimal port before confirmation. |
| HONOR PC Manager `Dtcp.dll` · `931C707A946D2BE0` | Confirmation at `0x94750`, port parsing at `0xA2500` | Matches the TrustCircle field separators and order. |
| HONOR TrustCircle, same image | `CheckPeerProtocolVersion` at `0xD0240`, batch handler at `0x85EE0`, sender handlers at `0xB42C0`, `0xB4780`, `0xB4AF0` and `0xB50A0` | Extended version fields, distinct batch and final handling, finish, cancellation and refusal acknowledgements. |
| HONOR TrustCircle, same image | Base file preview at 0x32630 / 0x327B0, media preview at 0x3E510 / 0x3ECE0 | File count precedes a single thumbnail buffer. Media extension data depends on negotiated version 400 or higher. |
| HONOR TrustCircle, same image | Share factory at 0x548E0, preview dispatch at 0x33510, text preview at 0x40130 / 0x40290 | Share type 5 with preview type 3 adds one string after the common preview fields. |
| Huawei PC Manager 14 `SynergyService.dll` · `645B54FF19CE7477` | Version literals 600 and 800, `dfileCreateSocketServerPortReq`, `Negotiate#`, `DfilePercent`, and cancellation handlers | Rust accepts these version numbers and the alternate socket request. Full negotiation, split previews and the timing of each device generation still need device traces. |

When a peer requests a native DFTP socket, the receiver sends `dftpCreateNativeSocketResponseNone` unless a registered handler accepts the request. The desktop uses the default response. A peer that supports fallback can continue over DFile. Recognizing DFTP control messages does not provide a native DFTP data channel.

### 6.2 `DTCP:Data` (Big-Endian Binary Preview Stream)

All strings are length-prefixed `[u16 BE len][UTF-8 bytes]`; blobs are `[u32 BE len][bytes]`:

```text
str16   sessionID        (e.g. "-1598799793")
u64     totalSize
u32     shareInfoType    (5 = text, 6 = file, 7 = extended file)
u32     previewType      (1 = MediaPreviewInfo, 2 = FilePreviewInfo, 3 = TextPreviewInfo)
str16   senderName
str16   infoLabel        ("FileInfo")
str16   content          ("{content:content}")
str16   source           ("source")
-- for native text (shareInfoType 5, previewType 3):
   str16 textField
   end
-- for files and media:
str16   previewName      (first filename)
u64     previewSize      (totalSize repeated)
u32     totalFileCount
-- if previewType == 1 (MediaPreviewInfo):
   blob thumbnailBuffer
   if both versions >= 400: blob extTLV
u32     fileCount
repeat fileCount:
   str16 fileName
   str16 relPath
   str16 displayName
   u64   fileSize
   str16 mimeType        ("image/*", "video/*", "notMedia")
```

HShare accepts positive and negative decimal session IDs and checks that the preview echoes the issued ID. For text, HShare prefers the extra string and falls back to the base content if empty. This interpretation and the text finish exchange need device confirmation. The application receives the message only after acceptance. Outbound text still uses an in-memory file. Extended file fields beyond the common list remain unverified.

For an image or video selection, HShare writes preview type 1, a single JPEG of the first item when available, and the media counters starting at version 400. Tags 1, 2 and 3 carry image, video and APK counts, each with a four-byte big-endian length and four-byte value. A missing thumbnail is a zero-length blob. HShare displays JPEG and PNG previews up to 512 KiB and 2048 pixels per side. Unsupported images fall back to the file summary. Preview metadata never determines storage paths or transfer authorization.

The local Chinese strings in HONOR TrustCircle and PC Manager use separate picture, video, audio and generic file counters (IDS_HONOR_SHARE_FILETYPE_*). Huawei PC Manager 14 has separate file and all-picture receive prompts (IDS_HWSHARE_RECV_FILE_*). HShare shows separate counts for mixed media and uses a generic count if any item is a regular file. This mixed-selection wording is a local choice.

After receiving the preview, the receiver writes a 4-byte length-prefixed optional avatar image (`0x00000000` for none).

> **Note on File Modification Time (`mtime`)**: Neither `DTCP:Data` nor `DFile FILE_HEADER` carries a file modification timestamp (`mtime`) on the wire. Native Phone ↔ PC files therefore receive the local save timestamp on disk.

---

## 7. Layer 6: DFile UDP Bulk Transport (UDP 63127)

### 7.1 Outer Frame Header (8 Bytes, Big-Endian)

```text
byte 0     type       1=FILE_HEADER, 2=FILE_HEADER_CONFIRM, 4=FILE_DATA,
                      5=FILE_TRANSFER_DATA_ACK, 6=FILE_TRANSFER_DONE,
                      7=FILE_TRANSFER_DONE_ACK, 8=SETTING, 11=RESPOND
byte 1     flags      for type 4: 0x00=first, 0x01=mid, 0x03=last/single (bit 1 = END; bit 2 = retransmit)
bytes 2-3  reserved   0x0000
bytes 4-5  transId    1-based session ID (0 for SETTING / RESPOND)
bytes 6-7  payloadLen byte length following the 8-byte header
```

Maximum UDP payload is **1472 bytes** (`8` header + `6` data sub-header + **1458 bytes** file data per block). A smaller SETTING response reduces the data stride for normal blocks, tail probes and retransmissions. The Rust sender enforces a local minimum of 512 bytes for a nonzero MTU. This bound is an implementation choice.

The Rust sender groups up to 10,000 preview entries into batches that each fit a single FILE_HEADER datagram at the negotiated MTU. It counts UTF-8 bytes and rejects a name that cannot fit on its own before transmitting any list. Each batch gets a fresh transfer ID and restarts file IDs at 1. DfileBatchFinishOk separates batches under one confirmation. DfileFinishOk ends the transfer. The OEM sender callback at 0xBFA50 and receiver handler at 0x85EE0 distinguish these messages. The batching threshold and ID allocation are local choices pending phone traces.

### 7.2 Control & Data Payloads

- **`type 8` (`SETTING`)**: `u16 mtu (1472) | u16 connType (1) | u32 capability (1)` (plus optional sender extension bytes). Receiver replies with **`type 11` (`RESPOND`, 16B)** and **`type 8` (`SETTING`, 8B)**.
- **`type 1` (`FILE_HEADER`)**: `u16 fileCount | repeat (u16 fileId | u64 fileSize | u16 nameLen | UTF-8 name)`.
- **`type 2` (`FILE_HEADER_CONFIRM`)**: `repeat u16 fileId`.
- **`type 4` (`FILE_DATA`)**: `u16 fileId | u32 seq (0-based) | data[<=1458]`.
- **`type 5` (`FILE_TRANSFER_DATA_ACK`)**:
  ```text
  u16 recvFrameRate   (0 when complete; positive hint e.g. 200 when requesting retries)
  u32 curRetryCount   (0 when complete; number of missing blocks requested)
  repeat N (max 200 per UDP datagram):
     u16 fileId
     u32 missingSeq
  ```
  When all blocks are received (`N = 0`), payload is `00 00 00 00 00 00` (6 zero bytes).
- **`type 6` (`FILE_TRANSFER_DONE`)**: `repeat u16 completedFileId`.
- **`type 7` (`FILE_TRANSFER_DONE_ACK`)**: Empty payload (sent 3× by sender on completion).

---

## 8. Layer 7: `honshare ↔ honshare` Direct LAN Protocol

For PC ↔ PC transfers without BLE/Wi-Fi Direct overhead:
- **Discovery**: UDP broadcast beacons on port **16777** (`HONORSHARE/1` JSON).
- **Control Channel**: TCP port **16778**, `0x4C48` (`"HL"`) framed, authenticated via ephemeral **X25519 + HMAC-SHA256 + AES-256-CFB** with checkability TLV exchange (`[type:u8][len:LEB128][val]`).
- **Data Channel**: Ephemeral TCP socket carrying `0x4454` (`"DT"`) frames, JSON `FileMeta` (including `task_mtime` in Unix milliseconds so receiver restores peer `mtime` via `os.Chtimes`), 256 KiB data chunks, and per-file ACKs.
