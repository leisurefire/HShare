# HPM 逆向分析与 HShare 整合实施方案

> 本文保留 0.1.x 的设计记录和当时的代码路径。0.2.0 的 Windows 接口位于 `native/radio`，协商与发现分别位于 `native/session` 和 `native/app`，文件收发位于 `native/transfer`。当前构建命令见 [README](../README.zh-CN.md)。

> 日期：2026-12-24
> 范围：`HPM/` 目录四款官方安装包协议与驱动机制分析，以及面向 HShare 的 P0 / P1 / P2 全量整合与外置驱动组件方案。

---

本文记录设计方案与接口分析。0.1.15 的测试范围见[更新记录](RELEASE_NOTES.md)。增强接口需要匹配的设备和驱动。外置厂商 DLL 与桌面「同 WLAN」使用的开源组件分别管理，后者基于 [NekoDrop](HuaweiShare-NOTICE.txt)，随包提供源码。

## 一、HPM 目录分析总结论

`HPM/` 目录包含四款面向 Windows x64 的荣耀/华为电脑互联与管家安装包：

| 安装包 | 实际产品 | 硬件门禁 | 关键特征 |
| --- | --- | --- | --- |
| `HonorConnect_Setup_3IN1_C233_5.5.1104000223300001.exe` | 荣耀超级工作台 / 荣耀互联 5.5 | 支持非荣耀 PC（`ThirdDevice` 模式） | 与 `HonorWorkStation` 载荷字节完全一致（仅签名段 8B 差），含完整 TrustCircle 2026 协议栈 |
| `HonorWorkStation_Setup_3IN1_C233_5.5.1104000223300001.exe` | 荣耀超级工作台 5.5 | 支持非荣耀 PC（`ThirdDevice` 模式） | 同上，内置 `RealtekBTHuawei.dll`、`Dtcp.dll`、`SystemApi.dll`、`CoapService.dll` 等 |
| `PCManager_Setup_2IN1_20.0.0.60(C233).exe` | 荣耀电脑管家 20.0 | 严格 SMBIOS 白名单（`HONOR` / `XXXX`） | 与 5.5 共享同一套 TrustCircle 底层组件 |
| `PCManager_Setup_14.0.7.310(C233)_x64.exe` | 华为电脑管家 14.0.7.310 | `MBAInstallPre.exe` 检查 `ProductAdaptMgr.dll` / SMBIOS `HUAWEI` / `XXXX` / `SmartChoiceTypeList.xml` | 华为经典代际：`MBAMainService`(`MateBookService.exe`)、`HwDistributedMainService`、`HiConnectivityService`，DTCP `600/800`，经典 DFile v1，无 CoAP 局域网发现 |

### 核心发现

1. **驱动不随安装包分发**：四款安装包均未打包 Intel 定制蓝牙或 Intel Wi-Fi PIE（`MurocApi.dll`）驱动；这些组件来自 OEM 预装、Windows Update 或管家联网驱动管理。
2. **双代协议同源但有演进差异**：
   - 荣耀 TrustCircle 继承自华为 Share（仍使用 `Huawei.DTCP.Version:*`、`CCMP` EA-TLV 帧与 `synergy` 命名），并在 2026 版本中演进了 DTCP 命令集（`finishOK`、`cancelOK`、`KeepAliveACK`、`dftp*`）、`NetworkOperatorTetheringManager` 热点兜底、PC 作为 Wi-Fi GC 连接手机 GO、同局域网直连快路径以及多厂商蓝牙多广播后端。
   - 华为 v14 仍广泛使用 `600`/`800` 版本号、`DfilePercent#`、`dfileCreateSocketServerPortReq`、`SendPreviewRest`、`Negotiate#` 等交互语义。
3. **关键硬件能力可无专有 DLL 原生实现**：
   - Realtek 多广播：`RealtekBTHuawei.dll` 本质上是对 `\\.\BtFilter` 设备的薄封装，可直接通过 Win32 `DeviceIoControl` 实现。
   - Qualcomm 多广播：`SystemApi.dll` 直接通过 Windows 原生蓝牙句柄 + `IOCTL_BTH_HCI_VENDOR_COMMAND` (`0x410050`) 发送标准 Android/Qualcomm 多广播 HCI Vendor Command (`0xFD54`)，无需任何专有 DLL。
   - MediaTek 多广播：`SystemApi.dll` 直接向 `\\.\mtkbtfilter` 发送 `DeviceIoControl` (`0x223418`) 封装 BT 5.0 Extended Advertising HCI 命令 (`0x2036`/`0x2037`/`0x2038`/`0x2039`/`0x203c`)，无需任何专有 DLL。
   - Windows Mobile Hotspot 兜底与 PC-as-GC 均完全基于系统原生 WinRT / `wlanapi.dll` API。
   - Intel Wi-Fi PIE (`MurocApi.dll`) 属于 Intel PROSet 专有用户态 DLL，应采用按需外部加载方式，绝不内置打包。

