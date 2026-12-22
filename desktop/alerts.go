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
)

type transferAlerts struct {
	desktop *Desktop
	mu      sync.Mutex
	service *notifications.NotificationService
	tokens  map[string]string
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
		err = s.RegisterNotificationCategory(notifications.NotificationCategory{ID: "incoming", Actions: []notifications.NotificationAction{{ID: "accept", Title: "接收"}, {ID: "reject", Title: "拒绝"}}})
	}
	if err != nil {
		a.desktop.record("系统通知", "无法初始化通知，将使用窗口确认："+err.Error())
		return nil
	}
	a.mu.Lock()
	a.service = s
	a.mu.Unlock()
	a.desktop.mark()
	return nil
}
func (a *transferAlerts) ServiceShutdown() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = nil
	if a.service != nil {
		s := a.service
		a.service = nil
		return s.ServiceShutdown()
	}
	return nil
}

func (a *transferAlerts) respond(token, action string) {
	d := a.desktop
	select {
	case <-d.stop:
		return
	default:
	}
	a.mu.Lock()
	var id string
	for key, value := range a.tokens {
		if value == token && token != "" {
			id = key
			if action == "accept" || action == "reject" {
				a.tokens[key] = ""
			}
			break
		}
	}
	a.mu.Unlock()
	if id == "" {
		return
	}
	if action == notifications.DefaultActionIdentifier {
		d.show()
		return
	}
	if action != "accept" && action != "reject" {
		return
	}
	if err := d.Decide(id, action == "accept"); err != nil {
		d.record("处理接收请求", err.Error())
		if d.win != nil {
			d.show()
		}
	}
}

// Reconcile with the pending list, including requests withdrawn by a phone.
// A Windows action can be delivered long after its toast was originally sent.
func (a *transferAlerts) syncRequests(requests []Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tokens == nil {
		a.tokens = make(map[string]string)
	}
	pending := map[string]bool{}
	for _, r := range requests {
		pending[r.ID] = true
		if _, ok := a.tokens[r.ID]; ok {
			continue
		}
		token := rand.Text()
		a.tokens[r.ID] = token
		if a.service != nil {
			if err := a.service.SendNotificationWithActions(toastOptions(token, r)); err == nil {
				continue
			}
		}
		if a.desktop.win != nil {
			a.desktop.show()
		}
	}
	for id := range a.tokens {
		if !pending[id] {
			delete(a.tokens, id)
		}
	}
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
		name = []rune("附近设备")
	}
	body := "请求发送文字"
	if r.Kind != "text" {
		body = fmt.Sprintf("请求发送文件 · %d 字节", r.Size)
	}
	return notifications.NotificationOptions{ID: token, CategoryID: "incoming", Title: "HShare · " + string(name), Body: body + "。仅接收你正在等待的内容。"}
}

func trayStatus(s State) string {
	switch {
	case s.Failure != "":
		return "启动失败"
	case !s.Ready:
		return "正在启动"
	case len(s.Requests) > 0:
		return fmt.Sprintf("%d 个接收请求待确认", len(s.Requests))
	case s.LANFailed:
		return "同 Wi-Fi · 已断开"
	}
	for i := len(s.Tasks) - 1; i >= 0; i-- {
		t := s.Tasks[i]
		if t.State == "accepted" || t.State == "running" || t.State == "pending" {
			title := "正在发送"
			if t.Dir == "recv" {
				title = "正在接收"
			}
			if t.Bytes > 0 {
				return fmt.Sprintf("%s · %.0f%%", title, 100*float64(t.Done)/float64(t.Bytes))
			}
			return title
		}
	}
	switch {
	case s.LANFailed:
		return "同 Wi-Fi · 已断开"
	case s.LANWaiting:
		return "同 Wi-Fi · 等待网络"
	case s.LAN != "":
		return "同 Wi-Fi · 可发现"
	case s.Radio["stop_unconfirmed"] == true:
		return "广播停止未确认"
	case s.Limited:
		return "Intel · 仅分享过的设备（实验）"
	case s.Invisible:
		return "不可发现"
	case s.Radio["scan_status"] == "Retrying":
		return "蓝牙扫描恢复中"
	case !s.Bluetooth:
		return "蓝牙未就绪"
	case s.Radio["backend_used"] == "intel-ioctl":
		return "Intel 增强 · 公开发现"
	default:
		return "蓝牙直连 · 公开发现"
	}
}
func (d *Desktop) updateBackground() {
	s := d.receiveState()
	d.alerts.syncRequests(s.Requests)
	status := trayStatus(s)
	if s.AlwaysAllow {
		status += " · 始终允许接收"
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
}
