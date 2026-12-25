//go:build !windows

package main

import (
	"errors"
	"os"
	"strings"

	"honshare/internal/ui"
)

func openLANPort(string, []byte) (lanPort, error) {
	return nil, errors.New(ui.Text("此平台还未接入同 WLAN 分享", "Same WLAN sharing is unavailable on this platform."))
}

const useMica = false

func inspectServices() Check { return Check{} }
func (d *Desktop) OpenServices() error {
	return errors.New(ui.Text("此功能仅适用于 Windows", "Available on Windows only."))
}

func decorateInbox(string) error { return nil }

func (d *Desktop) nativeFrame(uintptr, uint32, uintptr, uintptr) (uintptr, bool) { return 0, false }

func systemChinese() bool {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(key); v != "" {
			lang, _, _ := strings.Cut(strings.ToLower(v), ".")
			return lang == "zh" || strings.HasPrefix(lang, "zh_") || strings.HasPrefix(lang, "zh-")
		}
	}
	return false
}

func fullscreenActive() bool { return false }
func clearRequestHistory()   {}
