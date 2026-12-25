package node

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"honshare/internal/ccmp"
	"honshare/internal/dfile"
	"honshare/internal/proto"
	"honshare/internal/ui"
	"honshare/internal/winrt"
)

type bleAdvCache struct {
	addr               string
	addrType           string
	summary            string
	deviceHash         string
	name               string
	deviceType         int
	nearbyVer          int
	isHuawei           bool
	isShare            bool
	isPublish          bool
	rssi               int
	updated, lastShare time.Time
}

// p2pStarter abstracts WinRT Wi-Fi Direct Legacy AP GO startup/teardown so the
// complete BLE->CCMP->P2P->DTCP->DFile pipeline can also be verified in tests.
type p2pStarter interface {
	StartP2P(ssid, passphrase string) (*winrt.P2pInfo, error)
	StopP2P() error
}

// p2pGCConnector is optionally implemented by p2pStarter backends that can join
// a peer's GO SoftAP as a Wi-Fi STA (PC-as-GC fallback when GO startup fails or
// the peer requires GO role).
type p2pGCConnector interface {
	ConnectGC(ssid, passphrase string, freq int) (*winrt.P2pGCInfo, error)
	DisconnectGC() error
}

type winrtP2PStarter struct {
	b *winrt.Bridge
}

func (w winrtP2PStarter) StartP2P(ssid, pass string) (*winrt.P2pInfo, error) {
	return w.b.P2pStart(ssid, pass)
}
func (w winrtP2PStarter) StopP2P() error { return w.b.P2pStop() }
func (w winrtP2PStarter) ConnectGC(ssid, pass string, freq int) (*winrt.P2pGCInfo, error) {
	return w.b.P2pConnectGC(ssid, pass, 20000)
}
func (w winrtP2PStarter) DisconnectGC() error { return w.b.P2pDisconnectGC() }

// BLEInfo returns the node's local BLE / WinRT / OEM driver status for CLI and Web UI display.
func (n *Node) BLEInfo() map[string]any {
	n.bleMu.Lock()
	defer n.bleMu.Unlock()
	return map[string]any{
		"stop_unconfirmed":  n.stopUnconfirmed.Load(),
		"enabled":           n.bridge != nil && !n.bridge.Exited(),
		"ext_adv_supported": n.radio.ExtAdvSupported, "peripheral_supported": n.radio.PeripheralSupported,
		"radio_name": n.radio.RadioName, "radio_vendor": n.radio.RadioVendor,
		"radio_driver": n.radio.RadioDriver, "radio_hardware": n.radio.RadioHardware,
		"scan_status": n.bleScanStatus, "scan_error": n.bleScanError,
		"discovery_note": n.discoveryNote,
		"gatt_status":    n.bleGattStatus, "gatt_error": n.bleGattError, "publish_status": n.blePublishStatus, "slots": n.bleSlots,
		"ble_summary":              n.bleSummary,
		"bt_mac":                   n.btMac,
		"wifi_freq":                n.wifiFreq,
		"adv_mode":                 n.bleAdvMode,
		"supplemental":             n.bleSupplemental,
		"backend":                  n.bleBackend,
		"backend_used":             n.bleBackendUsed,
		"stack":                    n.protocolStack,
		"intel_ioctl_available":    intelPlugin.available(n.radio),
		"intel_ioctl_vendor":       n.radio.IntelIoctlVendor,
		"intel_api_ver":            n.radio.IntelApiVer,
		"realtek_ioctl_available":  realtekIoctlPlugin.available(n.radio),
		"qualcomm_hci_available":   qualcommPlugin.available(n.radio),
		"mediatek_ioctl_available": mediatekPlugin.available(n.radio),
		"realtek_dll_available":    n.radio.RealtekDllAvailable,
		"realtek_available":        realtekPlugin.available(n.radio),
		"realtek_dll_path":         n.radio.RealtekDllPath,
		"intel_pie_available":      n.radio.IntelPieAvailable,
		"intel_pie_path":           n.radio.IntelPiePath,
	}
}

func (n *Node) ensureRSAKey() error {
	n.bleMu.Lock()
	defer n.bleMu.Unlock()
	if n.rsaPriv != nil && len(n.rsaPubDER) > 0 {
		return nil
	}
	priv, pubDER, err := ccmp.GenerateRSAKeyPair()
	if err != nil {
		return err
	}
	n.rsaPriv = priv
	n.rsaPubDER = pubDER
	return nil
}

func (n *Node) startBLE() error {
	if err := n.ensureRSAKey(); err != nil {
		return fmt.Errorf("rsa keygen: %w", err)
	}
	b, err := winrt.StartWithDrivers(n.cfg.WinRTPath, n.cfg.DriversDir)
	if err != nil {
		return err
	}
	info, err := b.Info()
	if err != nil {
		_ = b.Close()
		return fmt.Errorf("winrt info: %w", err)
	}

	n.bleMu.Lock()
	n.bridge = b
	n.btMac = info.BtMac
	n.radio = *info
	if n.bleDebugSeen == nil {
		n.bleDebugSeen = map[string]time.Time{}
	}
	if info.WifiFreq > 0 {
		n.wifiFreq = info.WifiFreq
	} else {
		n.wifiFreq = 5180
	}
	n.bleMu.Unlock()

	b.OnAdvertising = func(tag, status, reason string) {
		n.bleMu.Lock()
		if tag == "scan" {
			n.bleScanStatus, n.bleScanError = status, reason
			if reason == "Success" {
				n.bleScanError = ""
			}
		}
		if tag == "gatt" && (!n.invisible.Load() || n.stopUnconfirmed.Load()) {
			n.bleGattStatus = status
			n.bleGattError = ""
			if reason != "" && reason != "Success" {
				n.bleGattError = reason
			}
		} else if tag == "single" && n.bleBackendUsed == "winrt" {
			n.blePublishStatus = status + "(" + reason + ")"
		}
		n.bleMu.Unlock()
		n.emit("advertising", "", "", nil)
	}
	b.OnBLEAdv = n.onBLEAdv
	b.OnGattServerConn = n.onBLEGattServerConn
	b.OnLog = func(msg string) {
		n.emit("log", "", "winrt: "+msg, nil)
	}

	if n.invisible.Load() {
		return b.ScanStart(true, false)
	}
	backend := n.cfg.BLEBackend
	if backend == "" {
		backend = "winrt"
	}
	mode := n.cfg.BLEAdvMode
	if mode == "" {
		mode = "single-legacy"
	}
	stack := n.cfg.ProtocolStack
	if stack == "" {
		stack = proto.StackDual
	}
	advRes, err := n.SetBLEConfig(backend, mode, stack)
	if err != nil && n.cfg.KeepBLEScanner {
		n.bleMu.Lock()
		n.bleGattError = err.Error()
		n.bleMu.Unlock()
		n.emit("error", "", "BLE advertising: "+err.Error(), nil)
	} else if err != nil {
		_ = b.Close()
		n.bleMu.Lock()
		n.bridge = nil
		n.bleMu.Unlock()
		return fmt.Errorf("ble adv start: %w", err)
	}

	if err := b.ScanStart(true, false); err != nil {
		n.emit("error", "", "ble scan start failed: "+err.Error(), nil)
	}

	n.emit("log", "", fmt.Sprintf("BLE ready: backend=%s(used=%v) stack=%s mode=%s summary=%s bt=%s freq=%dMHz adapter=%s adv=%v",
		backend, advRes["backend_used"], stack, mode, n.bleSummary, info.BtMac, n.wifiFreq,
		info.RadioVendor, advRes), advRes)
	return nil
}

// SetBLEAdvMode switches the BLE advertising mode while keeping the active backend and stack.
func (n *Node) SetBLEAdvMode(mode string) (map[string]any, error) {
	n.bleMu.Lock()
	backend := n.bleBackend
	stack := n.protocolStack
	n.bleMu.Unlock()
	return n.SetBLEConfig(backend, mode, stack)
}

