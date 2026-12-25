# HShare

English · [简体中文](README.zh-CN.md) · [Release notes](docs/RELEASE_NOTES.md) · [GPL-3.0-only](LICENSE)

Share files, folders and text between a Windows PC and nearby devices using HONOR Share or Huawei Share. HShare includes a desktop app and a separate `honshare` command-line tool with a local web interface.

## Choose a sharing method

Open **Sharing method** in the desktop app. Start with **Wi-Fi Direct** if you are unsure.

| Method | What you can send | How to connect |
| --- | --- | --- |
| Wi-Fi Direct | Files, folders and text | Enable Bluetooth and Wi-Fi on both devices. Unlock the phone and open its share panel. The devices can be on different networks. |
| Same WLAN (experimental) | Files and folders | Connect both devices to a trusted local network. Select the adapter in HShare and enable Huawei Share on the phone. No Bluetooth discovery is needed. |

Wi-Fi Direct first tries a local connection when exactly one matching peer advertises the required ports on the local subnet. If that connection cannot be opened, the devices can negotiate a direct link. Starting a temporary hotspot or joining the phone’s network can briefly interrupt Wi-Fi. HShare skips an existing mobile hotspot and attempts to restore the previous connection afterward.

Same WLAN uses the [NekoDrop-based LAN module](#license-and-acknowledgments). It pauses Bluetooth sharing and advertises the PC name on the selected networks. Some phones show a Mac icon for the PC. Check the name before sending.

## Desktop quick start

1. [Download the latest release](https://github.com/leisurefire/HShare/releases/latest) for Windows 10 or 11 x64 with WebView2. Run the `-setup.exe` installer or extract the `-portable.zip` archive and launch `HShare.exe`. The Rust build includes the Windows and Same WLAN modules in the executable. Exit a running copy from the tray before upgrading.
2. Choose a device, then drop files or folders on the window. **Ctrl+O** adds files, **Ctrl+Shift+O** adds a folder and **Ctrl+Enter** sends. Each folder becomes a ZIP containing its top-level directory and empty subfolders. Allow space for the temporary archive.
3. Confirm incoming requests in the main window. The default inbox is `%USERPROFILE%\Downloads\HShare`. Closing the window keeps the app in the tray.

An incoming request brings the open window forward. Tray mode uses notifications. By default, HShare also uses notifications while another app is full screen. Change this under **Receiving & visibility**. Chinese Windows display languages use Simplified Chinese. All others use English.

### If the phone cannot find the PC

- **Wi-Fi Direct** uses Windows compatibility advertising by default. Try **Automatic** to opt into a matching Intel, Realtek, Qualcomm or MediaTek interface. Realtek driver and DLL modes are separate. Diagnostics distinguish detection from active advertising. Confirm visibility on the phone.
- **Same WLAN** requires a network that allows devices to reach one another. Check guest isolation, the selected adapter and private network firewall permissions. Exit other instances using UDP 5684.
- No vendor PC Manager suite is required. A running vendor sharing service may compete for Bluetooth connections. HShare reports known conflicts and does not stop other services. The installer includes no proprietary driver DLLs.

See the [desktop guide in Chinese](docs/DESKTOP.md) and [tested configurations](docs/RELEASE_NOTES.md).

## Build on Windows

The 0.2.2 codebase uses a Rust workspace, Tauri 2 and the Svelte UI. For the previous release, see the [0.1.15 sources and instructions](https://github.com/leisurefire/HShare/tree/v0.1.15).

The desktop build uses Rust with the x64 MSVC toolchain, Visual Studio C++ Build Tools, the Windows SDK, Node.js 24, pnpm 11.25.0 and NSIS 3. See the [build notes](docs/HuaweiShare-NOTICE.txt) for tested versions.

Run these commands from the repository root. The first two prepare dependencies for a fresh checkout. The packaging script uses the locked Cargo dependencies offline.

```powershell
cargo fetch --locked --manifest-path native/Cargo.toml --target x86_64-pc-windows-msvc
pnpm --dir desktop/frontend install --frozen-lockfile
.\scripts\build-desktop.ps1 -Test -IncludeCLI
```

The portable folder and installer appear in `release\`. If NSIS is outside the search path, pass `-MakeNSIS` with the full path to `makensis.exe`. The version comes from [package.json](desktop/frontend/package.json).

### Automated builds and releases

[GitHub Actions](https://github.com/leisurefire/HShare/actions/workflows/windows.yml) tests and builds Windows x64 packages on pushes and pull requests to `main` and on manual runs. The `windows-amd64` artifact is kept for 14 days.

To publish, update the version in both `native/app/Cargo.toml` and `desktop/frontend/package.json`, refresh `native/Cargo.lock`, update [release notes](docs/RELEASE_NOTES.md), then push a matching tag such as `v0.2.2` on the tested commit. Only a tag push publishes the installer, portable ZIP, CLI ZIP and `SHA256SUMS` after all checks pass.

### CLI and local web interface

Exit the desktop app before starting a standalone peer. The command-line executable includes WinRT support.

```powershell
.\scripts\build.ps1
.\honshare.exe serve -name "My PC"
```

Open [the local web interface](http://127.0.0.1:8640). Browser folder selection includes files only. Use the desktop app to preserve empty folders. Stop the server before running a standalone command.

```powershell
.\honshare.exe discover
.\honshare.exe send "Mate 60 Pro" .\photo.jpg .\Reports
.\honshare.exe sendtext "Mate 60 Pro" "Hello from HShare"
.\honshare.exe serve -ble-backend auto-oem -stack dual
```

Use `-drivers-dir` only for trusted optional components. `receive` always enables auto-accept. Use `serve` without `-auto` to review requests. The CLI does not load the desktop Same WLAN module.

#### CLI options

| Flag | Default | Description |
| --- | --- | --- |
| `-name` | hostname | Display nickname advertised to nearby peers |
| `-btname` | same as `-name` | Bluetooth device name advertised in BLE `0x0F` TLV3 |
| `-dir` | `%USERPROFILE%\Downloads\HONOR Share` | Destination folder for received files (collisions renamed `name (1).ext`) |
| `-auto` | `false` | Accept automatically in `serve`. Always enabled in `receive`. |
| `-ble-backend` | `winrt` | BLE advertising backend: `winrt` (default), `intel-ioctl`, `realtek-ioctl`, `qualcomm-hci`, `mediatek-ioctl`, `realtek-dll`, `auto-oem` |
| `-drivers-dir` | unset | Optional directory for trusted vendor components |
| `-stack` | `dual` | Protocol stack profile: `dual` (HONOR + Huawei), `honor`, `huawei` |
| `-web` | `127.0.0.1:8640` | Local Web UI & JSON/SSE API bind address |
| `-debug-ble` | `false` | Print throttled raw BLE advertisement hex logs |

### Tests

The build above runs the Rust tests and the frontend check. To run these separately after building the frontend, use the following commands.

```powershell
cargo test --manifest-path native/Cargo.toml --workspace --locked --offline
pnpm --dir desktop/frontend run check
```

See [protocol notes](docs/PROTOCOL.md) for discovery, negotiation and transfer details.

## License and acknowledgments

HShare is licensed under the [GNU General Public License v3.0 only](LICENSE) (`GPL-3.0-only`). The Windows package includes `GPL-3.0.txt`, `HuaweiShare-NOTICE.txt` and `HShare-source.zip`.

Thank you to the **[NekoDrop contributors](https://github.com/zheznanohana/nekodrop)** for the Huawei Share implementation that powers Same WLAN. HShare adapted [`nekodrop-huaweishare` at revision `33795c9`](https://github.com/zheznanohana/nekodrop/tree/33795c98d182fb711299902525b54431923dcd03/rust/crates/nekodrop-huaweishare) into [`native/lan`](native/lan). We also thank [anDrop](https://github.com/TakeruF/androp) for the earlier implementation. See the [attribution and modification notice](docs/HuaweiShare-NOTICE.txt). Third-party components retain their own licenses.
