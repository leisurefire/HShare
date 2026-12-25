package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"honshare/internal/proto"
	"honshare/internal/ui"
)

type Check struct {
	Windows          bool
	Conflicts, Trays []string
	Warning          string
}

func (c *Check) observe(exe, service string) {
	lowExe := strings.ToLower(exe)
	lowSvc := strings.ToLower(service)
	switch lowExe {
	case "hntrustcircleservice.exe", "hiconnectivityservice.exe", "nearbyservice.exe",
		"matebookservice.exe", "hwdistributedmainservice.exe",
		"hnrsmservice.exe", "honorshare.exe", "honorconnect.exe":
		if service != "" {
			exe = service + " · " + exe
		}
		c.Conflicts = append(c.Conflicts, exe)
		return
	case "hnofficecentertray.exe", "pcmanagertray.exe", "pcmanagermainservice.exe",
		"honorworkstation.exe", "hihonornote.exe":
		c.Trays = append(c.Trays, exe)
		return
	}
	// Fallback match by Windows service name in case a vendor service runs under a generic host.
	for _, token := range []string{
		"(matebookservice)", "(hwdistributedmainservice)", "(hnrsmservice)",
		"(hntrustcircleservice)", "(hiconnectivityservice)", "(nearbyservice)",
	} {
		if strings.Contains(lowSvc, token) {
			if exe != "" {
				service = service + " · " + exe
			}
			c.Conflicts = append(c.Conflicts, service)
			return
		}
	}
}

type Peer struct {
	proto.DeviceInfo
	Key       string
	Waiting   bool
	Uncertain bool
	Local     string
}

func peer(d proto.DeviceInfo) Peer {
	phone := d.DeviceType == proto.DevicePhone || d.DeviceType == proto.DevicePad || d.DeviceType == proto.DeviceLandscapeFold || d.DeviceType == proto.DeviceVerticalFold
	return Peer{DeviceInfo: d, Key: d.TableKey(), Waiting: phone && d.BLEAddr == "" && d.UDPPort == 0 && (d.DTCPPort == 0 || d.DFilePort == 0)}
}

func isEnhancedMode(mode string) bool {
	switch mode {
	case "intel-ioctl", "realtek-ioctl", "qualcomm-hci", "mediatek-ioctl", "realtek-dll":
		return true
	default:
		return false
	}
}

func enhancedModeAvailable(mode string, info map[string]any) bool {
	switch mode {
	case "intel-ioctl":
		return info["intel_ioctl_available"] == true
	case "realtek-ioctl":
		return info["realtek_ioctl_available"] == true
	case "qualcomm-hci":
		return info["qualcomm_hci_available"] == true
	case "mediatek-ioctl":
		return info["mediatek_ioctl_available"] == true
	case "realtek-dll":
		return info["realtek_available"] == true
	default:
		return true
	}
}

func (d *Desktop) Recheck() error { return d.configure("") }
func (d *Desktop) SetDiscovery(mode string) error {
	if mode != "auto" && mode != "winrt" && mode != "winrt-compat" && mode != "winrt-compact" && !isEnhancedMode(mode) {
		return errors.New(ui.Text("不支持的发现模式", "Unsupported discovery mode"))
	}
	return d.configure(mode)
}

