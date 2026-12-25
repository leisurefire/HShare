package main

import (
	"errors"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/services/notifications"
)

type fakeNotifier struct {
	sent []notifications.NotificationOptions
	err  error
}

func (f *fakeNotifier) SendNotificationWithActions(o notifications.NotificationOptions) error {
	f.sent = append(f.sent, o)
	return f.err
}
func (*fakeNotifier) ServiceShutdown() error { return nil }

func TestIncomingAttention(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		tray, fullscreen, override, fail, wantFocus bool
	}{
		{"main open", false, false, false, false, true},
		{"hidden in tray", true, false, false, false, false},
		{"fullscreen", false, true, false, false, false},
		{"fullscreen opt out", false, true, true, false, true},
		{"tray even with opt out", true, true, true, false, false},
		{"notification failed during fullscreen", false, true, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Desktop{}
			d.hidden.Store(tc.tray)
			d.focusDuringFullscreen.Store(tc.override)
			n := &fakeNotifier{}
			if tc.fail {
				n.err = errors.New("notifications unavailable")
			}
			a := &transferAlerts{desktop: d, service: n}
			checks := 0
			fullscreen := func() bool { checks++; return tc.fullscreen }
			req := []Request{{ID: "hr:1", Kind: "file"}}
			id := a.syncRequests(req, fullscreen)
			if tc.wantFocus {
				if id != "hr:1" || len(n.sent) != 0 {
					t.Fatal("expected focus only")
				}
			} else if id != "" || len(n.sent) != 1 {
				t.Fatal("expected notification only")
			}
			d.hidden.Store(false)
			if a.syncRequests(req, func() bool { t.Fatal("checked same request twice"); return false }) != "" || len(n.sent) > 1 {
				t.Fatal("request replayed")
			}
			if (tc.tray || tc.override) && checks != 0 {
				t.Fatal("unnecessary window scan")
			}
			a.syncRequests(nil, nil)
			if len(a.tokens) != 0 {
				t.Fatal("expired request retained")
			}
		})
	}
}

func TestNotificationLifecycle(t *testing.T) {
	d := &Desktop{}
	d.hidden.Store(true)
	n := &fakeNotifier{}
	cleared := 0
	a := &transferAlerts{desktop: d, service: n, clearHistory: func() { cleared++ }}
	reqs := []Request{{ID: "hr:1"}, {ID: "hr:2"}}
	a.syncRequests(reqs, nil)
	if len(n.sent) != 2 {
		t.Fatal(n.sent)
	}
	// Sender already withdrew. OS callback arrives before the next UI refresh.
	a.respond(n.sent[0].ID, notifications.DefaultActionIdentifier)
	a.respond(n.sent[1].ID, "accept")
	if !d.hidden.Load() || d.issue != "" {
		t.Fatal("expired action opened the app or reported an error")
	}
	a.syncRequests(nil, nil)
	if cleared != 1 {
		t.Fatal("did not retire notifications")
	}
	a.syncRequests(reqs, nil)
	a.syncRequests(reqs[1:], nil)
	if cleared != 1 {
		t.Fatal("another notification is still actionable")
	}
	a.windowOpened()
	if a.tokens["hr:2"] != "" {
		t.Fatal("action remained valid after opening window")
	}
	a.syncRequests(reqs[1:], nil)
	if cleared != 2 || len(n.sent) != 4 {
		t.Fatal("stale or duplicate notification")
	}
	a.syncRequests(nil, nil)
	if cleared != 2 {
		t.Fatal("cleared twice")
	}
}

func TestFullscreenPreference(t *testing.T) {
	d := &Desktop{configDir: t.TempDir()}
	if !d.Snapshot().RespectFullscreen || markerEnabled(d.configDir, focusFullscreenMarker) {
		t.Fatal("default must protect fullscreen")
	}
	for _, enabled := range []bool{false, false, true, true} {
		if err := d.SetRespectFullscreen(enabled); err != nil {
			t.Fatal(err)
		}
		if d.Snapshot().RespectFullscreen != enabled || markerEnabled(d.configDir, focusFullscreenMarker) == enabled || alwaysAllowAtStartup(d.configDir) {
			t.Fatal("preference did not persist independently")
		}
	}
}
