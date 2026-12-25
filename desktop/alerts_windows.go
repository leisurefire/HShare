package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

// Inspect top-level windows only when a new request arrives. Compare the
// client area in screen coordinates to the whole monitor, not its work area.
// This covers borderless games and full-screen video on secondary displays.
func coversMonitor(client, screen w32.RECT) bool {
	return screen.Right > screen.Left && screen.Bottom > screen.Top &&
		client.Left <= screen.Left && client.Top <= screen.Top &&
		client.Right >= screen.Right && client.Bottom >= screen.Bottom
}

func fullscreenWindow(hwnd uintptr) bool {
	if !w32.IsWindowVisible(hwnd) {
		return false
	}
	var info w32.WINDOWINFO
	info.CbSize = uint32(unsafe.Sizeof(info))
	if w32.GetWindowInfo(hwnd, &info) == 0 || info.DwStyle&w32.WS_MINIMIZE != 0 ||
		info.DwExStyle&(w32.WS_EX_TRANSPARENT|w32.WS_EX_NOACTIVATE) != 0 {
		return false
	}
	if !coversMonitor(info.RcClient, w32.GetMonitorInfoForWindow(hwnd).RcMonitor) {
		return false
	}
	if _, pid := w32.GetWindowThreadProcessId(hwnd); pid == os.Getpid() || pid == 0 {
		return false
	}
	switch w32.GetClassName(hwnd) {
	case "Progman", "WorkerW", "Shell_TrayWnd", "Shell_SecondaryTrayWnd":
		return false
	}
	var cloaked uint32
	w32.DwmGetWindowAttribute(hwnd, w32.DWMWA_CLOAKED, unsafe.Pointer(&cloaked), unsafe.Sizeof(cloaked))
	return cloaked == 0
}

var checkFullscreen = windows.NewCallback(func(hwnd, _ uintptr) uintptr {
	if fullscreenWindow(hwnd) {
		return 0
	}
	return 1
})

func fullscreenActive() bool {
	// A stopped enumeration means a fullscreen window was found. On a
	// desktop enumeration failure, also prefer the non-interrupting path.
	return !w32.EnumWindows(checkFullscreen, 0)
}

// Wails v3's Windows RemoveDeliveredNotification is a no-op. Use the bundled
// WinRT helper without starting the Bluetooth or Wi-Fi Direct services.
func clearRequestHistory() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(exe), "honshare-winrt.exe"), "--clear-request-history")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		log.Printf("HShare notification cleanup: %v", err)
	}
}