---

## 二、（Decoupled Driver/Plugin）架构原则

HShare 优先使用系统和设备驱动已有的接口。厂商专有 DLL 仅从外部加载，使用时需遵守其许可条款。

1. **原生无依赖优先（不打包任何专有组件）**：
   - **Intel BT 多广播**：纯 Win32 SetupAPI + `DeviceIoControl`（`EA008209-...` / `E8FDE9E7-...`）。
   - **Realtek BT 多广播**：新增 `realtek-ioctl` 原生后端，直接打开 `\\.\BtFilter` 下发多广播 IOCTL（`0x2234ac` / `0x2234b0` / `0x2234d0` / `0x2234b4` / `0x2234b8`），**不依赖也不打包** `RealtekBTHuawei.dll`；原有 `realtek-dll` 保留为外置解耦兜底。
   - **Qualcomm BT 多广播**：新增 `qualcomm-hci` 原生后端，通过 `BluetoothFindFirstRadio` + `IOCTL_BTH_HCI_VENDOR_COMMAND` (`0x410050`, opcode `0xFD54`) 直接驱动。
   - **MediaTek BT 多广播**：新增 `mediatek-ioctl` 原生后端，通过 `\\.\mtkbtfilter` + IOCTL `0x223418` 发送标准 BT 5.0 扩展广播 HCI 命令。
   - **热点与 Wi-Fi GC**：纯 WinRT `NetworkOperatorTetheringManager` 与纯 Win32 `wlanapi.dll`。