func (d *Desktop) configure(mode string) error {
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("任务正在进行，请稍后再试", "Busy. Try again later."))
	}
	defer d.sending.Store(false)
	defer d.mark()
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	c := inspectServices()
	d.mu.Lock()
	d.check = c
	ready := d.ready
	lan := d.lan != nil
	d.mu.Unlock()
	if lan {
		if mode == "" {
			return nil
		}
		return errors.New(ui.Text("请先切回 WLAN 直连", "Switch to Wi-Fi Direct first."))
	}
	if !ready {
		return errors.New(ui.Text("服务尚未就绪", "Service not ready."))
	}
	if err := d.n.RefreshBLE(); err != nil {
		return err
	}
	if mode == "" {
		return nil
	}
	enhanced := isEnhancedMode(mode)
	if enhanced && len(c.Conflicts) > 0 {
		return errors.New(ui.Text("请先退出相关分享服务，再重新检测", "Close other sharing services and check again."))
	}
	info := d.n.BLEInfo()
	if enhanced && !enhancedModeAvailable(mode, info) {
		return errors.New(ui.Text("当前蓝牙设备未检测到匹配的增强接口", "No compatible enhanced interface for this Bluetooth adapter."))
	}
	if err := d.n.SwitchDiscovery(mode, len(c.Conflicts) > 0); err != nil {
		d.record(ui.Text("发现模式", "Discovery mode"), err.Error())
		return err
	}
	if enhanced && d.n.BLEInfo()["backend_used"] != mode {
		return errors.New(ui.Text("增强启动失败，已切换到系统广播，原偏好未修改", "Enhanced mode failed. Using Windows advertising without changing your preference."))
	}
	if mode == "winrt-compact" && d.n.BLEInfo()["adv_mode"] != "compact" {
		return errors.New(ui.Text("精简广播启动失败，已恢复系统标准广播，原偏好未修改", "Compact mode failed. Using standard Windows advertising without changing your preference."))
	}
	if d.configDir == "" {
		return errors.New(ui.Text("已切换，但无法保存偏好", "Mode changed but the preference could not be saved."))
	}
	if err := os.MkdirAll(d.configDir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(d.configDir, "discovery.txt"), []byte(mode), 0600); err != nil {
		return err
	}
	d.mu.Lock()
	d.preference = mode
	d.mu.Unlock()
	return nil
}

// Only restore a driver after an explicit opt-in. Conflicts are handled
// by the plugin selector without discarding the saved preference.
func startupDiscovery(saved string, c Check) string {
	if !c.Windows {
		return ""
	}
	switch saved {
	case "auto", "intel-ioctl", "realtek-ioctl", "qualcomm-hci", "mediatek-ioctl", "realtek-dll", "winrt-compat", "winrt-compact", "winrt":
		return saved
	}
	return "winrt-compat"
}