// SetBLEConfig switches the BLE advertising backend ("winrt", "intel-ioctl", "realtek-ioctl",
// "qualcomm-hci", "mediatek-ioctl", "realtek-dll", "auto-oem"), WinRT adv mode, and protocol stack live.
func (n *Node) SetBLEConfig(backend, mode, stack string) (map[string]any, error) {
	n.bleMu.Lock()
	b := n.bridge
	extSupp := n.radio.ExtAdvSupported
	pubDER := n.rsaPubDER
	curBackend := n.bleBackend
	curMode := n.bleAdvMode
	curStack := n.protocolStack
	n.bleMu.Unlock()
	if b == nil {
		return nil, errors.New("ble bridge not running")
	}

	backend = strings.ToLower(strings.TrimSpace(backend))
	if backend == "" {
		backend = curBackend
	}
	if backend == "" {
		backend = "winrt"
	}
	switch backend {
	case "winrt", "intel-ioctl", "realtek-ioctl", "qualcomm-hci", "mediatek-ioctl", "realtek-dll", "auto-oem":
	default:
		return nil, fmt.Errorf("unknown ble backend %q (valid: winrt, intel-ioctl, realtek-ioctl, qualcomm-hci, mediatek-ioctl, realtek-dll, auto-oem)", backend)
	}

	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = curMode
	}
	if mode == "" {
		mode = "single-legacy"
	}

	stack = strings.ToLower(strings.TrimSpace(stack))
	if stack == "" {
		stack = curStack
	}
	if stack == "" {
		stack = proto.StackDual
	}
	switch stack {
	case proto.StackDual, proto.StackHonor, proto.StackHuawei:
	default:
		return nil, fmt.Errorf("unknown protocol stack %q (valid: dual, honor, huawei)", stack)
	}

	local := n.Info()
	flags := proto.BLEFlagsHonorPC
	bizData := proto.DefaultPCBusinessData
	svcFull := proto.EncodeBLESvcData(local.BtName)
	if stack == proto.StackHuawei || stack == proto.StackDual {
		// Huawei Share PC profile uses 0x53F8 (5G+NoGC full capability bits) and
		// 0x0F ScanRsp carrying TLV2 (nickName) + TLV3 (btName).
		flags = proto.BLEFlagsHuaweiPCManager
		svcFull = proto.EncodeBLESvcDataHuawei(local.Nickname, local.BtName)
	}
	if mode == "huawei" {
		flags = proto.BLEFlagsHuaweiPC
		bizData = proto.PublishOnlyPCBusinessData
	}

	mfg := proto.EncodeBLEMfgAdv(n.bleSummary, flags, bizData)
	mfgHonor := proto.EncodeBLEMfgAdv(n.bleSummary, proto.BLEFlagsHonorPC, proto.DefaultPCBusinessData)
	mfg7 := proto.EncodeBLEMfgAdvWithName(n.bleSummary, flags, bizData, local.BtName, 7)
	mfgFull := proto.EncodeBLEMfgAdvWithName(n.bleSummary, flags, bizData, local.BtName, 22)
	gatt0e18 := proto.EncodeBLEMfgAdvWithName(n.bleSummary, flags, bizData, local.BtName, 1)
	svcHonor := proto.EncodeBLESvcData(local.BtName)
	// Budget 18 bytes for the GATT name. Windows may still omit it if space is limited.
	svcGatt := proto.EncodeBLESvcDataMax(local.BtName, 16)
	// Fits alongside 20B 0x027D 0x0E in a single 31B legacy packet (20 + 8 = 28B AD + 3B Flags = 31B).
	svcShort2 := proto.EncodeBLESvcDataMax("PC", 2)

	secMfg1F, secSvc2F := proto.EncodeBLESecureAdv(pubDER, n.bleSummary)
	secMfg1E := proto.EncodeBLESecure1E(pubDER)

	// Build coordinated multi-adv slots for all supported multi-advertising drivers,
	// covering both HONOR Share and Huawei Share 3-slot advertising layouts.
	var oemSlots []winrt.AdvSlot
	switch stack {
	case proto.StackHonor:
		oemSlots = append(oemSlots, winrt.AdvSlot{
			MfgCompany: int(proto.BLECompanyHuawei),
			MfgData:    mfgHonor,
			SvcUUID:    int(proto.BLEServiceFE35),
			SvcData:    svcHonor,
		})
		if len(secMfg1F) > 0 {
			oemSlots = append(oemSlots, winrt.AdvSlot{
				MfgCompany: int(proto.BLECompanyHuawei),
				MfgData:    secMfg1F,
				SvcUUID:    int(proto.BLEServiceFE35),
				SvcData:    secSvc2F,
			})
		}
	case proto.StackHuawei:
		// Huawei Share 3-slot advertisement layout:
		//   Slot 0: 0x0E (0x53F8) + 0x0F (TLV2 nick + TLV3 btName)
		//   Slot 1: 0x1E (20B RSA HMAC-SHA256 hash)
		//   Slot 2: 0x1F (20B RSA hash) + 0x2F (HarmonyOS 4/Next correlation)
		oemSlots = append(oemSlots, winrt.AdvSlot{
			MfgCompany: int(proto.BLECompanyHuawei),
			MfgData:    mfg,
			SvcUUID:    int(proto.BLEServiceFE35),
			SvcData:    svcFull,
		})
		if len(secMfg1E) > 0 {
			oemSlots = append(oemSlots, winrt.AdvSlot{
				MfgCompany: int(proto.BLECompanyHuawei),
				MfgData:    secMfg1E,
			})
		}
		if len(secMfg1F) > 0 {
			oemSlots = append(oemSlots, winrt.AdvSlot{
				MfgCompany: int(proto.BLECompanyHuawei),
				MfgData:    secMfg1F,
				SvcUUID:    int(proto.BLEServiceFE35),
				SvcData:    secSvc2F,
			})
		}
	default: // proto.StackDual
		// Dual stack: Slot 0 carries Huawei/HONOR-compatible 0x0E (0x53F8) + 0x0F (TLV2+TLV3),
		// Slot 1 carries 0x1F + 0x2F (HarmonyOS + HONOR discovery correlation),
		// Slot 2 carries 0x1E (Huawei Share secure discovery).
		oemSlots = append(oemSlots, winrt.AdvSlot{
			MfgCompany: int(proto.BLECompanyHuawei),
			MfgData:    mfg,
			SvcUUID:    int(proto.BLEServiceFE35),
			SvcData:    svcFull,
		})
		if len(secMfg1F) > 0 {
			oemSlots = append(oemSlots, winrt.AdvSlot{
				MfgCompany: int(proto.BLECompanyHuawei),
				MfgData:    secMfg1F,
				SvcUUID:    int(proto.BLEServiceFE35),
				SvcData:    secSvc2F,
			})
		}
		if len(secMfg1E) > 0 {
			oemSlots = append(oemSlots, winrt.AdvSlot{
				MfgCompany: int(proto.BLECompanyHuawei),
				MfgData:    secMfg1E,
			})
		}
	}

	boolPtr := func(v bool) *bool { return &v }
	req := winrt.AdvStartReq{
		Backend:       backend,
		RealtekDll:    n.cfg.RealtekDLL,
		DriversDir:    n.cfg.DriversDir,
		Slots:         oemSlots,
		IntervalUnits: 0x50, // 50ms legacy ADV_IND interval for instant phone discovery
		MfgCompany:    int(proto.BLECompanyHuawei),
		MfgData:       mfg,
		SvcUUID:       int(proto.BLEServiceFE35),
		SvcData:       svcFull,
		GattServer:    true,
	}

	switch mode {
	case "compact":
		// Low-resource WinRT: one legacy manufacturer packet with the
		// real short name and a small, separately connectable FE35 service.
		if backend != "winrt" {
			return nil, errors.New("compact requires winrt")
		}
		compactAdvertisement(&req, mfg7, local.BtName)
	case "single-legacy", "compat":
		if mode == "compat" {
			if backend != "winrt" {
				return nil, errors.New("compat requires winrt")
			}
			req.Compatibility = compatPublishers(extSupp, mfg, proto.EncodeBLEExtendedNames(local.Nickname, local.BtName), mfg7, secMfg1F, secSvc2F, secMfg1E)
		}
		req.GattServiceData = svcGatt
		req.SingleLegacy = true
		req.SingleSvcData = svcShort2
		if mode == "compat" {
			compatIdentity(&req, mfg, mfg7, svcGatt)
		}
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
	case "single-0e-name":
		req.GattServiceData = svcGatt
		req.MfgData = mfg7
		req.MfgLegacy = boolPtr(true)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
	case "gatt-0e":
		req.GattServiceData = gatt0e18 // 18 bytes -> Started with full ServiceData in connectable ADV_IND
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
	case "gatt-0e-pure":
		req.GattServiceData = mfg // 16 bytes -> Started with full ServiceData in connectable ADV_IND
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
	case "gatt-0e-dual":
		req.GattServiceData = gatt0e18
		req.MfgLegacy = boolPtr(true)
		req.SvcLegacy = boolPtr(true)
		req.UseExtended = false
	case "gatt-svc":
		req.GattServiceData = svcGatt
		req.MfgLegacy = boolPtr(true)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
	case "ext":
		req.GattServiceData = svcGatt
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = extSupp
	case "ext-inline":
		req.GattServiceData = svcGatt
		req.ExtMfgData = mfgFull
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = extSupp
	case "sec":
		req.GattServiceData = svcGatt
		req.SingleLegacy = true
		req.SingleSvcData = svcShort2
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = false
		req.SecMfgData, req.SecSvcData = secMfg1F, secSvc2F
	case "huawei":
		req.GattServiceData = svcGatt
		req.SingleLegacy = true
		req.SingleSvcData = svcShort2
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = extSupp
		req.ExtMfgData = mfgFull
		req.SecMfgData, req.SecSvcData = secMfg1F, secSvc2F
	case "all":
		req.GattServiceData = gatt0e18
		req.SingleLegacy = true
		req.SingleSvcData = svcShort2
		req.MfgLegacy = boolPtr(false)
		req.SvcLegacy = boolPtr(false)
		req.UseExtended = extSupp
		req.ExtMfgData = mfgFull
		req.SecMfgData, req.SecSvcData = secMfg1F, secSvc2F
	default:
		return nil, fmt.Errorf("unknown ble adv mode %q (valid: single-legacy, compat, compact, single-0e-name, gatt-0e, gatt-0e-pure, gatt-svc, ext, ext-inline, sec, huawei, all)", mode)
	}

	res, err := b.AdvStart(req)
	if err != nil {
		return nil, err
	}
	used, _ := res["backend_used"].(string)
	if used == "" {
		used = backend
	}
	n.bleMu.Lock()
	n.bleGattStatus, _ = res["gatt_status"].(string)
	n.bleGattError, _ = res["gatt_error"].(string)
	n.blePublishStatus, _ = res["single_status"].(string)
	n.bleSupplemental = nil
	if states, ok := res["supplemental"].(map[string]any); ok {
		n.bleSupplemental = map[string]string{}
		for key, v := range states {
			if status, ok := v.(string); ok {
				n.bleSupplemental[key] = status
			}
		}
	}
	n.bleSlots = 0
	for _, key := range []string{"intel_slots", "realtek_slots", "qualcomm_slots", "mediatek_slots"} {
		if list, ok := res[key].([]any); ok {
			n.bleSlots = len(list)
		}
	}
	n.bleBackend = backend
	n.bleBackendUsed = used
	n.bleAdvMode = mode
	n.protocolStack = stack
	n.bleMu.Unlock()
	n.emit("log", "", fmt.Sprintf("BLE adv backend=%s(used=%s) stack=%s mode=%s -> %v", backend, used, stack, mode, res), res)
	return res, nil
}

