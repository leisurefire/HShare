# HShare release notes

## HShare desktop 0.2.5 (migration build)

- Use matching Bluetooth drivers on desktop. Retire Windows standard, compatibility and compact choices after phone tests failed in both directions. Existing driver choices are kept. Legacy Windows selections map to Automatic.
- Support variable-length HONOR share_discover records for third-party PCs. Use an application-derived ID instead of hardware identifiers. This covers discovery only.
- Describe a preview acknowledgement followed by rejection without attributing it to a user action.

## HShare desktop 0.2.4 (migration build)

- Retry a transient Windows GATT abort with a fresh provider before dropping optional service data or restoring Intel advertising. This includes compact mode.
- The settings footer applies a pending advertising change. If Windows cannot take over, the user can save the Windows mode for the next launch while keeping the current session active.

## HShare desktop 0.2.3 (migration build)

- Incoming prompts describe image, video and audio counts. Wi-Fi Direct supports a bounded JPEG or PNG preview. Windows supplies local thumbnails for selected pictures and videos.
- Only active tasks remain in memory. Failures trigger a temporary message in the app or a Windows notification in the background. Dropped the history view and automatic hashing of previous transfers.
- Wait for WinRT GATT to settle, release Intel advertising slots before switching and restore the previous mode when a manual switch fails. The settings page and tray reflect active advertising.
- Suppress default WebView and title-bar context menus in HShare windows. Keyboard editing and the tray menu remain available.

## HShare desktop 0.2.2 (migration build)

- DTCP recognizes negotiated DFile ports, versioned media previews and native incoming text. A recipient must accept before the app displays the text.
- Long file lists share one confirmation and progress counter. Each DFile batch fits the negotiated packet size and handles retries independently.
- Updated device discovery, folder transfers, Windows desktop controls, drag feedback and reduced motion support.
- Loopback tests cover port changes, cancellation, batch boundaries, retransmission and completion. Physical Huawei and HONOR device testing is still needed. Native DFTP data transfer remains unsupported.

## HShare desktop 0.2.1 (migration build)

- Wi-Fi Direct keeps background phone announcements out of the destination list until a usable route is present. Matching identities can still supply a name. Manual searches recheck old routes in both modes.
- Same WLAN still accepts replies from idle phones. Hidden PCs cannot start advertising through a stale settings window. Reconnecting uses the updated inbox and PC name.
- Restored the tray's auto-accept indicator, repeated text notifications, ZIP modification times and distinct rejection messages before and after preview confirmation. Outgoing text stays in memory.
- Chinese UI uses “WLAN 直连”. English UI keeps “Wi-Fi Direct”.

## HShare desktop 0.2.0 (migration build)

- The Windows desktop and CLI now use a shared Rust implementation. Tauri 2 hosts the Svelte interface. The desktop executable includes WinRT and the Same WLAN engine.
- Profile, visibility, receive permission, full-screen protection and discovery preferences continue to use the existing HShare files. Close the previous version from the tray before switching builds.
- Cross-version loopback tests cover legacy file and text transfers and DTCP/DFile transfers in both directions with v0.1.15. Software tests do not establish compatibility with each Bluetooth adapter or phone. The hardware observations below apply to their original versions.

## HShare desktop 0.1.15

- The discovery settings, tray, and diagnostics distinguish Intel, Realtek, Qualcomm and MediaTek drivers. Realtek driver and DLL modes are separate. Windows compatibility remains the desktop default.
- Wi-Fi Direct can try an existing local route, create a temporary hotspot or join the phone's network. A shared nickname cannot select a LAN destination. The app leaves active mobile hotspots alone and attempts to restore the previous WLAN after a temporary connection.
- The optional Realtek and Intel Wi-Fi components are external. The installer contains no proprietary drivers. New hardware paths require testing on the corresponding adapters.

### Desktop changes since 0.1.12

