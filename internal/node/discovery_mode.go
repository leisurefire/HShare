package node

import (
	"errors"
	"fmt"
	"strings"

	"honshare/internal/proto"
	"honshare/internal/winrt"
)

func (n *Node) bleRunning() bool {
	n.bleMu.Lock()
	defer n.bleMu.Unlock()
	return n.bridge != nil
}

// RefreshBLE rechecks hardware without stopping a working advertisement.
func (n *Node) RefreshBLE() error {
	if !n.cfg.BLE {
		return errors.New("当前平台未启用蓝牙桥接")
	}
	if !n.p2pMu.TryLock() {
		return errors.New("正在传输，请稍后重新检测")
	}
	defer n.p2pMu.Unlock()
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if b != nil && b.Exited() {
		n.stopBLE()
		b = nil
	}
	if b == nil {
		return n.startBLE()
	}
	info, err := b.Info()
	if err != nil {
		return err
	}
	n.bleMu.Lock()
	n.radio = *info
	n.bleMu.Unlock()
	return nil
}

func (n *Node) rearm(b *winrt.Bridge) {
	n.p2pMu.Lock()
	defer n.p2pMu.Unlock()
	if n.phonePaused.Load() || n.invisible.Load() && !n.limited.Load() {
		return
	}
	n.bleMu.Lock()
	intel := n.bleBackendUsed == "intel-ioctl"
	n.bleMu.Unlock()
	if intel {
		if err := b.AdvRearm(); err != nil {
			n.emit("error", "", "BLE advertising restart: "+err.Error(), nil)
		}
	}
}

func validateBroadcast(backend string, result map[string]any) error {
	if result["backend_used"] != backend {
		return fmt.Errorf("未能启用 %s", backend)
	}
	if problem, _ := result["gatt_error"].(string); problem != "" {
		return fmt.Errorf("GATT: %s", problem)
	}
	status, _ := result["gatt_status"].(string)
	// An OEM radio publishes the packets itself. WinRT registers only the
	// connectable service, for which the advertisement status can be stale.
	registered := (backend == "intel-ioctl" || backend == "realtek-dll") && result["gatt_discoverable"] == false && status == "Registered"
	if !registered && status != "Started" && status != "StartedWithoutAllAdvertisementData" {
		return fmt.Errorf("GATT 未就绪 (%s)", status)
	}
	if backend == "winrt" {
		single, _ := result["single_status"].(string)
		if !strings.HasPrefix(single, "Started(") {
			return fmt.Errorf("标准广播未就绪 (%s)", single)
		}
	} else {
		slots, _ := result[strings.Split(backend, "-")[0]+"_slots"].([]any)
		if len(slots) == 0 {
			return errors.New("驱动未启动任何广播通道")
		}
	}
	return nil
}

// Discovery plugins are built in. Each supplies a hardware probe, an ordered
// list of profiles and a readiness check, sharing the same GATT and scan bridge.
type discoveryPlugin struct {
	id, backend string
	profiles    []string
	available   func(winrt.AdapterInfo) bool
}

var intelPlugin = discoveryPlugin{"intel-ioctl", "intel-ioctl", []string{"single-legacy"}, func(r winrt.AdapterInfo) bool {
	// An exposed interface belonging to a secondary radio cannot be
	// combined with the default radio's GATT server.
	return r.IntelIoctlAvailable && (r.RadioVendor == "Intel" || r.RadioVendor == "")
}}
var realtekPlugin = discoveryPlugin{"realtek-dll", "realtek-dll", []string{"single-legacy"}, func(r winrt.AdapterInfo) bool {
	return r.RealtekDllAvailable && r.RadioVendor == "Realtek"
}}

func publicAPI(winrt.AdapterInfo) bool { return true }

var windowsPlugin = discoveryPlugin{"winrt-compat", "winrt", []string{"compat", "single-legacy", "gatt-0e-pure"}, publicAPI}
var basicPlugin = discoveryPlugin{"winrt", "winrt", []string{"single-legacy"}, publicAPI}
var compactPlugin = discoveryPlugin{"winrt-compact", "winrt", []string{"compact"}, publicAPI}
var enhancements = []discoveryPlugin{intelPlugin, realtekPlugin}

type startProfile func(backend, mode, stack string) (map[string]any, error)

func (p discoveryPlugin) start(profile string, start startProfile) error {
	result, err := start(p.backend, profile, "dual")
	if err != nil {
		return err
	}
	if profile == "gatt-0e-pure" {
		// Without a separate publisher the service data is our only identity.
		if result["backend_used"] != "winrt" || result["gatt_status"] != "Started" || result["gatt_error"] != nil && result["gatt_error"] != "" {
			return errors.New("系统无法完整发布 GATT 设备标识")
		}
		return nil
	}
	if err := validateBroadcast(p.backend, result); err != nil {
		return err
	}
	if profile == "compat" && result["gatt_status"] == "StartedWithoutAllAdvertisementData" {
		return errors.New("系统未能放入完整设备名")
	}
	return nil
}

