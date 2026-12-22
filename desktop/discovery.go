package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"honshare/internal/proto"
)

type Check struct {
	Windows          bool
	Conflicts, Trays []string
	Warning          string
}

func (c *Check) observe(exe, service string) {
	switch strings.ToLower(exe) {
	case "hntrustcircleservice.exe", "hiconnectivityservice.exe", "nearbyservice.exe":
		if service != "" {
			exe = service + " · " + exe
		}
		c.Conflicts = append(c.Conflicts, exe)
	case "hnofficecentertray.exe", "pcmanagertray.exe", "pcmanagermainservice.exe":
		c.Trays = append(c.Trays, exe)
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

func (d *Desktop) Recheck() error { return d.configure("") }
func (d *Desktop) SetDiscovery(mode string) error {
	if mode != "auto" && mode != "winrt" && mode != "winrt-compat" && mode != "winrt-compact" && mode != "intel-ioctl" && mode != "realtek-dll" {
		return errors.New("不支持的发现模式")
	}
	return d.configure(mode)
}

func (d *Desktop) configure(mode string) error {
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New("任务正在进行，请稍后再试")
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
		return errors.New("请先切回蓝牙直连")
	}
	if !ready {
		return errors.New("服务尚未就绪")
	}
	if err := d.n.RefreshBLE(); err != nil {
		return err
	}
	if mode == "" {
		return nil
	}
	enhanced := mode == "intel-ioctl" || mode == "realtek-dll"
	if enhanced && len(c.Conflicts) > 0 {
		return errors.New("请先退出相关分享服务，再重新检测")
	}
	info := d.n.BLEInfo()
	if mode == "intel-ioctl" && info["intel_ioctl_available"] != true || mode == "realtek-dll" && info["realtek_available"] != true {
		return errors.New("当前蓝牙设备未检测到匹配的增强接口")
	}
	if err := d.n.SwitchDiscovery(mode, len(c.Conflicts) > 0); err != nil {
		d.record("发现模式", err.Error())
		return err
	}
	if enhanced && d.n.BLEInfo()["backend_used"] != mode {
		return errors.New("增强启动失败，已切换到系统广播，原偏好未修改")
	}
	if mode == "winrt-compact" && d.n.BLEInfo()["adv_mode"] != "compact" {
		return errors.New("精简广播启动失败，已恢复系统标准广播，原偏好未修改")
	}
	if d.configDir == "" {
		return errors.New("已切换，但无法保存偏好")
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
	case "auto", "intel-ioctl", "realtek-dll", "winrt-compat", "winrt-compact", "winrt":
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
		d.record("恢复发现模式", err.Error())
	}
}

func explain(reason string) string {
	raw := strings.ToLower(reason)
	switch {
	case strings.Contains(raw, "adv_stop") || strings.Contains(raw, "cannot confirm bluetooth advertising stopped"):
		return "未确认停播，请在「发现设置」重试关闭广播"
	case strings.Contains(raw, "无法准备发送广播"):
		return "未发出请求，请选择同 Wi-Fi 分享或可用的增强模式"
	case strings.Contains(raw, "精简广播 →") && strings.Contains(raw, "previewok=false"):
		return "已临时切换广播。手机在确认预览前返回拒绝，未重发。请尝试同 Wi-Fi 分享或 Intel 增强"
	case strings.Contains(raw, "previewok=false"):
		return "手机在确认文件预览前返回拒绝，可能没有弹窗。可改用同 Wi-Fi 分享"
	case strings.Contains(raw, "previewok=true") && strings.Contains(raw, "rejected"):
		return "手机已确认预览，未同意接收。请检查分享可见性或改用同 Wi-Fi"
	case strings.Contains(raw, "dtcp: receiver rejected"):
		return "接收端未同意传输，未开始发送文件"
	case strings.Contains(raw, "局域网"):
		return "请检查两端是否在同一局域网，并打开华为分享"
	case strings.Contains(raw, "dfile"), strings.Contains(raw, "interrupted before"):
		return "文件传输未完成，请检查接收目录、剩余空间和直连状态"
	case strings.Contains(raw, "dtcp"):
		return "文件预览或接收确认失败，请保持手机解锁后重试"
	case strings.Contains(raw, "p2p"), strings.Contains(raw, "wifi"):
		return "Wi-Fi 直连失败，请打开两端 Wi-Fi，关闭热点后重试"
	case strings.Contains(raw, "advertising"), strings.Contains(raw, "ble adv"), strings.Contains(raw, "ble scan"):
		return "蓝牙广播或扫描异常，请在「手机发现」重新检测"
	case strings.Contains(raw, "gatt"), strings.Contains(raw, "fe35"):
		return "蓝牙连接失败，请开启手机分享并保持亮屏，检查管家服务"
	case strings.Contains(raw, "ccmp"), strings.Contains(raw, "nego"), strings.Contains(raw, "ble incoming"):
		return "设备协商失败，请重新开启手机分享并重试"
	case strings.Contains(raw, "reject"):
		return "对方拒绝了本次传输"
	default:
		return "操作未完成"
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
		return errors.New("请等当前任务完成后再刷新")
	}
	defer d.mark()
	defer d.sending.Store(false)
	d.mu.Lock()
	ready := d.ready
	w := d.lan
	d.mu.Unlock()
	if !ready {
		return errors.New("正在启动")
	}
	if w != nil {
		if err := w.syncNetworks(d.LANNetworks()); err != nil {
			return err
		}
		return w.discover()
	}
	return d.n.DiscoverNow()
}