- Choose Wi-Fi Direct or Same WLAN in a single settings page. The PC name no longer includes a Windows suffix in Same WLAN. Visibility is now Everyone or Hidden.
- The app follows the Windows display language, using Simplified Chinese for Chinese locales and English otherwise. Device discovery and transfer progress have animations that respect reduced motion. Cancelling a file picker leaves the selection unchanged.
- Incoming requests bring the open window forward. Tray mode uses notifications, as does the default full-screen protection setting. Expired requests cannot be accepted from an old notification.
- DTCP handles more negotiation, cancellation and completion messages. The default receiver declines native DFTP socket requests so compatible peers can continue over DFile.

For driver implementation details and planned work, see the [integration notes in Chinese](HPM-INTEGRATION-PLAN.md).

### Verification and compatibility

| Area | Scope of 0.1.15 checks |
| --- | --- |
| Windows and Intel advertising | Five alternating start/stop cycles on one Intel adapter with driver `23.140.0.5`. These checks confirm local advertising and teardown only. |
| Realtek, Qualcomm and MediaTek | Selection, fallback and UI tested with simulated adapter states. Device-specific advertising and phone visibility still need hardware tests. |
| Same WLAN | Embedded library startup, network loss and recovery, and shutdown tested locally. |
| Wi-Fi Direct | Local session and routing tests. No new phone-to-PC round trip or physical hotspot restoration test. |

Enhanced Bluetooth advertising is opt-in. Driver interfaces can vary by model and revision. The desktop skips enhanced advertising when it detects a known sharing service conflict. The CLI reports potential conflicts at startup. Check the phone’s share panel after switching modes. See the [desktop guide](DESKTOP.md) for diagnostics.

### Acknowledgments

Thank you to [NekoDrop](https://github.com/zheznanohana/nekodrop) and [anDrop](https://github.com/TakeruF/androp) for the work behind Same WLAN. HShare is distributed under [GPL-3.0-only](../LICENSE). The [notice](HuaweiShare-NOTICE.txt) identifies the upstream revision and local changes.

---

## Historical real-device test results (Huawei Mate 60 Pro, HarmonyOS ↔ Windows 11)

These earlier results do not cover the new 0.1.15 driver or network fallback paths.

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

## Earlier protocol and reliability changes

1. **Multi-Stack BLE & CCMP v4/v5**: Added `dual` / `honor` / `huawei` profiles, 3-slot BLE advertising (`0x0E/0x0F`, `0x1F/0x2F`, `0x1E`), Huawei `0x53F8` capability flags, sequential & combined CCMP handshakes, and automatic `AdvRearm()` after both incoming and outgoing GATT activity.
2. **DTCP `previewOK` → `confirm` Pacing**: Added 60 ms post-avatar and 500 ms `previewOK → confirm` pacing so auto-accept never outruns HarmonyOS `WAIT_FOR_CONFIRM` state transitions; added concurrent `KeepAlive` / `cancel` handling while waiting for interactive user approval.
3. **DFile `FILE_TRANSFER_DATA_ACK` (`type 5`) Framing & Recovery**: Implemented the mandatory 6-byte `DataRetryFeedback` header (`recvFrameRate` + `curRetryCount`) ahead of 6-byte `DataRetryUnit` entries, 120 ms periodic retry timer with missing-tail (`END`) inference, multi-file safe retry filtering, 200 ms `Done(5+6)` duplicate-packet throttling, per-file memory release, and immediate `Server.Reset()` + remote-endpoint matching on cancel/teardown.
4. **Hardening & File Safety**: Added `GattStream.SetReadDeadline`, P2P TCP KeepAlive + 2 s post-DTCP teardown watchdog, WinRT `rssi=-127` out-of-range sentinel filtering, Windows-safe filename sanitization with extension-preserving collision naming (`name (1).ext`), and `task_mtime` preservation (`os.Chtimes`) for `honshare ↔ honshare` LAN transfers.