func (n *Node) stopBLE() {
	n.bleMu.Lock()
	b := n.bridge
	n.bridge = nil
	n.bleMu.Unlock()
	if b != nil {
		_ = b.Close()
	}
}

func (n *Node) onBLEAdv(ev winrt.BLEAdvEvent) {
	if ev.Addr == "" {
		return
	}
	// Windows WinRT fires an AdvertisementReceived event with RSSI == -127
	// when a device goes out of range; ignore those sentinel events so stale
	// addresses are not re-inserted into the device table.
	if ev.RSSI <= -127 {
		return
	}
	if n.btMac != "" && strings.EqualFold(ev.Addr, n.btMac) {
		return
	}

	mfgList := make([]proto.BLEMfg, len(ev.Mfg))
	for i, m := range ev.Mfg {
		mfgList[i] = proto.BLEMfg{Company: m.Company, Data: m.Data}
	}
	secList := make([]proto.BLESection, len(ev.Sections))
	for i, s := range ev.Sections {
		secList[i] = proto.BLESection{Type: s.Type, Data: s.Data}
	}

	if n.cfg.DebugBLE {
		var sb strings.Builder
		fmt.Fprintf(&sb, "addr=%s(%s) type=%s rssi=%d name=%q", ev.Addr, ev.AddrType, ev.AdvType, ev.RSSI, ev.LocalName)
		for _, m := range ev.Mfg {
			fmt.Fprintf(&sb, " mfg:%04X=%s", m.Company, hex.EncodeToString(m.Data))
		}
		for _, s := range ev.Sections {
			fmt.Fprintf(&sb, " sec:%02X=%s", s.Type, hex.EncodeToString(s.Data))
		}
		rawLine := sb.String()
		dedupKey := ev.Addr + "|" + ev.AdvType + "|" + ev.LocalName
		for _, m := range ev.Mfg {
			dedupKey += fmt.Sprintf("|m%04x:%x", m.Company, m.Data)
		}
		for _, s := range ev.Sections {
			dedupKey += fmt.Sprintf("|s%02x:%x", s.Type, s.Data)
		}
		shouldLog := false
		now := time.Now()
		n.bleMu.Lock()
		if n.bleDebugSeen == nil {
			n.bleDebugSeen = map[string]time.Time{}
		}
		if prev, ok := n.bleDebugSeen[dedupKey]; !ok || now.Sub(prev) > 10*time.Second {
			n.bleDebugSeen[dedupKey] = now
			shouldLog = true
		}
		n.bleMu.Unlock()
		if shouldLog {
			n.emit("log", "", "BLE RX: "+rawLine, nil)
		}
	}

	info, ok := proto.DecodeBLEAdv(mfgList, secList)
	if !ok {
		// Even if this ScanResponse only has LocalName (no 0x027D/0xFE35), enrich an already-Share address.
		if ev.LocalName == "" {
			return
		}
		info = &proto.BLEAdvInfo{DeviceName: ev.LocalName}
	}
	if info.Summary != "" && strings.EqualFold(info.Summary, n.bleSummary) {
		return
	}

	now := time.Now()
	addrKey := strings.ToUpper(ev.Addr)

	n.bleMu.Lock()
	// Prune stale per-address cache entries.
	for k, c := range n.bleCache {
		if now.Sub(c.updated) > 25*time.Second {
			delete(n.bleCache, k)
		}
	}
	c := n.bleCache[addrKey]
	if c == nil || info.Summary != "" && c.summary != "" && !strings.EqualFold(info.Summary, c.summary) {
		c = &bleAdvCache{addr: addrKey, deviceType: proto.DevicePhone}
		n.bleCache[addrKey] = c
	}
	c.addrType = ev.AddrType
	c.rssi = ev.RSSI
	c.updated = now

	if info.Summary != "" {
		c.summary = info.Summary
	}
	if len(info.DeviceHash) == 20 {
		c.deviceHash = strings.ToUpper(hex.EncodeToString(info.DeviceHash))
	}
	if info.IsShare {
		c.isShare = true
		c.lastShare = now
		if info.Flags != 0 {
			c.isPublish = info.IsPublish
			c.deviceType = info.DeviceType
			c.isHuawei = info.IsHuawei
		}
		if info.NearbyVer > 0 {
			c.nearbyVer = info.NearbyVer
		}
	}
	if info.DeviceName != "" && (!strings.HasPrefix(c.name, strings.TrimSuffix(info.DeviceName, "...")) || len(info.DeviceName) > len(c.name)) {
		c.name = info.DeviceName
	} else if c.name == "" && ev.LocalName != "" && c.isShare {
		c.name = ev.LocalName
	}

	// Copy snapshot out while holding lock.
	snap := *c
	n.bleMu.Unlock()

	if !snap.isShare || now.Sub(snap.lastShare) > 5*time.Second {
		return
	}
	if snap.summary == "" && snap.name == "" {
		return
	}

	summary := snap.summary
	if summary == "" {
		summary = strings.ReplaceAll(snap.addr, ":", "")
	}
	nick := snap.name
	if nick == "" {
		nick = summary
	}

	d := proto.DeviceInfo{
		Magic:        proto.UDPMagic,
		Summary:      summary,
		BLESummary:   snap.summary,
		BLEPublish:   snap.isPublish,
		DeviceHash:   snap.deviceHash,
		Nickname:     nick,
		BtName:       nick,
		DeviceType:   snap.deviceType,
		ShareProto:   proto.ShareProto,
		ProtoVersion: proto.ProtoVersion,
		BLEAddr:      snap.addr,
		BLEAddrType:  snap.addrType,
		IsHuawei:     snap.isHuawei,
		NearbyVer:    snap.nearbyVer,
		RSSI:         snap.rssi,
		Transport:    "ble",
	}
	if n.table.Upsert(d) {
		n.emit("device_found", d.Summary, d.Nickname, d)
	}
}

// ------------------------------------------------------------------ Phone -> PC (Incoming BLE GATT Server)

func (n *Node) onBLEGattServerConn(st *winrt.GattStream) {
	if n.invisible.Load() || n.phonePaused.Load() {
		_ = st.Close()
		return
	}
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if b == nil {
		_ = st.Close()
		return
	}
	// If a previous incoming attempt is still stalled waiting for P2P TCP accept,
	// unblock it immediately so the phone's retry can proceed without waiting 30s.
	n.p2pWaitMu.Lock()
	if n.p2pWaitLn != nil {
		_ = n.p2pWaitLn.Close()
		n.p2pWaitLn = nil
	}
	n.p2pWaitMu.Unlock()

	n.emit("stage", "", ui.Text("接收 · 手机已发起蓝牙连接", "Receiving · Phone initiated a Bluetooth connection"), nil)
	n.emit("log", "", fmt.Sprintf("BLE GATT server connection from %s (mtu=%d)", st.ID(), st.MTU()), nil)
	if err := n.runBLEIncomingSession(st, winrtP2PStarter{b: b}); err != nil {
		n.emit("error", "", "BLE incoming session: "+err.Error(), nil)
	}
	// Re-arm OEM BLE advertising (Intel controllers stop connectable ADV_IND handles on connect).
	n.rearm(b)
}