2. **专有组件外置加载目录（`DriverLocator`）**：
   对确需外部厂商 DLL 才能生效的可选增强（如 `RealtekBTHuawei.dll` 兼容回退、Intel Wi-Fi PIE `MurocApi.dll`），统一按以下顺序查找，**主仓库与安装包默认不打包专有 DLL**，用户可自行放置或由系统 OEM 路径自动命中：
   1. 显式传入路径（CLI 参数或请求参数）
   2. 环境变量 `HSHARE_DRIVERS_DIR` 指向的目录
   3. 可执行文件同级目录 `<exe_dir>\drivers\`
   4. 用户数据目录 `%LOCALAPPDATA%\HShare\drivers\`
   5. 系统既有安装路径（注册表 `HKLM\SOFTWARE\Intel\Wireless\PROSetBinDir`、`C:\Program Files\Intel\WiFi\bin\`、Huawei/HONOR PCManager 安装目录）

3. **透明诊断回报**：
   `honshare-winrt.exe` 的 `info` 命令向 Go 与 UI 回报每个原生接口及外置组件的状态（可用性、加载来源路径或原生设备节点状态），不静默失败也不强依赖。

---

## 三、P0 / P1 / P2 全量实施设计

### P0.1：Windows Mobile Hotspot (`NetworkOperatorTetheringManager`) 自动降级与恢复
- **修改文件**：`scripts/build.ps1`、`cmd/winrtbridge/Program.cs`、`internal/winrt/bridge.go`、`internal/node/ble_session.go`
- **实现细节**：
  - `scripts/build.ps1` 为 `csc.exe` 增加 `/r:"$WinMD\Windows.Networking.winmd"`。
  - `CmdP2pStart` 先尝试 `WiFiDirectAdvertisementPublisher`（并在可用时先应用 Intel PIE 5GHz 信道偏好）。
  - 若 `WiFiDirectAdvertisementPublisher` 失败（如驱动不支持 Autonomous GO、虚拟网卡冲突、非 OEM 无线网卡限制），自动降级调用 `NetworkOperatorTetheringManager.CreateFromConnectionProfile(NetworkInformation.GetInternetConnectionProfile())`（必要时回退查找可用 Profile）：
    - 保存原始热点状态（是否原本已开启）与原有 `TetheringAccessPointConfiguration`（SSID / Passphrase / Band）。
    - 仅在热点处于关闭状态且能保存原配置时尝试启动。启动前后核对临时凭据，跳过已开启或正在切换的热点。
    - 等待 ICS/热点虚拟网卡拿到 IPv4（典型 `192.168.137.1`），在 `P2pInfo` 返回 `transport: "hotspot"`（正常 GO 返回 `transport: "wfd"`）。
  - `StopP2pLocked()` 退出时仅关闭由 HShare 主动拉起的热点，并在可能时恢复原配置。

### P0.2：DTCP 跨代版本兼容与完整命令集（含 DFTP 协议协商）
- **修改文件**：`internal/proto/dtcpcmd.go`、`internal/proto/dtcpcmdconn.go`、`internal/proto/dtcpcmd_test.go`、`internal/proto/dtcpcmdconn_test.go`
- **实现细节**：
  - 扩展 `dtcpcmd.go` 常量与解析/编码：
    - `DTCPVersionLegacy = 200`、`DTCPVersionHuawei6 = 600`、`DTCPVersionPC = 700`、`DTCPVersionHuawei8 = 800`、`DTCPVersionPH = 900`。
    - 补全命令常量：`DTCPFinishOK = "finishOK"`、`DTCPCancelOK = "cancelOK"`、`DTCPSendPreviewRest = "SendPreviewRest"`、`DTCPDfileStartServerPort = "dfileCreateSocketServerPortReq"`、`DTCPNegotiate = "Negotiate"`、`DTCPDftpCreateNativeReq = "dftpCreateNativeSocketRequest"`、`DTCPDftpCreateNativeRespNone = "dftpCreateNativeSocketResponseNone"`、`DTCPDftpCreateNativeRespOk = "dftpCreateNativeSocketResponseOk"`、`DTCPDftpCreateNativeClient = "dftpCreateNativeClientSocket"`、`DTCPDftpCreateNativeServer = "dftpCreateNativeServerSocket"`、`DTCPDftpSendOver = "DFTP_SEND_OVER"`、`DTCPDftpTransPcs = "dftptransPcs"`。
    - `EncodeDTCPLine` 正确使用 `#` 分隔符处理 `DfilePercent` 与 `Negotiate`。
  - 增强 `RunDTCPReceiverInteractive` 与 `RunDTCPSenderInteractive`：
    - 接收端：
      - 兼容 `dfileCreateSocketServerReq` 与 `dfileCreateSocketServerPortReq`（若 hook 提供动态端口则一并处理）。
      - 兼容 `finish` / `finishOK` / `DfileFinishOk` / `DfileBatchFinishOk` / `DFTP_SEND_OVER` / `dftpsendOK` 均作为正常结束信号。
      - 兼容 `cancel` -> 回 `cancelACK`（并兼容收到 `cancelOK` / `cancelACK` 立即终止）。
      - 收到 `SendPreviewRest` / `Negotiate` / `DfilePercent` 时触发可选回调且不误中断状态机。
      - 收到 `dftpCreateNativeSocketRequest`（或 `dftpCreateNativeServerSocket` / `dftpCreateNativeClientSocket`）时：若调用方未启用 DFTP hook，立即回复 `dftpCreateNativeSocketResponseNone`，允许支持回退的对端继续使用 DFile；若调用方提供 `OnDftpNativeRequest` hook 且返回成功，则回复 `dftpCreateNativeSocketResponseOk` 并交由原生 TCP DFTP 处理器收发。
    - 发送端：
      - 等待确认阶段兼容 `spaceOK`、`SendPreviewRest`、`Negotiate`、`cancelOK`。
      - 结束阶段兼容 `finishOK`、`cancelOK`、`DfilePercent#100`。
      - 默认使用 DFile 发送数据。

### P0.3：冲突服务与托盘进程补全
- **修改文件**：`desktop/discovery.go`、`desktop/discovery_test.go`（新增）
- **实现细节**：
  - `Check.observe` 补全华为 v14 与荣耀互联新增冲突服务和托盘进程：
    - 冲突服务（`Conflicts`）：原有 `hntrustcircleservice.exe`、`hiconnectivityservice.exe`、`nearbyservice.exe`，新增 `matebookservice.exe`、`hwdistributedmainservice.exe`、`hnrsmservice.exe`（同时兼容通过 Windows Service 名识别 `MBAMainService` / `HwDistributedMainService`）。
    - 托盘/管家伴随进程（`Trays`）：原有 `hnofficecentertray.exe`、`pcmanagertray.exe`、`pcmanagermainservice.exe`，新增 `hihonornote.exe`、`honorshare.exe`、`honorconnect.exe`。

