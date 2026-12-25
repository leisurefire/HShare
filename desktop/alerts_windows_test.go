package main

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

func TestFullscreenBounds(t *testing.T) {
	screen := w32.RECT{Left: -1920, Top: -180, Right: 0, Bottom: 900}
	for _, tc := range []struct {
		name   string
		client w32.RECT
		want   bool
	}{
		{"secondary display", screen, true},
		{"borderless", w32.RECT{Left: -1921, Top: -181, Right: 1, Bottom: 901}, true},
		{"maximized above taskbar", w32.RECT{Left: -1920, Top: -180, Right: 0, Bottom: 860}, false},
		{"caption", w32.RECT{Left: -1920, Top: -150, Right: 0, Bottom: 900}, false},
		{"wrong display", w32.RECT{Right: 1920, Bottom: 1080}, false},
	} {
		if coversMonitor(tc.client, screen) != tc.want {
			t.Error(tc.name)
		}
	}
	if coversMonitor(screen, w32.RECT{}) {
		t.Fatal("invalid monitor")
	}
	t.Logf("Read-only full-screen detection on this desktop: %v", fullscreenActive())
}