func (n *Node) lookupPeerHuawei(peerSummary string, peerPubDER []byte) (isHuawei bool, matchedName string) {
	var peerHash string
	if dh := proto.BLEDeviceHash(peerPubDER); len(dh) == 20 {
		peerHash = strings.ToUpper(hex.EncodeToString(dh))
	}
	for _, d := range n.table.List() {
		if peerHash != "" && strings.EqualFold(d.DeviceHash, peerHash) {
			return d.IsHuawei, d.Nickname
		}
		if peerSummary != "" && (strings.EqualFold(d.BLESummary, peerSummary) || strings.EqualFold(d.Summary, peerSummary)) {
			return d.IsHuawei, d.Nickname
		}
	}
	n.bleMu.Lock()
	defer n.bleMu.Unlock()
	for _, c := range n.bleCache {
		if peerHash != "" && strings.EqualFold(c.deviceHash, peerHash) {
			return c.isHuawei, c.name
		}
		if peerSummary != "" && strings.EqualFold(c.summary, peerSummary) {
			return c.isHuawei, c.name
		}
	}
	return false, ""
}

func (n *Node) runBLEIncomingSession(bleStream io.ReadWriteCloser, p2p p2pStarter) error {
	defer bleStream.Close()
	if err := n.ensureRSAKey(); err != nil {
		return err
	}

	n.p2pMu.Lock()
	defer n.p2pMu.Unlock()
	if n.invisible.Load() || n.phonePaused.Load() {
		return errors.New(ui.Text("直连接收已关闭", "Direct reception is disabled."))
	}

	bleCCMP, err := ccmp.NewSession(bleStream, ccmp.SessionConfig{
		LocalSummary: n.bleSummary,
		LocalBtMac:   n.btMac,
		RSAKey:       n.rsaPriv,
		RSAPubDER:    n.rsaPubDER,
	})
	if err != nil {
		return err
	}
	setStreamReadDeadline(bleStream, 25*time.Second)
	if err := bleCCMP.HandshakeResponder(); err != nil {
		return fmt.Errorf("ble ccmp responder handshake: %w", err)
	}
	peerHash := ""
	if dh := proto.BLEDeviceHash(bleCCMP.PeerPubDER); len(dh) == 20 {
		peerHash = strings.ToUpper(hex.EncodeToString(dh))
	}
	n.emit("stage", "", ui.Text("接收 · 蓝牙握手完成", "Receiving · Bluetooth connected"), nil)
	n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE CCMP handshake OK (peer=%s ver=%d hash=%s)", bleCCMP.PeerSummary, bleCCMP.PeerVersion, peerHash), nil)

	// Wait for peer's CMD_DATA_CHANNEL_NEGOTIATION_REQ (mod=4, cmd=1).
	var ab *ccmp.P2pAbility
	for i := 0; i < 8; i++ {
		mod, pt, err := bleCCMP.Recv()
		if err != nil {
			return fmt.Errorf("ble wait nego req: %w", err)
		}
		if mod == ccmp.ModResource {
			cmd, val, err := ccmp.ParseResourceCmd(pt)
			if err == nil && cmd == ccmp.ResCmdNegoReq {
				ab, err = ccmp.ParseNegoReq(val)
				if err != nil {
					return fmt.Errorf("parse nego req: %w", err)
				}
				break
			}
			n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE CCMP pre-nego mod=4 cmd=%d hex=%x", cmd, val), nil)
		} else {
			n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE CCMP pre-nego mod=%d hex=%x", mod, pt), nil)
		}
	}
	setStreamReadDeadline(bleStream, 0)
	if ab == nil {
		return errors.New("ble: peer did not send data channel negotiation req")
	}
	// Cross-check RSA DeviceHash (40-hex), tag-13 PeerBLESummary, & CCMP PeerSummary against discovered devices.
	lookupSum := ab.PeerBLESummary
	if lookupSum == "" {
		lookupSum = bleCCMP.PeerSummary
	}
	knownHuawei, knownName := n.lookupPeerHuawei(lookupSum, bleCCMP.PeerPubDER)
	if !knownHuawei && ab.PeerBLESummary != "" && bleCCMP.PeerSummary != ab.PeerBLESummary {
		knownHuawei, knownName = n.lookupPeerHuawei(bleCCMP.PeerSummary, bleCCMP.PeerPubDER)
	}
	if knownHuawei {
		ab.PeerIsHuawei = true
	} else if !ab.PeerIsHuawei {
		n.bleMu.Lock()
		st := n.protocolStack
		n.bleMu.Unlock()
		if st == proto.StackHuawei {
			ab.PeerIsHuawei = true
		}
	}
	n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE NegoReq biz=%d/%d ch=%d go=%v gc=%v 5g=%v apFreq=%d bleSum=%s peerHuawei=%v(known=%v name=%q)",
		ab.BusinessID, ab.BusinessType, ab.ReqChannel, ab.CanBeGO, ab.CanBeGC, ab.Supports5G, ab.APFreq, ab.PeerBLESummary, ab.PeerIsHuawei, knownHuawei, knownName), nil)

	// Start Wi-Fi Direct Legacy AP GO (or fall back to PC-as-GC when GO fails or peer requires GO).
	var (
		p2pConn     net.Conn
		localBindIP string
		p2pCleanup  func()
	)
	gcConn, hasGC := p2p.(p2pGCConnector)
	wantGC := hasGC && !ab.CanBeGC && ab.CanBeGO
	var p2pInfo *winrt.P2pInfo
	if !wantGC {
		p2pInfo, err = p2p.StartP2P("", "")
		if err != nil {
			if hasGC && ab.CanBeGO {
				n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("P2P GO start failed (%v); falling back to PC-as-GC role", err), nil)
				wantGC = true
			} else {
				return fmt.Errorf("start p2p go: %w", err)
			}
		}
	}

	if wantGC {
		conn, _, locIP, cleanup, gerr := n.connectAsP2PGC(bleStream, bleCCMP, gcConn, ab)
		if gerr != nil {
			return fmt.Errorf("p2p gc fallback: %w", gerr)
		}
		p2pConn = conn
		localBindIP = locIP
		p2pCleanup = cleanup
	} else {
		p2pCleanup = func() { _ = p2p.StopP2P() }
		p2pLn, err := listenP2PTCP(p2pInfo.GoIP)
		if err != nil {
			p2pCleanup()
			return fmt.Errorf("listen p2p tcp: %w", err)
		}
		defer p2pLn.Close()
		p2pPort := p2pLn.Addr().(*net.TCPAddr).Port
		localBindIP = p2pInfo.GoIP

		n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("Wi-Fi Direct GO started: ssid=%s ip=%s port=%d freq=%d transport=%s huawei=%v",
			p2pInfo.SSID, p2pInfo.GoIP, p2pPort, p2pInfo.Freq, p2pInfo.Transport, ab.PeerIsHuawei), nil)

		// Send P2P credentials over BLE CCMP.
		if ab.PeerIsHuawei {
			gcInfo := ccmp.FormatGcInfoHuawei(p2pInfo.GoIP, p2pInfo.SSID, p2pInfo.P2pMac, p2pInfo.Passphrase, p2pInfo.Freq, p2pPort)
			n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE send GcInfo(huawei): ip=%s ssid=%s mac=%s freq=%d port=%d",
				p2pInfo.GoIP, p2pInfo.SSID, p2pInfo.P2pMac, p2pInfo.Freq, p2pPort), nil)
			if err := bleCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendGcInfo, gcInfo)); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send gc info (huawei): %w", err)
			}
		} else {
			if err := bleCCMP.Send(ccmp.ModResource, ccmp.EncodeNegoResp(ab.ReqChannel, ccmp.P2pRoleGO, uint32(p2pInfo.Freq))); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send nego resp (honor): %w", err)
			}
			gcInfo := ccmp.FormatGcInfoHonor(p2pInfo.GoIP, p2pInfo.SSID, p2pInfo.P2pMac, p2pInfo.Passphrase, p2pInfo.Freq, p2pPort)
			if err := bleCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendGcInfo, gcInfo)); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send gc info (honor): %w", err)
			}
		}

		// Pump/log any follow-up BLE CCMP messages (e.g. KeepAlive/BtMac/ReqJoinIn) while phone joins SoftAP.
		blePumpDone := make(chan struct{})
		go func() {
			defer close(blePumpDone)
			for {
				mod, pt, rerr := bleCCMP.Recv()
				if rerr != nil {
					return
				}
				n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("BLE CCMP post-gc mod=%d hex=%x", mod, pt), nil)
			}
		}()

		// Accept P2P TCP connection from phone (give phone time to join SoftAP + DHCP).
		n.p2pWaitMu.Lock()
		n.p2pWaitLn = p2pLn
		n.p2pWaitMu.Unlock()
		p2pConn, err = acceptWithTimeout(p2pLn, 30*time.Second)
		n.p2pWaitMu.Lock()
		if n.p2pWaitLn == p2pLn {
			n.p2pWaitLn = nil
		}
		n.p2pWaitMu.Unlock()
		if err != nil {
			p2pCleanup()
			return fmt.Errorf("accept p2p tcp: %w", err)
		}
		_ = p2pLn.Close()
	}
	defer p2pCleanup()
	defer p2pConn.Close()
	enableTCPKeepAlive(p2pConn)

	p2pCCMP, err := ccmp.NewSession(p2pConn, ccmp.SessionConfig{
		LocalSummary: n.bleSummary,
		LocalBtMac:   n.btMac,
		RSAKey:       n.rsaPriv,
		RSAPubDER:    n.rsaPubDER,
	})
	if err != nil {
		return err
	}
	_ = p2pConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := p2pCCMP.HandshakeResponder(); err != nil {
		return fmt.Errorf("p2p ccmp responder handshake: %w", err)
	}
	_ = p2pConn.SetDeadline(time.Time{})
	n.emit("stage", "", ui.Text("接收 · ", "Receiving · ")+connectionStage(wantGC, p2pInfo), nil)
	n.emit("log", p2pCCMP.PeerSummary, fmt.Sprintf("P2P TCP CCMP ready from %s", p2pConn.RemoteAddr().String()), nil)

	return n.serveP2PIncomingDTCP(p2pCCMP, p2pConn, localBindIP)
}