### P1.4：PC 作为 Wi-Fi GC 连接手机 GO + CCMP GC 角色协商
- **修改文件**：`cmd/winrtbridge/Program.cs`、`internal/winrt/bridge.go`、`internal/ccmp/commands.go`、`internal/ccmp/ccmp_test.go`、`internal/node/ble_session.go`、`internal/node/ble_session_test.go`
- **实现细节**：
  - `cmd/winrtbridge/Program.cs` 扩展 `WlanNative`：
    - 封装 `WlanSetProfile`、`WlanConnect`、`WlanDisconnect`、`WlanDeleteProfile`，支持以临时 WPA2-PSK XML Profile 连接到指定 SSID + Passphrase，轮询等待无线网卡获取 IPv4 地址（节点请求超时为 20 秒），返回本地 IP 与 Profile 名称；断开时删除临时配置并尝试恢复原网络。若用户手动切换到其他网络，保留当前连接。
    - 新增 Bridge RPC：`p2p_connect_gc`、`p2p_disconnect_gc`。
  - `internal/winrt/bridge.go` 新增 `P2pGCInfo`、`Bridge.P2pConnectGC(ssid, passphrase, timeoutMs)`、`Bridge.P2pDisconnectGC()`。
  - `internal/ccmp/commands.go` 新增 `GcInfo` 结构与 `ParseGcInfo(text string)` 解析器（兼容 Huawei 4 行格式与 HONOR 5 行格式），以及 `EncodeNegoResp` / `P2pRoleGO=1` / `P2pRoleGC=2` 常量。
  - `internal/node/ble_session.go`：
    - 扩展 `p2pStarter` 可选接口 `p2pGCConnector`（`ConnectGC` / `DisconnectGC`）。
    - 在 `runBLEIncomingSession` 与 `runBLEOutgoingSession` 中：当本地 `StartP2P` 失败（含热点兜底也不可用）且对端 `ab.CanBeGO == true`，或者对端显式表明只支持 GO（`ab.CanBeGO && !ab.CanBeGC`）时，走 GC 协商路径：回复 `EncodeNegoResp(..., P2pRoleGC, freq)`，从 BLE CCMP 读取对端发来的 `P2pCmdSendGcInfo`，调用 `ConnectGC` 加入手机 SoftAP，再直接 TCP 拨号 `gcInfo.GoIP:gcInfo.TCPPort` 建立 P2P CCMP 并继续原有 DTCP 流程。

### P1.5：发送前尝试局域网连接

- `internal/node/node.go` 的 `sendFileList` 和 `SendText` 在启动蓝牙会话前调用 `findSameLANPeer`，检查同网段 IPv4、DTCP 与 DFile 端口，以及设备标识是否匹配且唯一。昵称不能单独作为匹配依据。
- `internal/proto/discovery.go` 分别记录局域网和蓝牙地址的有效期，一种广播不能延长另一种地址的寿命。
- 仅在 TCP 建连失败时回退到蓝牙协商。预览被拒绝或传输中途失败时不重发。此路径不替代「同 WLAN」模块。

### P1.6：多厂商零依赖原生 BLE 多广播（Realtek IOCTL / Qualcomm HCI / MediaTek IOCTL）
- **修改文件**：`cmd/winrtbridge/Program.cs`、`internal/winrt/bridge.go`、`internal/node/ble_session.go`、`internal/node/discovery_mode.go`、`internal/node/discovery_mode_test.go`、`desktop/discovery.go`、`desktop/frontend/Settings.svelte`、`desktop/frontend/model.ts`、`desktop/frontend/i18n.ts`
- **实现细节**：
  - **C# Bridge (`Program.cs`)**：
    - `DriverLocator`：统一实现外置 DLL 查找器。
    - `RealtekIoctlAdv`：直接打开 `\\.\BtFilter`，实现 `SetMultiAdvParam` (`0x2234ac`, 23B)、`SetAdvData` (`0x2234b0`)、`SetScanRspData` (`0x2234d0`)、`EnableAdv` (`0x2234b4`)、`CloseAdv` (`0x2234b8`)，并支持 `Probe()` 检测 `\\.\BtFilter` 是否存在。
    - `QualcommHciAdv`：通过 `BluetoothFindFirstRadio` + `BluetoothGetRadioInfo` + `IOCTL_BTH_HCI_VENDOR_COMMAND` (`0x410050`) 发送 Qualcomm/Android Vendor-Specific Multi-Adv 命令 `0xFD54`（subcmd `0x01` Param、`0x02` AdvData、`0x03` ScanRsp、`0x05` Enable/Disable）。
    - `MediaTekIoctlAdv`：打开 `\\.\mtkbtfilter`，通过 IOCTL `0x223418` 发送 HCI 封包 `[0x01, opcodeLo, opcodeHi, paramLen, ...]`，依次执行 `0x2036`、`0x2037`、`0x2038`、`0x2039` 及停止时的 `0x2039(0)` + `0x203c`。
    - `CmdInfo` 新增探测字段：`realtek_ioctl_available`、`qualcomm_hci_available`、`mediatek_ioctl_available`、`intel_pie_available`、`intel_pie_path`、`realtek_dll_path`。
    - `CmdAdvStart` 支持新 backend：`realtek-ioctl`、`qualcomm-hci`、`mediatek-ioctl`，并在 `auto-oem` 中按默认适配器厂商自动选择（Intel -> Realtek IOCTL -> Qualcomm HCI -> MediaTek IOCTL -> Realtek DLL -> WinRT）。
  - **Go 发现插件 (`discovery_mode.go`) & UI (`desktop/`)**：
    - `enhancements` 扩展为：`intelPlugin`、`realtekIoctlPlugin`、`qualcommPlugin`、`mediatekPlugin`、`realtekPlugin`（外置 DLL 兜底）。
    - `validateBroadcast` 统一识别所有原生 OEM 后端的 slot 状态与 `Registered` GATT 状态。
    - `desktop/discovery.go` 与前端 `Settings.svelte` / `model.ts` / `i18n.ts` 同步支持 `realtek-ioctl`、`qualcomm-hci`、`mediatek-ioctl` 选择项与诊断信息展示（含外置驱动目录及 PIE 状态）。

