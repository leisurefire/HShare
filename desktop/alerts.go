package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"honshare/internal/ui"
)

type notificationService interface {
	SendNotificationWithActions(notifications.NotificationOptions) error
	ServiceShutdown() error
}

type transferAlerts struct {
	desktop      *Desktop
	mu           sync.Mutex
	service      notificationService
	clearHistory func()
	delivered    bool
	tokens       map[string]string
}

func (a *transferAlerts) ServiceStartup(ctx context.Context, opts application.ServiceOptions) error {
	s := notifications.New()
	s.OnNotificationResponse(func(r notifications.NotificationResult) {
		if r.Error != nil || r.Response.CategoryID != "incoming" {
			return
		}
		go a.respond(r.Response.ID, r.Response.ActionIdentifier)
	})
	err := s.ServiceStartup(ctx, opts)
	if err == nil {
		err = s.RegisterNotificationCategory(notifications.NotificationCategory{ID: "incoming", Actions: []notifications.NotificationAction{{ID: "accept", Title: ui.Text("接收", "Accept")}, {ID: "reject", Title: ui.Text("拒绝", "Decline")}}})
	}
	if err != nil {
		a.desktop.record(ui.Text("系统通知", "Notifications"), ui.Text("无法初始化通知，请打开主窗口查看请求。", "Notifications unavailable. Open HShare to check requests. ")+err.Error())
		return nil
	}
	a.mu.Lock()
	a.service = s
	a.clearHistory = clearRequestHistory
	a.mu.Unlock()
	a.desktop.mark()
	return nil
}
func (a *transferAlerts) ServiceShutdown() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = nil
	if a.delivered && a.clearHistory != nil {
		a.clearHistory()
		a.delivered = false
	}
	if a.service != nil {
		s := a.service
		a.service = nil
		return s.ServiceShutdown()
	}
	return nil
}

// An empty token marks a request already presented in the window or answered.
// Keep that entry until it leaves the pending list so refreshes cannot refocus.
func (a *transferAlerts) windowOpened() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, token := range a.tokens {
		if token != "" {
			a.tokens[id] = ""
			a.desktop.mark()
		}
	}
}

func (a *transferAlerts) respond(token, action string) {
	d := a.desktop
	select {
	case <-d.stop:
		return
	default:
	}
	if token == "" || (action != notifications.DefaultActionIdentifier && action != "accept" && action != "reject") {
		return
	}
	a.mu.Lock()
	var id string
	for key, value := range a.tokens {
		if value == token {
			id = key
			a.tokens[key] = ""
			break
		}
	}
	a.mu.Unlock()
	if id == "" {
		return
	}
	d.mark()
	if !d.pendingRequest(id) {
		return
	}
	if action == notifications.DefaultActionIdentifier {
		d.show()
		return
	}
	if err := d.Decide(id, action == "accept"); err != nil && d.pendingRequest(id) {
		d.record(ui.Text("处理接收请求", "Incoming request"), err.Error())
	}
}

func (d *Desktop) deferFocus(fullscreen func() bool) bool {
	return !d.focusDuringFullscreen.Load() && fullscreen()
}

// Route only newly arrived offers. A later scan, transfer progress update or
// fullscreen change must not interrupt the user again for an existing offer.
func (a *transferAlerts) syncRequests(requests []Request, fullscreen func() bool) string {
	a.mu.Lock()
	if a.tokens == nil {
		a.tokens = make(map[string]string)
	}
	pending := make(map[string]bool, len(requests))
	var focusID string
	var checked, notify bool
	for _, r := range requests {
		pending[r.ID] = true
		if _, ok := a.tokens[r.ID]; ok {
			continue
		}
		if !checked {
			notify = a.desktop.hidden.Load() || a.desktop.deferFocus(fullscreen)
			checked = true
		}
		a.tokens[r.ID] = ""
		if !notify {
			focusID = r.ID
			continue
		}
		if a.service != nil {
			token := rand.Text()
			if err := a.service.SendNotificationWithActions(toastOptions(token, r)); err == nil {
				a.tokens[r.ID] = token
				a.delivered = true
			} else {
				a.desktop.record(ui.Text("系统通知", "Notifications"), err.Error())
			}
		}
	}
	active := false
	for id, token := range a.tokens {
		if !pending[id] {
			delete(a.tokens, id)
		} else if token != "" {
			active = true
		}
	}
	// Wails sends untagged Windows toasts. Only clear HShare's history once
	// no actionable notification remains, preserving other pending offers.
	var clear func()
	if a.delivered && !active {
		clear = a.clearHistory
		a.delivered = false
	}
	a.mu.Unlock()
	if clear != nil {
		clear()
	}
	return focusID
}