// Only an explicit auto choice authorizes selecting a different OEM driver.
// A saved vendor choice can fall back to Windows, never to a different vendor.
func runDiscovery(choice string, r winrt.AdapterInfo, conflict bool, start startProfile) (string, error) {
	var plugins []discoveryPlugin
	var notes []string
	switch choice {
	case "winrt":
		plugins = []discoveryPlugin{basicPlugin}
	case "winrt-compat":
		plugins = []discoveryPlugin{windowsPlugin}
	case "winrt-compact":
		plugins = []discoveryPlugin{compactPlugin, basicPlugin}
	default:
		matched := choice == "auto"
		for _, p := range enhancements {
			if choice != p.id && choice != "auto" {
				continue
			}
			matched = true
			if p.available(r) && !conflict {
				plugins = append(plugins, p)
			}
		}
		if !matched {
			return "", errors.New("未知的发现模式")
		}
		if conflict {
			notes = append(notes, "其他分享服务正在运行，跳过增强模式")
		} else if len(plugins) == 0 && choice != "auto" {
			notes = append(notes, "当前蓝牙设备无法使用已保存的增强模式")
		}
		plugins = append(plugins, windowsPlugin)
	}
	var firstErr error
	for _, p := range plugins {
		for _, profile := range p.profiles {
			err := p.start(profile, start)
			if err == nil {
				if profile == "gatt-0e-pure" {
					notes = append(notes, "仅 GATT 服务在广播，手机可能无法识别")
				}
				return strings.Join(notes, "。"), nil
			}
			if firstErr == nil {
				firstErr = err
			}
			notes = append(notes, fmt.Sprintf("%s/%s · %v", p.backend, profile, err))
		}
	}
	return strings.Join(notes, "。"), fmt.Errorf("未能启动发现广播，%w", firstErr)
}

func (n *Node) SwitchDiscovery(choice string, conflict bool) error {
	if !n.p2pMu.TryLock() {
		return errors.New("正在建立连接或传输，请稍后重试")
	}
	defer n.p2pMu.Unlock()
	if n.invisible.Load() {
		return errors.New("请先开启所有人可发现")
	}
	return n.switchLocked(choice, conflict)
}
func (n *Node) switchLocked(choice string, conflict bool) error {
	n.bleMu.Lock()
	radio := n.radio
	n.bleMu.Unlock()
	note, err := runDiscovery(choice, radio, conflict, n.SetBLEConfig)
	n.bleMu.Lock()
	n.discoveryNote = note
	if err != nil {
		n.bleBackendUsed = ""
		n.bleSlots = 0
		n.bleSupplemental = nil
		n.blePublishStatus = ""
		n.bleGattError = err.Error()
	}
	n.bleMu.Unlock()
	if scanErr := n.restartScan(); scanErr != nil {
		n.emit("error", "", "BLE scan start failed: "+scanErr.Error(), nil)
	}
	return err
}

func (n *Node) restartScan() error {
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if b == nil {
		return errors.New("蓝牙桥接未启动")
	}
	return b.ScanStart(true, false)
}

func compactAdvertisement(req *winrt.AdvStartReq, shortName []byte, nickname string) {
	off := false
	req.MfgData = shortName
	req.SvcData = nil
	req.GattServiceData = proto.EncodeBLESvcDataMax(nickname, 7)
	req.SingleLegacy = true
	req.MfgLegacy = &off
	req.SvcLegacy = &off
}

// The base publisher and GATT service stay active. If an adapter cannot
// combine both sections, fall back to legacy packets fitting 31 bytes.
func compatPublishers(extended bool, mfg, svc, shortName, secure, secureSvc, legacyHash []byte) []winrt.Publisher {
	var out []winrt.Publisher
	if extended {
		out = append(out, winrt.Publisher{Group: "identity", Extended: true, Manufacturer: mfg, Service: svc})
	}
	out = append(out, winrt.Publisher{Group: "identity", Manufacturer: shortName})
	if len(secure) > 0 {
		if extended {
			out = append(out, winrt.Publisher{Group: "correlation", Extended: true, Manufacturer: secure, Service: secureSvc})
		}
		out = append(out, winrt.Publisher{Group: "correlation", Manufacturer: secure})
	}
	if len(legacyHash) > 0 {
		out = append(out, winrt.Publisher{Group: "legacyHash", Manufacturer: legacyHash})
	}
	if len(secureSvc) > 0 {
		out = append(out, winrt.Publisher{Group: "summary", Service: secureSvc})
	}
	return out
}

