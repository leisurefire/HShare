# HShare — Windows desktop and HonShare CLI

Build the Windows desktop app with [the required tools](docs/HuaweiShare-NOTICE.txt) and `./scripts/build-desktop.ps1`. In the [desktop app](docs/DESKTOP.md), select folders with Ctrl+Shift+O or drop them alongside files. Each folder is sent as a ZIP, including its top-level directory and empty subdirectories. The receiver saves the ZIP as a regular file.

The CLI and local Web UI also accept folders. Browser folder pickers only provide files, so use the desktop app to include empty folders. ZIP creation uses temporary disk space on the sender. Local directories containing symlinks, junctions or special files are rejected.

The [HShare desktop](docs/DESKTOP.md) includes a modified GPL-3.0-only Huawei Share LAN module from NekoDrop in `native/lan`, loaded in-process. See [source and build notes](docs/HuaweiShare-NOTICE.txt).

The original `honshare` CLI is a standalone Go + Windows WinRT implementation of the **HONOR Share** and **Huawei Share (HarmonyOS)** nearby file-transfer protocols, plus an optional high-speed LAN direct protocol for `honshare ↔ honshare` transfers.

It requires **no vendor PC Manager suite, no SMBIOS/brand check, and no administrator/UAC elevation** for normal operation.

---

## Key Features

- **Multi-Stack Interoperability (`-stack dual | honor | huawei`)**
  - Supports both **Huawei Share (HarmonyOS)** and **HONOR Share (MagicOS)** BLE advertisements, CCMP v4/v5 encrypted negotiation, Wi-Fi Direct Legacy AP Group Owner, DTCP command/preview channels, and DFile UDP data transport.
- **Pluggable Windows BLE Advertising Backends (`-ble-backend`)**
  - `winrt` *(safe default)*: Pure standard Windows 10/11 WinRT APIs only (`GattServiceProvider` + `BluetoothLEAdvertisementPublisher` + `BluetoothLEAdvertisementWatcher` + `WiFiDirectAdvertisementPublisher`).
  - `auto-oem` / `intel-ioctl` / `realtek-dll` *(explicit opt-in)*: Uses local Intel OEM BT Multi-Adv IOCTL or locally installed `RealtekBTHuawei.dll` for full legacy connectable `ADV_IND + SCAN_RSP` multi-slot advertising when available. See [docs/RELEASE_NOTES.md](docs/RELEASE_NOTES.md) for the protocol-crossing and opt-in disclaimer.
- **High-Throughput Loss-Tolerant DFile UDP Transport**
  - 16 MiB UDP receive buffer, exact 6-byte `DataRetryFeedback` + `DataRetryUnit` `FILE_TRANSFER_DATA_ACK` (`type 5`) retransmission, 120 ms periodic recovery timer (even when the tail `END` packet is lost), per-file delivery in multi-file batches, and instant session reset on sender cancel.
  - Sustained **~28.7 MB/s (~230 Mbps)** verified over Wi-Fi Direct 5 GHz (245.8 MB ZIP in 8.57 s, SHA-256 verified).
- **Web UI, REST API & CLI**
  - Built-in local Web UI (`http://127.0.0.1:8640`) with SSE real-time events, drag-and-drop file upload, incoming accept/reject controls, and text sharing.

---

## Compatibility on Non-Huawei / Non-HONOR Windows PCs

HShare has no computer brand, CPU or SMBIOS restriction. Desktop discovery plugins check the default Bluetooth radio and driver capabilities. See [desktop discovery and validation](docs/DESKTOP.md).

| Direction / Feature | Non-Huawei/HONOR Windows 10/11 PC (Pure WinRT) | PC with Intel/Realtek OEM BT Multi-Adv Driver (`-ble-backend auto-oem`) |
| --- | --- | --- |
| **PC → Phone** (BLE scan + GATT Client + Wi-Fi Direct GO + DTCP + DFile) | Requires compatible Bluetooth and Wi-Fi Direct drivers | Same requirements |
| **Phone → PC** (BLE discovery by HarmonyOS / MagicOS phone) | Experimental. WinRT does not expose direct control over the custom scan response. | Intel HONOR interface has user-reported discovery success. Realtek and other combinations require device testing. |
| **PC ↔ PC** (`honshare ↔ honshare` over LAN) | **Fully Supported** (X25519 + AES-256-CFB, preserves file `mtime`) | **Fully Supported** |