func (n *Node) serveP2PIncomingDTCP(p2pCCMP *ccmp.Session, p2pConn net.Conn, goIP string) error {
	ctx, cancel := context.WithCancel(context.Background())

	previewCh := make(chan *proto.DTCPPreview, 1)
	dtcpDone := make(chan error, 1)
	var dtcpErrMu sync.Mutex
	var dtcpFinalErr error
	var dtcpFinished bool
	var listenersMu sync.Mutex
	var openListeners []net.Listener
	defer func() {
		listenersMu.Lock()
		for _, ln := range openListeners {
			_ = ln.Close()
		}
		listenersMu.Unlock()
	}()

	var wg sync.WaitGroup
	defer wg.Wait()
	// Register cancel AFTER wg.Wait so defer LIFO cancels ctx BEFORE waiting for goroutines.
	defer cancel()

	// Watch dtcpDone: once DTCP:Cmd ends (completed, canceled, rejected, or errored),
	// give the phone a brief 2s grace window to send P2pCmdDisconnectReq, then close
	// p2pConn so p2pCCMP.Recv() cannot hang indefinitely on a half-open Wi-Fi Direct link.
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case derr := <-dtcpDone:
			dtcpErrMu.Lock()
			dtcpFinalErr = derr
			dtcpFinished = true
			dtcpErrMu.Unlock()
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
				if p2pConn != nil {
					_ = p2pConn.Close()
				}
			}
		case <-ctx.Done():
		}
	}()

	for {
		mod, pt, err := p2pCCMP.Recv()
		if err != nil {
			dtcpErrMu.Lock()
			fin, derr := dtcpFinished, dtcpFinalErr
			dtcpErrMu.Unlock()
			if fin {
				return derr
			}
			// If DTCP already finished cleanly, EOF on P2P CCMP is expected.
			select {
			case derr = <-dtcpDone:
				return derr
			default:
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}

		switch mod {
		case ccmp.ModResource:
			cmd, val, err := ccmp.ParseResourceCmd(pt)
			if err != nil {
				continue
			}
			if cmd == ccmp.ResCmdSocketCreateReq {
				req, err := ccmp.ParseSocketCreateReq(val)
				if err != nil {
					continue
				}
				ln, err := listenP2PTCP(goIP)
				if err != nil {
					_ = p2pCCMP.Send(ccmp.ModResource, ccmp.EncodeSocketCreateResp(ccmp.SocketCreateResp{
						Result: 1, BusinessID: req.BusinessID, BusinessType: req.BusinessType, Tag: req.Tag, ChannelID: req.ChannelID,
					}))
					continue
				}
				listenersMu.Lock()
				openListeners = append(openListeners, ln)
				listenersMu.Unlock()

				port := ln.Addr().(*net.TCPAddr).Port
				n.emit("log", p2pCCMP.PeerSummary, fmt.Sprintf("P2P SocketCreateReq tag=%q biz=%d/%d ch=%d -> listen :%d",
					req.Tag, req.BusinessID, req.BusinessType, req.ChannelID, port), nil)
				if err := p2pCCMP.Send(ccmp.ModResource, ccmp.EncodeSocketCreateResp(ccmp.SocketCreateResp{
					Result:       0,
					Port:         uint32(port),
					BusinessID:   req.BusinessID,
					BusinessType: req.BusinessType,
					Tag:          req.Tag,
					ChannelID:    req.ChannelID,
				})); err != nil {
					_ = ln.Close()
					return err
				}

				switch req.Tag {
				case "DTCP:Cmd":
					wg.Add(1)
					go func(l net.Listener) {
						defer wg.Done()
						defer l.Close()
						err := n.handleP2PDTCPCmdReceiver(ctx, l, p2pCCMP.PeerSummary, previewCh)
						select {
						case dtcpDone <- err:
						default:
						}
					}(ln)
				case "DTCP:Data":
					wg.Add(1)
					go func(l net.Listener) {
						defer wg.Done()
						defer l.Close()
						n.handleP2PDTCPDataReceiver(ctx, l, previewCh)
					}(ln)
				default:
					_ = ln.Close()
				}
			}

		case ccmp.ModWifiP2p:
			cmd, _, err := ccmp.ParseP2pCmd(pt)
			if err != nil {
				continue
			}
			if cmd == ccmp.P2pCmdDisconnectReq {
				_ = p2pCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdDisconnectResp, ""))
				return nil
			}
		}
	}
}