### P2.7：Intel Wi-Fi PIE (`MurocApi.dll`) 5GHz GO 信道偏好
- **修改文件**：`cmd/winrtbridge/Program.cs`、`internal/winrt/bridge.go`
- **实现细节**：
  - 新增 `IntelPieHelper`：
    - 通过 `DriverLocator` 查找 `MurocApi.dll`（优先 `HSHARE_DRIVERS_DIR` / `<exe_dir>\drivers\` / `%LOCALAPPDATA%\HShare\drivers\`，再回退注册表 `HKLM\SOFTWARE\Intel\Wireless\PROSetBinDir` 与 `C:\Program Files\Intel\WiFi\bin\MurocApi.dll`）。
    - 动态解析可选导出 `WifiPanSetPreferredChannelSettings`、`WifiPanResetPreferredChannelSettings`。
    - 在 `CmdP2pStart` 启动 Wi-Fi Direct GO 前（若存在 5GHz 首选信道且 PIE 可用），最佳努力调用优选信道设置；在 `StopP2pLocked()` 时调用 Reset 并安全释放句柄。未安装 `MurocApi.dll` 时静默跳过，不阻断直连。

### P2.8：DFTP 协商与 DFile 回退

`internal/proto/dtcpcmdconn.go` 提供 `OnDftpNativeRequest` 回调。桌面版暂未接入原生 TCP 数据传输，收到请求时会回复 `dftpCreateNativeSocketResponseNone`。支持回退的对端可继续使用 DFile。原生 DFTP 文件传输仍待实现和实机验证。

---

## 四、实施顺序与验证矩阵

1. **文档先行**：落盘 `docs/HPM-INTEGRATION-PLAN.md`（本文档）。
2. **协议层（P0.2 + P1.4 CCMP + P2.8）**：更新 `internal/proto/dtcpcmd.go`、`internal/proto/dtcpcmdconn.go`、`internal/ccmp/commands.go` 及对应单元测试。
3. **WinRT / 驱动桥接层（P0.1 + P1.4 WLAN GC + P1.6 原生 IOCTL/HCI + P2.7 Intel PIE）**：更新 `scripts/build.ps1`、`cmd/winrtbridge/Program.cs`、`internal/winrt/bridge.go`。
4. **节点调度层（P1.4 GC 协商 + P1.5 Same-LAN 快路径 + P1.6 发现插件）**：更新 `internal/node/node.go`、`internal/node/ble_session.go`、`internal/node/discovery_mode.go` 及单元测试。
5. **桌面应用与 UI 层（P0.3 冲突进程 + P1.6 前端选项与诊断）**：更新 `desktop/discovery.go`、`desktop/frontend/Settings.svelte`、`desktop/frontend/model.ts`、`desktop/frontend/i18n.ts` 及单元测试。
6. **全量构建与验证**：
   - `scripts/build.ps1 -BridgeOnly`（验证 C# `honshare-winrt.exe` 编译通过）
   - `go test ./cmd/... ./internal/...`
   - `go -C desktop test ./...`
   - `cd desktop/frontend && pnpm run check` 和 `pnpm run build`
   - `git diff --check` 与 `git status --short`（确保不破坏既有改动、不引入任何专有二进制文件）
