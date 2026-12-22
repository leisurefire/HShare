# HonShare Release Notes

## Overview

This release delivers a complete, standalone Windows 10/11 implementation of **HONOR Share** and **Huawei Share (HarmonyOS)** with verified bidirectional real-device transfers, multi-stack discovery (`dual` / `honor` / `huawei`), pluggable BLE advertising backends, and hardened multi-file / large-file / cancel / error-recovery paths.

---

## Important Notice: Protocol Crossing & Opt-In OEM Driver Backends

> **Please read carefully before enabling `-ble-backend auto-oem`, `intel-ioctl`, or `realtek-dll`.**

1. **Safe Default (`-ble-backend winrt`)**:
   - The default Windows advertising path uses WinRT. Hardware detection checks the Intel interface version and looks for installed Realtek components. OEM advertising is opt-in.
   - See the [desktop discovery notes](DESKTOP.md) for the 0.1.3 plugin selection and fallback behavior.
2. **Opt-In OEM BLE Multi-Adv Backends (`-ble-backend intel-ioctl | realtek-dll | auto-oem`)**:
   - Because Windows's standard WinRT `BluetoothLEAdvertisementPublisher` cannot emit legacy connectable `ADV_IND` paired with custom `0xFE35` `SCAN_RSP` packets required by HarmonyOS / MagicOS phones for **Phone → PC** BLE discovery, `honshare` provides opt-in backends that interface with locally installed Intel OEM Bluetooth Multi-Adv IOCTL device interfaces or `RealtekBTHuawei.dll`.
   - **Protocol-Crossing Disclaimer**: Enabling `-stack dual` / `huawei` / `honor` together with an opt-in OEM Bluetooth backend involves cross-ecosystem protocol interoperability and direct interaction with vendor-supplied Bluetooth driver interfaces (which are not public Microsoft Win32 APIs and may change across driver updates). Users should enable these flags **prudently and only on devices they own**.
   - Whenever an OEM backend is active, `honshare` logs an explicit `[NOTICE]` banner at startup.
3. **Single-Owner Windows BLE GATT `0xFE35` Service**:
   - If vendor PC Manager background services (`HnTrustCircleService.exe`, `HiConnectivityService.exe`, or `NearbyService.exe`) are running simultaneously, Windows may route incoming BLE GATT `0xFE35` connections to the vendor service instead of `honshare`.
   - `honshare` checks for these running processes at startup (without elevation) and displays a `[WARN]` message if any conflict is detected. Stop the vendor service while testing `honshare`, and restart it (e.g., `net start MBAMainService`) afterward if desired.

---

## Compatibility Summary (Including Non-Huawei / Non-HONOR PCs)

- **Zero brand / SMBIOS lock-in**: `honshare` runs on any Windows 10/11 x64 PC (Dell, Lenovo, HP, ASUS, DIY desktop, etc.).
- **PC → Phone**: Uses WinRT and requires working BLE and Wi-Fi Direct drivers.
- **Phone → PC**:
  - Intel and Realtek enhancements require compatible interfaces and successful advertising. Realtek hardware interoperability remains unverified.
  - On generic Windows drivers, try the desktop compatibility and compact profiles. Phone visibility depends on how the handset interprets the advertisements.

---

## Verified Real-Device Test Results (Huawei Mate 60 Pro, HarmonyOS ↔ Windows 11)

All real-device transfers below were verified end-to-end with SHA-256 and file-format integrity checks:

| Scenario | Payload | Time | Sustained Rate | Result |
| --- | --- | --- | --- | --- |
| **Phone → PC (Single JPEG, tail `END` lost)** | `image_1797743622953.jpg` (274.7 KB) | ~1.5 s | Recovered 168 lost blocks via timer `type 5` | PASS (valid JPEG `FF D8..FF D9`) |
| **Phone → PC (Small TXT)** | `honshare_live_test.txt` (99 B) | <0.2 s | Single block | PASS (byte-identical round-trip) |
| **Phone → PC (Audio, Chinese + space)** | `12月20日 美团.m4a` (145.9 KB) | ~0.5 s | Recovered 29 lost blocks | PASS (valid `ftypM4A`) |
| **Phone → PC (PDF, Chinese name)** | `不为什么-冰心.pdf` (56.4 KB) | ~0.1 s | Recovered 5 lost blocks | PASS (valid `%PDF-1.7..%%EOF`) |
| **Phone → PC (5-File Mixed Batch)** | PDF + M4A + JPG + 12.3 MB EXE + TXT (12.73 MB total) | **1.02 s** | **~12.5 MB/s (100 Mbps)** | PASS (all 5 files intact + collision rename preserved extensions) |
| **Phone → PC (Large Archive #1)** | `youtube-morphe-module-v21.35.448-all.zip` (**245.8 MB**) | **8.57 s** | **~28.7 MB/s (~230 Mbps)** | PASS (29 ZIP entries valid, SHA-256 verified) |
| **Phone → PC (Mid-Transfer Cancel + Immediate Re-send)** | Cancel 245.8 MB ZIP mid-flight → immediately re-send same 245.8 MB ZIP | **8.58 s** | **~28.6 MB/s (~229 Mbps)** | PASS (BLE stayed discoverable, saved as `... (1).zip`, bit-identical SHA-256) |
| **PC → Phone (BLE + Wi-Fi Direct)** | Text / file (`1.txt`) to Mate 60 Pro | <2 s | End-to-end GATT Client + GO + DTCP + DFile | PASS (displayed on Mate 60 Pro) |

---

## Key Engineering Highlights & Fixes Included

1. **Multi-Stack BLE & CCMP v4/v5**: Added `dual` / `honor` / `huawei` profiles, 3-slot BLE advertising (`0x0E/0x0F`, `0x1F/0x2F`, `0x1E`), Huawei `0x53F8` capability flags, sequential & combined CCMP handshakes, and automatic `AdvRearm()` after both incoming and outgoing GATT activity.
2. **DTCP `previewOK` → `confirm` Pacing**: Added 60 ms post-avatar and 500 ms `previewOK → confirm` pacing so auto-accept never outruns HarmonyOS `WAIT_FOR_CONFIRM` state transitions; added concurrent `KeepAlive` / `cancel` handling while waiting for interactive user approval.
3. **DFile `FILE_TRANSFER_DATA_ACK` (`type 5`) Framing & Recovery**: Implemented the mandatory 6-byte `DataRetryFeedback` header (`recvFrameRate` + `curRetryCount`) ahead of 6-byte `DataRetryUnit` entries, 120 ms periodic retry timer with missing-tail (`END`) inference, multi-file safe retry filtering, 200 ms `Done(5+6)` duplicate-packet throttling, per-file memory release, and immediate `Server.Reset()` + remote-endpoint matching on cancel/teardown.
4. **Hardening & File Safety**: Added `GattStream.SetReadDeadline`, P2P TCP KeepAlive + 2 s post-DTCP teardown watchdog, WinRT `rssi=-127` out-of-range sentinel filtering, Windows-safe filename sanitization with extension-preserving collision naming (`name (1).ext`), and `task_mtime` preservation (`os.Chtimes`) for `honshare ↔ honshare` LAN transfers.