func (n *Node) handleP2PDTCPDataReceiver(ctx context.Context, ln net.Listener, previewCh chan<- *proto.DTCPPreview) {
	c, err := acceptWithTimeout(ln, 20*time.Second)
	if err != nil {
		n.emit("error", "", "DTCP:Data accept: "+err.Error(), nil)
		return
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	preview, err := proto.ReadDTCPPreview(c)
	if err != nil {
		n.emit("error", "", "DTCP:Data read preview: "+err.Error(), nil)
		return
	}
	n.emit("stage", "", ui.Text("接收 · 已收到文件预览", "Receiving · File preview received"), nil)
	n.emit("log", "", fmt.Sprintf("DTCP:Data preview OK: sender=%q type=%d total=%d files=%d thumbs=%d",
		preview.SenderName, preview.PreviewType, preview.TotalSize, len(preview.Files), len(preview.Thumbnails)), nil)
	// Reply empty header image (0x00000000) immediately as expected by Huawei/HONOR DTCP.
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if werr := proto.WriteDTCPHeaderImage(c, nil); werr != nil {
		n.emit("error", "", "DTCP:Data write headerImage: "+werr.Error(), nil)
	} else {
		n.emit("log", "", fmt.Sprintf("DTCP:Data TX headerImage=0B @%s", time.Now().Format("15:04:05.000")), nil)
	}
	select {
	case previewCh <- preview:
	default:
	}
	// Keep DTCP:Data socket open until peer closes or P2P session ends.
	_ = c.SetReadDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [64]byte
		for {
			nr, rerr := c.Read(b[:])
			if nr > 0 {
				n.emit("log", "", fmt.Sprintf("DTCP:Data RX extra %dB hex=%x", nr, b[:nr]), nil)
			}
			if rerr != nil {
				n.emit("log", "", fmt.Sprintf("DTCP:Data closed: %v @%s", rerr, time.Now().Format("15:04:05.000")), nil)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (n *Node) handleP2PDTCPCmdReceiver(ctx context.Context, ln net.Listener, peerSummary string, previewCh <-chan *proto.DTCPPreview) error {
	c, err := acceptWithTimeout(ln, 20*time.Second)
	if err != nil {
		return fmt.Errorf("accept DTCP:Cmd: %w", err)
	}
	defer c.Close()

	tc := proto.NewDTCPTextConn(c)
	sessDigits := randomSessionDigits()

	var preview *proto.DTCPPreview
	taskID := fmt.Sprintf("r%d", n.nextID.Add(1))
	var expectedFiles int
	var receivedFiles int
	var receivedBytes int64
	var recvMu sync.Mutex
	var savedNames []string
	var taskCreated bool
	peerCancelCh := make(chan struct{})
	var peerCancelOnce sync.Once
	signalPeerCancel := func() { peerCancelOnce.Do(func() { close(peerCancelCh) }) }

	defer func() {
		n.dfileHookMu.Lock()
		n.dfileHook = nil
		n.dfileHookMu.Unlock()
		if n.dfileSrv != nil {
			n.dfileSrv.Reset()
		}
	}()

	hooks := proto.DTCPReceiverHooks{
		WaitPreview: func() error {
			select {
			case p := <-previewCh:
				preview = p
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Second):
				return errors.New("dtcp: timeout waiting for DTCP:Data preview")
			}
		},
		OnPeerCancel: signalPeerCancel,
		WaitDecision: func() (bool, error) {
			peerName := peerSummary
			var metaFiles []proto.FileMeta
			var fileNames []string
			var totalBytes int64
			if preview != nil {
				if preview.SenderName != "" {
					peerName = preview.SenderName
				}
				totalBytes = int64(preview.TotalSize)
				expectedFiles = len(preview.Files)
				for _, f := range preview.Files {
					fileNames = append(fileNames, f.FileName)
					metaFiles = append(metaFiles, proto.FileMeta{
						TaskID:   taskID,
						FileName: f.FileName,
						FileType: fileType(f.FileName),
						Size:     int64(f.Size),
						FileNum:  len(preview.Files),
					})
				}
			}
			peerInfo := proto.DeviceInfo{
				Summary:    peerSummary,
				BLESummary: peerSummary,
				Nickname:   peerName,
				BtName:     peerName,
				DeviceType: proto.DevicePhone,
				Transport:  "ble",
			}
			inc := &Incoming{
				ID:       taskID,
				Peer:     peerInfo,
				Decision: make(chan bool, 1),
				Received: make(chan Result, 1),
				Meta: proto.MetaFrame{
					Kind:   "file",
					TaskID: taskID,
					Device: peerName,
					BtName: peerName,
					Files:  metaFiles,
					Total:  totalBytes,
					Time:   time.Now().UnixMilli(),
				},
			}
			n.addTask(TaskInfo{
				ID:       taskID,
				Dir:      "recv",
				Peer:     peerSummary,
				PeerName: pick(peerName, peerSummary),
				Kind:     "file",
				Files:    fileNames,
				Bytes:    totalBytes,
				State:    "pending",
				Started:  time.Now(),
			})
			taskCreated = true

			accept := n.cfg.AutoAccept
			peerCanceled := false
			if !accept {
				n.mu.Lock()
				n.pending[taskID] = inc
				n.mu.Unlock()
				n.emit("incoming", peerSummary, fmt.Sprintf("%s wants to send %d file(s)", peerName, len(fileNames)), inc)
				select {
				case accept = <-inc.Decision:
				case <-peerCancelCh:
					accept = false
					peerCanceled = true
				case <-time.After(60 * time.Second):
					accept = false
				case <-n.stop:
					accept = false
				case <-ctx.Done():
					accept = false
				}
				n.mu.Lock()
				delete(n.pending, taskID)
				inc.Decided = true
				n.mu.Unlock()
			}
			if peerCanceled {
				n.updateTask(taskID, func(t *TaskInfo) { t.State = "canceled"; t.Error = "canceled by sender" })
				n.emit("reject", peerSummary, "transfer canceled by sender", taskID)
				return false, errors.New("dtcp: transfer canceled by sender")
			}
			if !accept {
				n.updateTask(taskID, func(t *TaskInfo) { t.State = "rejected"; t.Error = "rejected" })
				n.emit("reject", peerSummary, "transfer rejected", taskID)
				return false, nil
			}
			n.updateTask(taskID, func(t *TaskInfo) { t.State = "running" })
			n.emit("accept", peerSummary, "transfer accepted", taskID)
			return true, nil
		},
		OnStartDFileServer: func() error {
			if n.dfileConn == nil {
				if err := n.startDFile(); err != nil {
					return err
				}
			}
			n.dfileHookMu.Lock()
			remaining := make(map[string][]uint64)
			if n.cfg.RequireDFileSession && preview != nil {
				for _, file := range preview.Files {
					remaining[file.FileName] = append(remaining[file.FileName], file.Size)
				}
			}
			n.dfileHook = func(name string, data []byte) (bool, error) {
				if n.cfg.RequireDFileSession {
					recvMu.Lock()
					sizes := remaining[name]
					if len(sizes) == 0 || sizes[0] != uint64(len(data)) {
						recvMu.Unlock()
						err := fmt.Errorf("DFile: file does not match accepted preview (%d bytes)", len(data))
						n.emit("error", peerSummary, err.Error(), taskID)
						return true, err
					}
					remaining[name] = sizes[1:]
					recvMu.Unlock()
				}
				if err := dfile.SaveFile(n.Config().ReceiveDir)(name, data); err != nil {
					n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
					n.emit("error", peerSummary, "DFile save: "+err.Error(), taskID)
					return true, err
				}
				recvMu.Lock()
				receivedFiles++
				receivedBytes += int64(len(data))
				savedNames = append(savedNames, name)
				doneBytes := receivedBytes
				doneFiles := receivedFiles
				expFiles := expectedFiles
				recvMu.Unlock()

				n.updateTask(taskID, func(t *TaskInfo) {
					t.Done = doneBytes
					if t.Bytes < doneBytes {
						t.Bytes = doneBytes
					}
					if expFiles > 0 && doneFiles >= expFiles {
						t.State = "done"
					}
				})
				n.emit("progress", peerSummary, "", map[string]any{
					"id": taskID, "dir": "recv", "done": doneBytes, "name": name,
				})
				return true, nil
			}
			n.dfileHookMu.Unlock()
			return nil
		},
		OnTrace: func(dir, line string) {
			n.emit("log", peerSummary, fmt.Sprintf("DTCP:Cmd %s %q @%s", dir, line, time.Now().Format("15:04:05.000")), nil)
		},
		MinPreviewOKDelay: 60 * time.Millisecond,
		MinConfirmDelay:   500 * time.Millisecond,
	}

	st, err := tc.RunDTCPReceiverInteractive(proto.DTCPVersionPC, sessDigits, hooks)
	if err != nil {
		if taskCreated {
			n.updateTask(taskID, func(t *TaskInfo) {
				if t.State != "rejected" && t.State != "done" {
					t.State = "error"
					t.Error = err.Error()
				}
			})
		}
		return err
	}
	if taskCreated {
		recvMu.Lock()
		doneBytes := receivedBytes
		names := append([]string(nil), savedNames...)
		recvMu.Unlock()
		switch {
		case st.Canceled:
			n.updateTask(taskID, func(t *TaskInfo) {
				if t.State != "rejected" && t.State != "done" {
					t.State = "canceled"
					t.Error = "canceled by sender"
				}
			})
			n.emit("reject", peerSummary, fmt.Sprintf("transfer canceled by sender (%d file(s) received)", len(names)), taskID)
		case st.Rejected:
			n.updateTask(taskID, func(t *TaskInfo) {
				if t.State != "done" {
					t.State = "rejected"
					t.Error = "rejected"
				}
			})
			n.emit("reject", peerSummary, "transfer rejected", taskID)
		case len(names) < expectedFiles || len(names) == 0:
			n.updateTask(taskID, func(t *TaskInfo) {
				if t.State != "rejected" && t.State != "done" {
					t.State = "error"
					t.Error = "connection closed before completion"
				}
			})
			n.emit("error", peerSummary, "transfer interrupted before completion", taskID)
		default:
			n.updateTask(taskID, func(t *TaskInfo) {
				if t.State != "rejected" && t.State != "error" {
					t.State = "done"
					if doneBytes > 0 {
						t.Done = doneBytes
					}
				}
			})
			n.emit("done", peerSummary, fmt.Sprintf("received %d file(s): %s", len(names), strings.Join(names, ", ")),
				map[string]any{"id": taskID, "files": names, "bytes": doneBytes, "session": st.Session})
		}
	}
	return nil
}

// ------------------------------------------------------------------ PC -> Phone (Outgoing BLE GATT Client)

func (n *Node) sendBLEFiles(d proto.DeviceInfo, taskID string, metas []proto.FileMeta, total int64) (string, error) {
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if b == nil {
		return "", errors.New("ble bridge not running")
	}

	dfileInfos, fileDatas := dfileSources(metas)
	previewFiles := make([]proto.DTCPPreviewFile, 0, len(metas))
	fileNames := make([]string, 0, len(metas))
	for _, m := range metas {
		previewFiles = append(previewFiles, proto.DTCPPreviewFile{
			FileName:    m.FileName,
			DisplayName: m.FileName,
			Size:        uint64(m.Size),
			MimeType:    proto.DTCPMimeTypeForName(m.FileName),
		})

		fileNames = append(fileNames, m.FileName)
	}

	n.addTask(TaskInfo{
		ID:       taskID,
		Dir:      "send",
		Peer:     d.Summary,
		PeerName: pick(d.Nickname, d.Summary),
		Kind:     "file",
		Files:    fileNames,
		Bytes:    total,
		State:    "pending",
		Started:  time.Now(),
	})

	// Ensure OEM BLE advertising is re-armed after outbound GATT Client activity.
	defer func() { n.rearm(b) }()

	err := n.withSendProfile(n.SetBLEConfig, func() error {
		n.emit("stage", "", ui.Text("发送 · 正在连接手机蓝牙", "Sending · Connecting via Bluetooth"), nil)
		gattStream, err := b.GattClientConnect(d.BLEAddr, d.BLEAddrType, 15000)
		if err != nil {
			return fmt.Errorf("BLE GATT connect: %w", err)
		}
		return n.runBLEOutgoingSession(d, taskID, gattStream, winrtP2PStarter{b: b}, previewFiles, dfileInfos, fileDatas, total)
	})
	if err != nil {
		n.updateTask(taskID, func(t *TaskInfo) {
			if t.State != "rejected" {
				t.State = "error"
				t.Error = err.Error()
			}
		})
		n.emit("error", d.Summary, "BLE send failed: "+err.Error(), taskID)
		return taskID, err
	}
	n.updateTask(taskID, func(t *TaskInfo) { t.State = "done"; t.Done = total })
	n.emit("done", d.Summary, fmt.Sprintf("sent %d file(s) to %s", len(fileNames), pick(d.Nickname, d.Summary)), taskID)
	return taskID, nil
}

func (n *Node) runBLEOutgoingSession(
	d proto.DeviceInfo,
	taskID string,
	bleStream io.ReadWriteCloser,
	p2p p2pStarter,
	previewFiles []proto.DTCPPreviewFile,
	dfileInfos []proto.DFileFileInfo,
	fileDatas []dfile.Source,
	total int64,
) error {
	bleClosed := false
	closeBLE := func() {
		if !bleClosed {
			bleClosed = true
			_ = bleStream.Close()
		}
	}
	defer closeBLE()

	if err := n.ensureRSAKey(); err != nil {
		return err
	}

	// withSendProfile owns p2pMu from radio preparation through disconnect.
	// 1. BLE GATT CCMP Initiator handshake.
	bleCCMP, err := ccmp.NewSession(bleStream, ccmp.SessionConfig{
		LocalSummary: n.bleSummary,
		LocalBtMac:   n.btMac,
		RSAKey:       n.rsaPriv,
		RSAPubDER:    n.rsaPubDER,
	})
	if err != nil {
		return err
	}
	setStreamReadDeadline(bleStream, 25*time.Second)
	if err := bleCCMP.HandshakeInitiator(); err != nil {
		return fmt.Errorf("ble ccmp initiator handshake: %w", err)
	}
	n.emit("stage", "", ui.Text("发送 · 蓝牙握手完成", "Sending · Bluetooth connected"), nil)
	n.emit("log", d.Summary, fmt.Sprintf("BLE GATT CCMP connected to %s (peer=%s)", d.Nickname, bleCCMP.PeerSummary), nil)

	// 2. Send PC summary (mod=33, cmd=9) as observed in real HONOR PC -> Mate 60 Pro capture.
	if err := bleCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendPcSummary, n.bleSummary)); err != nil {
		return fmt.Errorf("ble send pc summary: %w", err)
	}

	// 3. Wait for phone's CMD_DATA_CHANNEL_NEGOTIATION_REQ (mod=4, cmd=1).
	var ab *ccmp.P2pAbility
	for i := 0; i < 8; i++ {
		mod, pt, err := bleCCMP.Recv()
		if err != nil {
			return fmt.Errorf("ble wait phone nego req: %w", err)
		}
		if mod == ccmp.ModResource {
			cmd, val, err := ccmp.ParseResourceCmd(pt)
			if err == nil && cmd == ccmp.ResCmdNegoReq {
				ab, err = ccmp.ParseNegoReq(val)
				if err != nil {
					return fmt.Errorf("parse phone nego req: %w", err)
				}
				break
			}
		}
	}
	setStreamReadDeadline(bleStream, 0)
	if ab == nil {
		return errors.New("ble: phone did not send data channel negotiation req")
	}
	isHuawei := ab.PeerIsHuawei || d.IsHuawei

	// 4. Start Wi-Fi Direct Legacy AP GO (or fall back to PC-as-GC when GO fails or peer requires GO).
	var (
		p2pConn    net.Conn
		phoneIP    string
		p2pCleanup func()
	)
	gcConn, hasGC := p2p.(p2pGCConnector)
	wantGC := hasGC && !ab.CanBeGC && ab.CanBeGO
	var p2pInfo *winrt.P2pInfo
	if !wantGC {
		p2pInfo, err = p2p.StartP2P("", "")
		if err != nil {
			if hasGC && ab.CanBeGO {
				n.emit("log", d.Summary, fmt.Sprintf("P2P GO start failed (%v); falling back to PC-as-GC role", err), nil)
				wantGC = true
			} else {
				return fmt.Errorf("start p2p go: %w", err)
			}
		}
	}

	if wantGC {
		conn, goIP, _, cleanup, gerr := n.connectAsP2PGC(bleStream, bleCCMP, gcConn, ab)
		if gerr != nil {
			return fmt.Errorf("p2p gc fallback: %w", gerr)
		}
		p2pConn = conn
		phoneIP = goIP
		p2pCleanup = cleanup
	} else {
		p2pCleanup = func() { _ = p2p.StopP2P() }
		p2pLn, err := listenP2PTCP(p2pInfo.GoIP)
		if err != nil {
			p2pCleanup()
			return fmt.Errorf("listen p2p tcp: %w", err)
		}
		defer p2pLn.Close()
		p2pPort := p2pLn.Addr().(*net.TCPAddr).Port

		// 5. Send GO credentials to phone over BLE CCMP.
		if isHuawei {
			gcInfo := ccmp.FormatGcInfoHuawei(p2pInfo.GoIP, p2pInfo.SSID, p2pInfo.P2pMac, p2pInfo.Passphrase, p2pInfo.Freq, p2pPort)
			if err := bleCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendGcInfo, gcInfo)); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send gc info: %w", err)
			}
		} else {
			if err := bleCCMP.Send(ccmp.ModResource, ccmp.EncodeNegoResp(ab.ReqChannel, ccmp.P2pRoleGO, uint32(p2pInfo.Freq))); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send nego resp: %w", err)
			}
			gcInfo := ccmp.FormatGcInfoHonor(p2pInfo.GoIP, p2pInfo.SSID, p2pInfo.P2pMac, p2pInfo.Passphrase, p2pInfo.Freq, p2pPort)
			if err := bleCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendGcInfo, gcInfo)); err != nil {
				p2pCleanup()
				return fmt.Errorf("ble send gc info (honor): %w", err)
			}
		}

		// 6. Accept P2P TCP connection from phone.
		p2pConn, err = acceptWithTimeout(p2pLn, 30*time.Second)
		if err != nil {
			p2pCleanup()
			return fmt.Errorf("accept p2p tcp from phone: %w", err)
		}
		_ = p2pLn.Close()
		phoneIP = p2pConn.RemoteAddr().(*net.TCPAddr).IP.String()
	}
	defer p2pCleanup()
	defer p2pConn.Close()
	enableTCPKeepAlive(p2pConn)
	p2pCCMP, err := ccmp.NewSession(p2pConn, ccmp.SessionConfig{
		LocalSummary: n.bleSummary,
		LocalBtMac:   n.btMac,
		RSAKey:       n.rsaPriv,
		RSAPubDER:    n.rsaPubDER,
	})
	if err != nil {
		return err
	}
	_ = p2pConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := p2pCCMP.HandshakeInitiator(); err != nil {
		return fmt.Errorf("p2p ccmp initiator handshake: %w", err)
	}
	_ = p2pConn.SetDeadline(time.Time{})
	// Disconnect BLE GATT once P2P CCMP is established (matches real HONOR PC behavior).
	closeBLE()

	n.emit("stage", "", ui.Text("发送 · ", "Sending · ")+connectionStage(wantGC, p2pInfo), nil)
	// 7. Request DTCP:Cmd port on phone and connect.
	cmdPort, err := requestRemoteSocket(p2pCCMP, p2pConn, "DTCP:Cmd")
	if err != nil {
		return fmt.Errorf("create DTCP:Cmd: %w", err)
	}
	localIP := p2pConn.LocalAddr().(*net.TCPAddr).IP
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: localIP}, Timeout: 10 * time.Second}
	cmdConn, err := dialer.Dial("tcp4", net.JoinHostPort(phoneIP, fmt.Sprint(cmdPort)))
	if err != nil {
		return fmt.Errorf("dial DTCP:Cmd %s:%d: %w", phoneIP, cmdPort, err)
	}
	defer cmdConn.Close()
	enableTCPKeepAlive(cmdConn)

	var dataConn net.Conn
	defer func() {
		if dataConn != nil {
			_ = dataConn.Close()
		}
	}()

	dfilePort := proto.DFileUDPPort
	if d.DFilePort > 0 {
		dfilePort = d.DFilePort
	}

	tc := proto.NewDTCPTextConn(cmdConn)
	_, err = tc.RunDTCPSenderInteractive(proto.DTCPVersionPC, proto.DTCPSenderHooks{
		OnSession: func(wireSess string) error {
			dataPort, err := requestRemoteSocket(p2pCCMP, p2pConn, "DTCP:Data")
			if err != nil {
				return fmt.Errorf("create DTCP:Data: %w", err)
			}
			dc, err := dialer.Dial("tcp4", net.JoinHostPort(phoneIP, fmt.Sprint(dataPort)))
			if err != nil {
				return fmt.Errorf("dial DTCP:Data %s:%d: %w", phoneIP, dataPort, err)
			}
			dataConn = dc

			// Concurrently drain phone's avatar/header image while sending preview.
			avatarDone := make(chan struct{})
			go func() {
				defer close(avatarDone)
				_ = dc.SetReadDeadline(time.Now().Add(8 * time.Second))
				_, _ = proto.ReadDTCPHeaderImage(dc)
			}()

			n.emit("stage", "", ui.Text("发送 · 正在发送文件预览", "Sending · Sending file preview"), nil)
			preview := proto.NewFilePreview(wireSess, n.Info().BtName, previewFiles)
			_ = dc.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := proto.WriteDTCPPreview(dc, preview); err != nil {
				return fmt.Errorf("write DTCP:Data preview: %w", err)
			}
			select {
			case <-avatarDone:
			case <-time.After(3 * time.Second):
			}
			return nil
		},
		OnPreviewOK: func() {
			n.emit("stage", "", ui.Text("发送 · 手机已确认预览，等待接收", "Sending · Preview confirmed, waiting for acceptance"), nil)
		},
		OnConfirm: func() {
			n.updateTask(taskID, func(t *TaskInfo) { t.State = "running" })
			n.emit("accept", d.Summary, "receiver accepted transfer", taskID)
		},
		OnSendDFile: func() error {
			n.emit("stage", "", ui.Text("发送 · 手机已接受，正在传输文件", "Sending · Accepted, transferring files"), nil)
			cli, err := dfile.NewClientFrom(net.JoinHostPort(phoneIP, fmt.Sprint(dfilePort)), 1, localIP)
			if err != nil {
				return err
			}
			defer cli.Close()
			cli.OnProgress = func(sent, tot int64) {
				n.updateTask(taskID, func(t *TaskInfo) { t.Done = sent })
				n.emit("progress", d.Summary, "", map[string]any{"id": taskID, "dir": "send", "done": sent, "total": tot})
			}
			return cli.SendSources(dfileInfos, fileDatas)
		},
	})
	if err != nil {
		if strings.Contains(err.Error(), "rejected") || strings.Contains(err.Error(), "canceled") {
			n.updateTask(taskID, func(t *TaskInfo) { t.State = "rejected"; t.Error = err.Error() })
		}
		return err
	}

	// Best-effort clean P2P disconnect notification.
	_ = p2pCCMP.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdDisconnectReq, ""))
	return nil
}

