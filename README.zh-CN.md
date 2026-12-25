# HShare

[English](README.md) · 简体中文 · [桌面指南](docs/DESKTOP.md) · [更新记录](docs/RELEASE_NOTES.md) · [GPL-3.0-only](LICENSE)

HShare 让 Windows 电脑与附近的荣耀分享、华为分享设备互传文件、文件夹和文字。项目包含桌面应用和独立的 `honshare` 命令行工具，后者提供本地网页界面。

## 选择分享方式

在主窗口点击「分享方式」。首次使用建议先试「WLAN 直连」。

| 方式 | 支持内容 | 连接条件 |
| --- | --- | --- |
| WLAN 直连 | 文件、文件夹、文字 | 双方开启蓝牙和 Wi-Fi，手机解锁后打开分享面板。无需接入同一网络。 |
| 同 WLAN（实验） | 文件、文件夹 | 双方接入同一可信局域网，在电脑上勾选网卡，在手机上开启华为分享。无需蓝牙发现。 |

「WLAN 直连」发送时，如果能通过设备标识匹配到唯一的同网段设备，且对方公布了所需端口，HShare 会先尝试局域网连接。建连失败时再协商直连。临时建立热点或加入手机网络可能导致 WLAN 短暂中断。HShare 会跳过正在使用的移动热点，并在传输结束后尝试恢复原连接。

「同 WLAN」使用基于 [NekoDrop](https://github.com/zheznanohana/nekodrop) 的局域网模块。启用时会暂停蓝牙分享，在所选网络公开电脑名称。部分手机会显示 Mac 图标，请按设备名确认接收方。

## 快速开始

1. 从 [最新版本](https://github.com/leisurefire/HShare/releases/latest) 下载安装包或便携版。在装有 WebView2 的 Windows 10 或 11 x64 上运行 `-setup.exe` 安装包，或解压 `-portable.zip` 后运行 `HShare.exe`。Rust 版已将 Windows 接口和同 WLAN 模块编入主程序。升级前先从托盘退出旧版。
2. 选择设备，将文件或文件夹拖入窗口。也可用 **Ctrl+O** 选择文件、**Ctrl+Shift+O** 选择文件夹、**Ctrl+Enter** 发送。每个文件夹单独打包为 ZIP，保留最外层目录和空目录，请预留临时磁盘空间。
3. 收件时核对发送人和文件信息。默认接收目录为 `%USERPROFILE%\Downloads\HShare`。关闭主窗口后会继续在托盘运行。

收到需要确认的请求时，已打开的主窗口会尝试置前。收起到托盘时只发系统通知。默认情况下，其他应用全屏时也只发通知，可在「接收与可见性」中调整。程序跟随 Windows 显示语言，中文系统使用简体中文，其他语言使用英文。

## 手机找不到电脑时

- **WLAN 直连**默认使用 Windows 兼容广播。可尝试「自动选择（含增强）」，由 HShare 匹配 Intel、Realtek、Qualcomm 或 MediaTek。Realtek 驱动和外置 DLL 可以分别选择。诊断信息区分已检测与已启用，手机能否发现电脑仍需在分享面板确认。
- **同 WLAN**请检查网卡选择、访客网络隔离、专用网络防火墙权限，以及 UDP 5684 是否被其他实例占用。
- HShare 无需安装厂商电脑管家。若其他分享服务占用蓝牙，应用会提示已知冲突，不会自动停用服务。安装包不含厂商专有驱动或 DLL。

## 在 Windows 上构建

`0.2.0` 使用 Rust 工作区和 Tauri 2，保留 Svelte 界面。仓库里的旧版构建说明见 [v0.1.15](https://github.com/leisurefire/HShare/tree/v0.1.15)。

桌面版需要 Rust x64 MSVC 工具链、Visual Studio C++ 生成工具、Windows SDK、Node.js 24、pnpm 11.25.0 和 NSIS 3。已使用的工具版本见[构建说明](docs/HuaweiShare-NOTICE.txt)。

在仓库根目录执行以下命令。前两条用于首次准备依赖，打包脚本会离线使用锁定的 Rust 依赖。

```powershell
cargo fetch --locked --manifest-path native/Cargo.toml --target x86_64-pc-windows-msvc
pnpm --dir desktop/frontend install --frozen-lockfile
.\scripts\build-desktop.ps1 -Test -IncludeCLI
```

便携版和安装包输出到 `release\`。若脚本找不到 NSIS，可用 `-MakeNSIS` 指定 `makensis.exe` 完整路径。版本号取自 [package.json](desktop/frontend/package.json)。

### 自动构建与发布

向 `main` 推送、提交到 `main` 的 PR 和手动运行都会触发 [GitHub Actions](https://github.com/leisurefire/HShare/actions/workflows/windows.yml) 测试并构建 Windows x64 版本。`windows-amd64` 构建产物保留 14 天。

发布前同步更新 `native/app/Cargo.toml`、`desktop/frontend/package.json` 中的版本号、`native/Cargo.lock` 和[更新记录](docs/RELEASE_NOTES.md)，再为通过测试的提交推送对应标签，例如 `v0.2.0`。只有推送匹配的版本标签且全部检查通过后，才会自动发布安装包、便携版 ZIP、命令行 ZIP 和 `SHA256SUMS`。

### 命令行和本地网页

先从托盘退出桌面应用，避免端口冲突。以下命令构建内置 WinRT 的命令行工具，再启动[本地网页](http://127.0.0.1:8640)。

```powershell
.\scripts\build.ps1
.\honshare.exe serve -name "My PC"
```

网页选择文件夹时仅能获取文件。要保留空目录，请使用桌面版。停止服务后可单独运行以下命令。

```powershell
.\honshare.exe discover
.\honshare.exe send "Mate 60 Pro" .\photo.jpg .\Reports
.\honshare.exe sendtext "Mate 60 Pro" "Hello from HShare"
.\honshare.exe serve -ble-backend auto-oem -stack dual
```

命令行默认使用 `winrt` 广播，`-drivers-dir` 用于指定可信的可选组件目录。`receive` 命令会自动接收，需手动确认时请使用不带 `-auto` 的 `serve`。命令行不会加载桌面版的「同 WLAN」模块。更多参数见[英文说明](README.md#cli-options)。

### 测试

上述脚本已包含测试。完成前端构建后，也可在仓库根目录单独运行 Rust 测试和前端检查。

```powershell
cargo test --manifest-path native/Cargo.toml --workspace --locked --offline
pnpm --dir desktop/frontend run check
```

发现、协商与传输过程见[协议说明](docs/PROTOCOL.md)。

## 许可证与致谢

HShare 采用 [GNU 通用公共许可证第 3 版](LICENSE)（`GPL-3.0-only`）。Windows 发行包附带 `GPL-3.0.txt`、`HuaweiShare-NOTICE.txt` 和对应源码 `HShare-source.zip`。

特别感谢 **[NekoDrop 项目及其贡献者](https://github.com/zheznanohana/nekodrop)** 开源华为分享实现。HShare 的「同 WLAN」功能基于 [`nekodrop-huaweishare` 的 `33795c9` 版本](https://github.com/zheznanohana/nekodrop/tree/33795c98d182fb711299902525b54431923dcd03/rust/crates/nekodrop-huaweishare) 改编，相关源码位于 [`native/lan`](native/lan)。也感谢 [anDrop](https://github.com/TakeruF/androp) 提供早期实现。详见[来源和改动说明](docs/HuaweiShare-NOTICE.txt)。第三方组件保留各自的许可证。