> **Important Note on BLE GATT `0xFE35` Ownership**: On Windows, only one process can effectively serve incoming connections for BLE GATT service `0xFE35`. If vendor PC Manager background services (`HnTrustCircleService.exe`, `HiConnectivityService.exe`, `NearbyService.exe`) are running, they may intercept incoming Phone → PC connections. `honshare` automatically checks for these services at startup and prints a `[WARN]` notice if detected.

---

## Quick Start

### 1. Build from Source (Windows 10/11, Go 1.22+, .NET Framework 4.x `csc.exe` built into Windows)

```powershell
cd honshare
.\scripts\build.ps1
```

This builds:
- `honshare-winrt.exe` — lightweight C# WinRT bridge (BLE scan/adv, GATT server/client, Wi-Fi Direct GO)
- `honshare.exe` — main Go peer daemon, CLI, and Web UI

Run all self-contained unit tests:

```powershell
go test -count=1 ./...
```

### 2. Run the Peer Daemon + Web UI

Standard safe mode (pure WinRT):

```powershell
.\honshare.exe serve -name "HonShare-PC" -auto
```

With opt-in OEM BLE Multi-Adv backend (for Phone → PC BLE discoverability on supported Intel/Realtek BT drivers):

```powershell
.\honshare.exe serve -name "HonShare-PC" -auto -ble-backend auto-oem -stack dual
```

Open `http://127.0.0.1:8640` in a browser to see nearby devices, send files/text, or accept/reject incoming transfers (when running without `-auto`).

### 3. CLI Subcommands

```powershell
# Discover nearby BLE + CoAP + LAN devices
.\honshare.exe discover

# Send a file and a folder (received as photo.jpg and Reports.zip)
.\honshare.exe send "Mate 60 Pro" .\photo.jpg .\Reports

# Send a text snippet (delivered as 1.txt on HarmonyOS/HONOR Share)
.\honshare.exe sendtext "Mate 60 Pro" "Hello from HonShare!"

# Receive-only headless mode
.\honshare.exe receive -auto -ble-backend auto-oem -dir "$env:USERPROFILE\Downloads\HONOR Share"
```

### Key Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-name` | hostname | Display nickname advertised to nearby peers |
| `-btname` | same as `-name` | Bluetooth device name advertised in BLE `0x0F` TLV3 |
| `-dir` | `%USERPROFILE%\Downloads\HONOR Share` | Destination folder for received files (collisions renamed `name (1).ext`) |
| `-auto` | `false` | Auto-accept incoming transfers without interactive confirmation |
| `-ble-backend` | `winrt` | BLE advertising backend: `winrt` (default), `intel-ioctl`, `realtek-dll`, `auto-oem` |
| `-stack` | `dual` | Protocol stack profile: `dual` (HONOR + Huawei), `honor`, `huawei` |
| `-web` | `127.0.0.1:8640` | Local Web UI & JSON/SSE API bind address |
| `-debug-ble` | `false` | Print throttled raw BLE advertisement hex logs |

---

## Project Structure

```text
honshare/
├── cmd/
│   ├── honshare/        # CLI entrypoint, HTTP/SSE API, embedded Web UI
│   └── winrtbridge/     # C# WinRT bridge (BLE adv/scan/GATT, OEM backends, Wi-Fi Direct GO)
├── docs/
│   ├── PROTOCOL.md      # Clean-room multi-layer wire protocol specification
│   └── RELEASE_NOTES.md # Release notes, opt-in OEM disclosures, real-device test results
├── internal/
│   ├── ccmp/            # CCMP v4/v5 framing, RSA-OAEP + AES-CFB crypto, Resource & P2P commands
│   ├── coap/            # CoAP LAN discovery codec (UDP 5684 / 5700)
│   ├── dfile/           # DFile UDP receiver & sender with lossy retransmission recovery
│   ├── node/            # Unified peer controller (BLE/P2P/DTCP/DFile/CoAP/LAN orchestration)
│   ├── proto/           # BLE adv, DTCP:Cmd, DTCP:Data preview, DFile frames, LAN framing
│   └── winrt/           # Go JSON-line client for honshare-winrt.exe + GattStream with deadlines
└── scripts/
    └── build.ps1        # Builds honshare-winrt.exe and honshare.exe
```

---

## Documentation

- [docs/PROTOCOL.md](docs/PROTOCOL.md) — Complete wire protocol specification across BLE, CoAP, CCMP, Wi-Fi Direct, DTCP, DFile, and `honshare` LAN transport.
- [docs/RELEASE_NOTES.md](docs/RELEASE_NOTES.md) — Opt-in OEM backend & protocol-crossing disclosures, compatibility notes, and verified Mate 60 Pro bidirectional benchmark results.