// connectAsP2PGC negotiates PC-as-GC role (role=2) over BLE CCMP, receives the
// peer's GO SoftAP credentials, connects Windows WLAN STA via the bridge, and
// dials the peer's P2P CCMP TCP port.
func (n *Node) connectAsP2PGC(
	bleStream io.ReadWriteCloser,
	bleCCMP *ccmp.Session,
	gcConn p2pGCConnector,
	ab *ccmp.P2pAbility,
) (net.Conn, string, string, func(), error) {
	if err := bleCCMP.Send(ccmp.ModResource, ccmp.EncodeNegoResp(ab.ReqChannel, ccmp.P2pRoleGC, uint32(n.wifiFreq))); err != nil {
		return nil, "", "", nil, fmt.Errorf("ble send nego resp (gc): %w", err)
	}
	gcInfo, err := waitPeerGcInfo(bleStream, bleCCMP, 20*time.Second)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("wait peer gc info: %w", err)
	}
	n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("Peer GO credentials received: ssid=%s go=%s:%d freq=%d",
		gcInfo.SSID, gcInfo.GoIP, gcInfo.TCPPort, gcInfo.Freq), nil)

	gcRes, err := gcConn.ConnectGC(gcInfo.SSID, gcInfo.Passphrase, gcInfo.Freq)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("connect wlan gc %q: %w", gcInfo.SSID, err)
	}
	cleanup := func() { _ = gcConn.DisconnectGC() }

	localIP := ""
	if gcRes != nil {
		localIP = gcRes.LocalIP
	}
	local, remote := net.ParseIP(localIP).To4(), net.ParseIP(gcInfo.GoIP).To4()
	if !onGCNetwork(local, remote) {
		cleanup()
		return nil, "", "", nil, fmt.Errorf("invalid Wi-Fi Direct GC route %q to %q", localIP, gcInfo.GoIP)
	}
	dialer := net.Dialer{Timeout: 4 * time.Second, LocalAddr: &net.TCPAddr{IP: local}}
	targetAddr := net.JoinHostPort(gcInfo.GoIP, fmt.Sprint(gcInfo.TCPPort))
	var conn net.Conn
	var dialErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(400 * time.Millisecond)
		}
		conn, dialErr = dialer.Dial("tcp4", targetAddr)
		if dialErr == nil {
			break
		}
	}
	if dialErr != nil {
		cleanup()
		return nil, "", "", nil, fmt.Errorf("dial peer go %s: %w", targetAddr, dialErr)
	}
	n.emit("log", bleCCMP.PeerSummary, fmt.Sprintf("Wi-Fi Direct GC connected: ssid=%s go=%s local=%s",
		gcInfo.SSID, targetAddr, localIP), nil)
	return conn, gcInfo.GoIP, localIP, cleanup, nil
}