func toastOptions(token string, r Request) notifications.NotificationOptions {
	name := []rune(strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || unicode.In(c, unicode.Cf) {
			return -1
		}
		return c
	}, r.Peer)))
	if len(name) > 36 {
		name = name[:36]
	}
	if len(name) == 0 {
		name = []rune(ui.Text("附近设备", "Nearby device"))
	}
	body := ui.Text("请求发送文字", "Wants to send text")
	if r.Kind != "text" {
		body = fmt.Sprintf(ui.Text("请求发送文件 · %d 字节", "Wants to send files · %d bytes"), r.Size)
	}
	return notifications.NotificationOptions{ID: token, CategoryID: "incoming", Title: "HShare · " + string(name), Body: body + ui.Text("。仅接收你正在等待的内容。", ". Only accept content you expect.")}
}

func trayStatus(s State) string {
	switch {
	case s.Failure != "":
		return ui.Text("启动失败", "Startup failed")
	case !s.Ready:
		return ui.Text("正在启动", "Starting")
	case len(s.Requests) > 0:
		return fmt.Sprintf(ui.Text("%d 个接收请求待确认", "Pending requests · %d"), len(s.Requests))
	case s.LANFailed:
		return ui.Text("同 WLAN · 已断开", "Same WLAN · Disconnected")
	}
	for i := len(s.Tasks) - 1; i >= 0; i-- {
		t := s.Tasks[i]
		if t.State == "accepted" || t.State == "running" || t.State == "pending" {
			title := ui.Text("正在发送", "Sending")
			if t.Dir == "recv" {
				title = ui.Text("正在接收", "Receiving")
			}
			if t.Bytes > 0 {
				return fmt.Sprintf("%s · %.0f%%", title, 100*float64(t.Done)/float64(t.Bytes))
			}
			return title
		}
	}
	switch {
	case s.LANWaiting:
		return ui.Text("同 WLAN · 等待网络", "Same WLAN · Waiting for network")
	case s.LAN != "":
		return ui.Text("同 WLAN · 可发现", "Same WLAN · Discoverable")
	case s.Radio["stop_unconfirmed"] == true:
		return ui.Text("广播停止未确认", "Could not confirm that advertising stopped")
	case s.Invisible:
		return ui.Text("不可发现", "Hidden")
	case s.Radio["scan_status"] == "Retrying":
		return ui.Text("蓝牙扫描恢复中", "Restarting Bluetooth scan")
	case !s.Bluetooth:
		return ui.Text("蓝牙未就绪", "Bluetooth unavailable")
	}
	switch s.Radio["backend_used"] {
	case "intel-ioctl":
		return ui.Text("Intel 增强 · 公开发现", "Intel enhanced · Discoverable")
	case "realtek-ioctl":
		return ui.Text("Realtek 驱动增强 · 公开发现", "Realtek driver · Discoverable")
	case "realtek-dll":
		return ui.Text("Realtek 组件增强 · 公开发现", "Realtek DLL · Discoverable")
	case "qualcomm-hci":
		return ui.Text("Qualcomm 增强 · 公开发现", "Qualcomm enhanced · Discoverable")
	case "mediatek-ioctl":
		return ui.Text("MediaTek 增强 · 公开发现", "MediaTek enhanced · Discoverable")
	default:
		return ui.Text("WLAN 直连 · 公开发现", "Wi-Fi Direct · Discoverable")
	}
}
func (d *Desktop) updateBackground() bool {
	s := d.receiveState()
	if id := d.alerts.syncRequests(s.Requests, fullscreenActive); id != "" {
		application.InvokeAsync(func() {
			select {
			case <-d.stop:
				return
			default:
			}
			if d.hidden.Load() || !d.pendingRequest(id) {
				return
			}
			if d.win.IsMinimised() {
				d.win.UnMinimise()
			}
			d.win.Focus()
		})
	}
	status := trayStatus(s)
	if s.AlwaysAllow {
		status += ui.Text(" · 始终允许接收", " · Auto-accept on")
	}
	if d.lastStatus != status {
		d.lastStatus = status
		application.InvokeAsync(func() {
			select {
			case <-d.stop:
				return
			default:
			}
			d.tray.SetTooltip("HShare · " + status)
			d.trayLine.SetLabel(status)
		})
	}
	return len(s.Requests) > 0
}