func (d *Desktop) restore(c Check) {
	if !c.Windows || d.configDir == "" {
		return
	}
	data, err := os.ReadFile(filepath.Join(d.configDir, "discovery.txt"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	info := d.n.BLEInfo()
	mode := startupDiscovery(strings.TrimSpace(string(data)), c)
	d.mu.Lock()
	d.preference = mode
	d.mu.Unlock()
	if d.n.Hidden() || mode == "" || mode == "winrt" || info["enabled"] != true {
		return
	}
	if err := d.n.SwitchDiscovery(mode, len(c.Conflicts) > 0); err != nil {
		d.record(ui.Text("恢复发现模式", "Restore discovery"), err.Error())
	}
}

func explain(reason string) string {
	raw := strings.ToLower(reason)
	switch {
	case strings.Contains(raw, "adv_stop") || strings.Contains(raw, "cannot confirm bluetooth advertising stopped"):
		return ui.Text("未确认停播，请在「设置」重试关闭广播", "Could not confirm that advertising stopped. Try again in Settings.")
	case strings.Contains(raw, "无法准备发送广播") || strings.Contains(raw, "could not prepare advertising"):
		return ui.Text("未发出请求，请选择同 WLAN 分享或可用的增强模式", "Request not sent. Try the same WLAN or an enhanced mode.")
	case (strings.Contains(raw, "精简广播 →") || strings.Contains(raw, "compact mode →")) && strings.Contains(raw, "previewok=false"):
		return ui.Text("已临时切换广播。手机在确认预览前返回拒绝，未重发。请尝试同 WLAN 分享或匹配当前蓝牙适配器的增强模式", "Advertising switched temporarily. The phone declined before confirming the preview. No retry was sent. Try the same WLAN or an enhanced mode for your Bluetooth adapter.")
	case strings.Contains(raw, "previewok=false"):
		return ui.Text("手机在确认文件预览前返回拒绝，可能没有弹窗。可改用同 WLAN 分享", "The phone declined before confirming the preview. It may not have shown a prompt. Try the same WLAN.")
	case strings.Contains(raw, "previewok=true") && strings.Contains(raw, "rejected"):
		return ui.Text("手机已确认预览，未同意接收。请检查分享可见性或改用同 WLAN", "The phone confirmed the preview but did not accept. Check visibility or use the same WLAN.")
	case strings.Contains(raw, "dtcp: receiver rejected"):
		return ui.Text("接收端未同意传输，未开始发送文件", "The recipient did not accept. No files were sent.")
	case strings.Contains(raw, "局域网") || strings.Contains(raw, "same wlan") || strings.Contains(raw, "同 wlan") || strings.Contains(raw, "wlan sharing"):
		return ui.Text("请检查两端是否在同一局域网，并打开华为分享", "Connect both devices to the same network and turn on Huawei Share.")
	case strings.Contains(raw, "dfile"), strings.Contains(raw, "interrupted before"):
		return ui.Text("文件传输未完成，请检查接收目录、剩余空间和直连状态", "Transfer incomplete. Check the inbox, free space and direct connection.")
	case strings.Contains(raw, "dtcp"):
		return ui.Text("文件预览或接收确认失败，请保持手机解锁后重试", "Preview or confirmation failed. Unlock the phone and try again.")
	case strings.Contains(raw, "mobile hotspot already in use"):
		return ui.Text("移动热点正在使用中。请改用同 WLAN 分享，或关闭热点后重试直连", "Mobile hotspot is in use. Try the same WLAN or turn off the hotspot and retry Wi-Fi Direct.")
	case strings.Contains(raw, "connect wlan gc"), strings.Contains(raw, "dial peer go"):
		return ui.Text("未能连接手机的直连网络。请检查 WLAN，或尝试同 WLAN 分享", "Could not join the phone’s network. Check Wi-Fi or try the same WLAN.")
	case strings.Contains(raw, "p2p"), strings.Contains(raw, "wifi"), strings.Contains(raw, "wi-fi direct"), strings.Contains(raw, "wlan 直连"):
		return ui.Text("WLAN 直连失败，请打开两端 Wi-Fi，关闭热点后重试", "Wi-Fi Direct failed. Enable Wi-Fi on both devices and turn off mobile hotspots.")
	case strings.Contains(raw, "advertising"), strings.Contains(raw, "ble adv"), strings.Contains(raw, "ble scan"):
		return ui.Text("蓝牙广播或扫描异常，请在「设置」重新检测", "Bluetooth advertising or scanning failed. Check again in Settings.")
	case strings.Contains(raw, "gatt"), strings.Contains(raw, "fe35"):
		return ui.Text("蓝牙连接失败，请开启手机分享并保持亮屏，检查管家服务", "Bluetooth connection failed. Enable sharing, keep the phone awake and check for service conflicts.")
	case strings.Contains(raw, "ccmp"), strings.Contains(raw, "nego"), strings.Contains(raw, "ble incoming"):
		return ui.Text("设备协商失败，请重新开启手机分享并重试", "Connection setup failed. Restart sharing on the phone and try again.")
	case strings.Contains(raw, "reject"):
		return ui.Text("对方拒绝了本次传输", "The recipient declined this transfer.")
	default:
		return ui.Text("操作未完成", "Operation incomplete.")
	}
}

// Keep technical errors in the current session only. Never forward raw
// protocol traces (which can contain pairing data) to the webview or disk.
func (d *Desktop) record(kind, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.issue = fmt.Sprintf("%s · %s · %s\n%.450s", time.Now().Format("15:04:05"), kind, explain(reason), reason)
	d.mark()
}

func (d *Desktop) ClearIssue() { d.mu.Lock(); d.issue = ""; d.mu.Unlock(); d.mark() }

func (d *Desktop) DiscoverNow() error {
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("请等当前任务完成后再刷新", "Wait for the current task to finish before refreshing."))
	}
	defer d.mark()
	defer d.sending.Store(false)
	d.mu.Lock()
	ready := d.ready
	w := d.lan
	d.mu.Unlock()
	if !ready {
		return errors.New(ui.Text("正在启动", "Starting"))
	}
	if w != nil {
		if err := w.syncNetworks(d.LANNetworks()); err != nil {
			return err
		}
		return w.discover()
	}
	return d.n.DiscoverNow()
}
