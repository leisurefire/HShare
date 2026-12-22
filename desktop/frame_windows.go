package main

import (
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

var setFrameTheme = windows.NewLazySystemDLL("uxtheme.dll").NewProc("SetWindowThemeAttribute")
var copyFrameCoordinate = windows.NewLazySystemDLL("kernel32.dll").NewProc("RtlMoveMemory")

// The WebView occupies the former caption. Windows still owns the caption
// buttons, system menu, resize borders, drag, double-click and Snap Layouts.
// The main window puts its mode switch in the centre of the drag region.
func nativeFrame(hwnd uintptr, msg uint32, wp, lp uintptr) (uintptr, bool) {
	switch msg {
	case w32.WM_CREATE, w32.WM_NCCALCSIZE, w32.WM_NCHITTEST, w32.WM_NCMOUSELEAVE, w32.WM_ACTIVATE, w32.WM_DPICHANGED:
	default:
		return 0, false
	}
	// Ignore Wails' internal message window.
	if w32.GetWindowLong(hwnd, w32.GWL_STYLE)&w32.WS_CAPTION != w32.WS_CAPTION {
		return 0, false
	}
	dpi := w32.GetDpiForWindow(hwnd)
	switch msg {
	case w32.WM_CREATE:
		// WTA_NONCLIENT: suppress the native title and icon only in the
		// caption, leaving WM_GETTEXT and WM_GETICON intact for Alt+Tab.
		const noDrawCaptionIcon = 1 | 2
		opts := [2]uint32{noDrawCaptionIcon, noDrawCaptionIcon}
		setFrameTheme.Call(hwnd, 1, uintptr(unsafe.Pointer(&opts)), unsafe.Sizeof(opts))
		w32.SetWindowPos(hwnd, 0, 0, 0, 0, 0, w32.SWP_FRAMECHANGED|w32.SWP_NOMOVE|w32.SWP_NOSIZE|w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)
	case w32.WM_NCCALCSIZE:
		if wp == 0 || lp == 0 {
			return 0, false
		}
		// Let DefWindowProc calculate the resize insets, including maximised
		// work-area offsets. Reclaim only the caption above the client.
		// lp points to NCCALCSIZE_PARAMS in USER32 memory. Copy only
		// rgrc[0].top, without retaining a Go pointer into the message.
		var top int32
		addr := lp + unsafe.Offsetof(w32.RECT{}.Top)
		copyFrameCoordinate.Call(uintptr(unsafe.Pointer(&top)), addr, unsafe.Sizeof(top))
		w32.DefWindowProc(hwnd, msg, wp, lp)

		if w32.IsZoomed(hwnd) {
			top += int32(w32.GetSystemMetricsForDpi(w32.SM_CYSIZEFRAME, dpi) + w32.GetSystemMetricsForDpi(w32.SM_CXPADDEDBORDER, dpi))
		}
		copyFrameCoordinate.Call(addr, uintptr(unsafe.Pointer(&top)), unsafe.Sizeof(top))
		return 0, true
	case w32.WM_DPICHANGED, w32.WM_ACTIVATE:
		if msg == w32.WM_DPICHANGED {
			dpi = w32.UINT(wp & 0xffff)
		}
		_ = w32.ExtendFrameIntoClientAreaWithMargins(hwnd, w32.MARGINS{CyTopHeight: int32(40 * dpi / 96)})
	case w32.WM_NCMOUSELEAVE:
		return w32.DwmDefWindowProc(hwnd, msg, wp, lp)
	case w32.WM_NCHITTEST:
		if hit, ok := w32.DwmDefWindowProc(hwnd, msg, wp, lp); ok && hit != w32.HTCLIENT && hit != w32.HTNOWHERE {
			return hit, true
		}
		x, y, ok := w32.ScreenToClient(hwnd, int(int16(lp)), int(int16(lp>>16)))
		if !ok {
			return 0, false
		}
		width := int(w32.GetClientRect(hwnd).Right)
		if y >= 0 && y < int(40*dpi/96) {
			if !w32.IsZoomed(hwnd) && y < int(5*dpi/96) {
				if x < int(6*dpi/96) {
					return w32.HTTOPLEFT, true
				}
				if x >= width-int(6*dpi/96) {
					return w32.HTTOPRIGHT, true
				}
				return w32.HTTOP, true
			}
			if hit := captionButton(hwnd, x, y, width, int(dpi)); hit != 0 {
				return hit, true
			}
			// Keep the centred 184 DIP mode switch interactive (see .modes).
			if 2*x >= width-int(188*dpi/96) && 2*x <= width+int(188*dpi/96) && y >= int(10*dpi/96) && w32.GetWindowText(hwnd) == "HShare" {
				return w32.HTCLIENT, true
			}
			if x >= 0 && x < width {
				return w32.HTCAPTION, true
			}
		}
	}
	return 0, false
}

// DWM may report HTCLIENT over all three buttons when maximised.
// Recover the native hit codes from the actual cluster, excluding the
// invisible resize gutter. Never draw substitute controls in HTML.
func captionButton(hwnd uintptr, x, y, width, dpi int) uintptr {
	if x < width-180*dpi/96 || x >= width {
		return 0
	}
	var bounds w32.RECT
	if w32.DwmGetWindowAttribute(hwnd, w32.DWMWA_CAPTION_BUTTON_BOUNDS, unsafe.Pointer(&bounds), unsafe.Sizeof(bounds)) != 0 || bounds.Right <= bounds.Left {
		return 0
	}
	outer := w32.GetWindowRect(hwnd)
	left, _ := w32.ClientToScreen(hwnd, 0, 0)
	return buttonAt(x, y, width, int(bounds.Left)+int(outer.Left)-left, int(bounds.Bottom-bounds.Top))
}

func buttonAt(x, y, width, left, height int) uintptr {
	if x < left || x >= width || y < 0 || y >= height || left < 0 {
		return 0
	}
	return [...]uintptr{w32.HTMINBUTTON, w32.HTMAXBUTTON, w32.HTCLOSE}[3*(x-left)/(width-left)]
}