func connectionStage(client bool, info *winrt.P2pInfo) string {
	if client {
		return ui.Text("已连接手机的直连网络", "Connected to the phone’s Wi-Fi Direct network")
	}
	if info != nil && info.Transport == "hotspot" {
		return ui.Text("手机已连接临时热点", "Phone connected to the temporary hotspot")
	}
	return ui.Text("WLAN 直连已建立", "Wi-Fi Direct connected")
}

// A peer-provided address must be on the WLAN we just joined.
func onGCNetwork(local, remote net.IP) bool {
	if local == nil || remote == nil {
		return false
	}
	if local.IsLoopback() {
		return remote.IsLoopback()
	}
	if !remote.IsGlobalUnicast() || remote.Equal(local) {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(local) && network.Contains(remote) {
			return true
		}
	}
	return false
}

func waitPeerGcInfo(bleStream io.ReadWriteCloser, bleCCMP *ccmp.Session, timeout time.Duration) (*ccmp.GcInfo, error) {
	setStreamReadDeadline(bleStream, timeout)
	defer setStreamReadDeadline(bleStream, 0)
	for i := 0; i < 12; i++ {
		mod, pt, err := bleCCMP.Recv()
		if err != nil {
			return nil, err
		}
		if mod == ccmp.ModWifiP2p {
			cmd, text, err := ccmp.ParseP2pCmd(pt)
			if err == nil && cmd == ccmp.P2pCmdSendGcInfo {
				return ccmp.ParseGcInfo(text)
			}
		}
	}
	return nil, errors.New("timeout waiting for peer GO credentials")
}

func requestRemoteSocket(sess *ccmp.Session, conn net.Conn, tag string) (uint32, error) {
	if conn != nil {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		defer conn.SetDeadline(time.Time{})
	}
	if err := sess.Send(ccmp.ModResource, ccmp.EncodeSocketCreateReq(ccmp.SocketCreateReq{
		BusinessID:   1,
		BusinessType: 1,
		Tag:          tag,
		ChannelID:    ccmp.ChannelIDP2P,
	})); err != nil {
		return 0, err
	}
	for i := 0; i < 8; i++ {
		mod, pt, err := sess.Recv()
		if err != nil {
			return 0, err
		}
		if mod == ccmp.ModResource {
			cmd, val, err := ccmp.ParseResourceCmd(pt)
			if err == nil && cmd == ccmp.ResCmdSocketCreateResp {
				rsp, err := ccmp.ParseSocketCreateResp(val)
				if err != nil {
					return 0, err
				}
				if rsp.Result != 0 || rsp.Port == 0 {
					return 0, fmt.Errorf("socket create %s failed: result=%d port=%d", tag, rsp.Result, rsp.Port)
				}
				return rsp.Port, nil
			}
		}
	}
	return 0, fmt.Errorf("timeout waiting for SocketCreateResp(%s)", tag)
}

func setStreamReadDeadline(rw io.ReadWriteCloser, d time.Duration) {
	type readDeadliner interface {
		SetReadDeadline(time.Time) error
	}
	rd, ok := rw.(readDeadliner)
	if !ok {
		return
	}
	if d <= 0 {
		_ = rd.SetReadDeadline(time.Time{})
	} else {
		_ = rd.SetReadDeadline(time.Now().Add(d))
	}
}

func enableTCPKeepAlive(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(5 * time.Second)
	}
}

func listenP2PTCP(goIP string) (net.Listener, error) {
	// Listen on all IPv4 interfaces (:0) so incoming connections to 192.168.137.1
	// succeed immediately even if Windows is still finalizing the SoftAP IP binding.
	ln, err := net.Listen("tcp4", ":0")
	if err != nil && goIP != "" {
		return net.Listen("tcp4", net.JoinHostPort(goIP, "0"))
	}
	return ln, err
}

func acceptWithTimeout(ln net.Listener, timeout time.Duration) (net.Conn, error) {
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(timeout))
		defer tl.SetDeadline(time.Time{})
	}
	return ln.Accept()
}

func randomSessionDigits() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:]) & 0x7FFFFFFF
	if v == 0 {
		v = 123456789
	}
	return fmt.Sprintf("%d", v)
}