// DiscoverNow repeats local beacons and restarts only the watcher. It does
// not reconfigure the current publisher or interrupt a P2P session.
func (n *Node) DiscoverNow() error {
	if !n.p2pMu.TryLock() {
		return errors.New("连接期间无法重新扫描")
	}
	defer n.p2pMu.Unlock()
	n.sendBeacon()
	if n.cfg.CoAP && !n.phonePaused.Load() {
		n.sendCoAPBeacons()
	}
	if !n.phonePaused.Load() && n.bleRunning() {
		return n.restartScan()
	}
	return nil
}

// Keep the summary on the connectable packet, even when Windows assigns
// different private addresses to the name and manufacturer publishers.
func compatIdentity(req *winrt.AdvStartReq, identity, named, service []byte) {
	req.GattServiceData = identity
	req.MfgData = named
	req.SingleSvcData = nil
	req.SvcData = nil
	for i, p := range req.Compatibility {
		if p.Group == "identity" && !p.Extended {
			req.Compatibility[i].Manufacturer = nil
			req.Compatibility[i].Service = service
		}
	}
}

func (n *Node) Hidden() bool { return n.invisible.Load() }
func (n *Node) SetHidden(hidden bool, choice string, conflict bool) error {
	if !n.p2pMu.TryLock() {
		return errors.New("正在直连，请稍后切换可见性")
	}
	defer n.p2pMu.Unlock()
	if n.phonePaused.Load() {
		return errors.New("请先切回直连")
	}
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if hidden {
		n.beacons.Lock()
		n.invisible.Store(true)
		n.beacons.Unlock()
		n.limited.Store(false)
		if b != nil && !b.Exited() {
			if err := b.AdvStop(false); err != nil {
				n.stopUnconfirmed.Store(true)
				return fmt.Errorf("无法确认停播，请在发现设置中重试关闭广播：%w", err)
			}
		}
		n.stopUnconfirmed.Store(false)
		n.bleMu.Lock()
		n.bleSlots = 0
		n.bleSupplemental = nil
		n.bleGattStatus = "Stopped"
		n.bleGattError = ""
		n.blePublishStatus = ""
		n.bleBackendUsed = ""
		n.bleMu.Unlock()
		return nil
	}
	n.limited.Store(false)
	if n.cfg.BLE && b != nil && !b.Exited() {
		if choice == "" {
			choice = "winrt-compat"
		}
		if err := n.switchLocked(choice, conflict); err != nil {
			if b != nil {
				stopErr := b.AdvStop(false)
				n.stopUnconfirmed.Store(stopErr != nil)
				return errors.Join(err, stopErr)
			}
			return err
		}
	}
	n.stopUnconfirmed.Store(false)
	n.invisible.Store(false)
	return nil
}

// Serialize changes to the radio through the whole direct session. The
// temporary Windows profile must never widen visibility, enable an OEM
// backend, or cause a second file offer if the receiver rejects the first.
func (n *Node) withSendProfile(start startProfile, send func() error) error {
	if !n.p2pMu.TryLock() {
		return errors.New("直连正在使用中，请稍后再发送")
	}
	defer n.p2pMu.Unlock()
	if n.phonePaused.Load() {
		return errors.New("已切换到同 Wi-Fi 分享")
	}
	n.bleMu.Lock()
	compact := n.bleBackendUsed == "winrt" && n.bleAdvMode == "compact"
	n.bleMu.Unlock()
	if !compact || n.invisible.Load() || n.limited.Load() || n.stopUnconfirmed.Load() {
		return send()
	}

	n.emit("stage", "", "发送 · 正在从精简广播切换到 Windows 兼容广播", nil)
	defer func() {
		if err := compactPlugin.start("compact", start); err != nil {
			n.emit("error", "", "BLE advertising: 无法恢复精简广播，请在发现设置中重新启用："+err.Error(), nil)
		}
	}()
	var failures []error
	for _, p := range []struct{ mode, label string }{{"compat", "Windows 兼容"}, {"single-legacy", "Windows 标准"}} {
		if err := windowsPlugin.start(p.mode, start); err != nil {
			failures = append(failures, err)
			continue
		}
		n.emit("stage", "", "发送 · 已切换至"+p.label, nil)
		if err := send(); err != nil {
			return fmt.Errorf("精简广播 → %s · %w", p.label, err)
		}
		return nil
	}
	return fmt.Errorf("无法准备发送广播，未发出请求。请切换至同 Wi-Fi 分享或可用的增强模式：%w", errors.Join(failures...))
}
