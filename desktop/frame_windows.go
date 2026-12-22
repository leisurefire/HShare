package main

import (
	"image"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

var setFrameTheme = windows.NewLazySystemDLL("uxtheme.dll").NewProc("SetWindowThemeAttribute")
var copyFrameCoordinate = windows.NewLazySystemDLL("kernel32.dll").NewProc("RtlMoveMemory")

var gdi = windows.NewLazySystemDLL("gdi32.dll")
var createRectRgn = gdi.NewProc("CreateRectRgn")
var combineRgn = gdi.NewProc("CombineRgn")
var setWindowRgn = windows.NewLazySystemDLL("user32.dll").NewProc("SetWindowRgn")

const refreshCaption = w32.WM_APP + 0x3482

// Leave a small margin around the 184 DIP .modes switch in style.css.
func modeSwitchBounds(width, dpi int) image.Rectangle {
	return image.Rect(width/2-94*dpi/96, 10*dpi/96, width/2+94*dpi/96, 54*dpi/96)
}

// A transparent WebView still owns mouse input. Restrict its child window to
// the content below the caption and the two islands drawn by the frontend.
// Keep the rest of the caption on the host HWND for native input and DWM.
func clipWebView(hwnd uintptr, dpi int) {
	r := w32.GetClientRect(hwnd)
	width, height := int(r.Right), int(r.Bottom)
	if width <= 0 || height <= 0 {
		return
	}
	main := w32.GetWindowText(hwnd) == "HShare"
	for child := w32.GetWindow(hwnd, w32.GW_CHILD); child != 0; child = w32.GetWindow(child, w32.GW_HWNDNEXT) {
		if w32.GetClassName(child) != "Chrome_WidgetWin_0" {
			continue
		}
		region, _, _ := createRectRgn.Call(0, uintptr(60*dpi/96), uintptr(width), uintptr(height))
		if region == 0 {
			return
		}
		include := func(rect image.Rectangle) bool {
			part, _, _ := createRectRgn.Call(uintptr(rect.Min.X), uintptr(rect.Min.Y), uintptr(rect.Max.X), uintptr(rect.Max.Y))
			if part == 0 {
				return false
			}
			defer w32.DeleteObject(part)
			const rgnOr = 2
			ok, _, _ := combineRgn.Call(region, region, part, rgnOr)
			return ok != 0
		}
		// .brand / panel h1, and the centred .modes switch (style.css).
		ok := include(image.Rect(14*dpi/96, 8*dpi/96, 148*dpi/96, 56*dpi/96))
		if main {
			ok = ok && include(modeSwitchBounds(width, dpi))
		}
		if ok {
			if applied, _, _ := setWindowRgn.Call(child, region, 1); applied != 0 {
				return // Windows owns the region after success.
			}
		}
		w32.DeleteObject(region)
	}
}

// The WebView occupies the former caption. Windows still owns the caption
// buttons, system menu, resize borders, drag, double-click and Snap Layouts.
// The main window puts its mode switch in the centre of the drag region.
func (d *Desktop) nativeFrame(hwnd uintptr, msg uint32, wp, lp uintptr) (uintptr, bool) {
	switch msg {
	case refreshCaption, w32.WM_PARENTNOTIFY, w32.WM_SIZE, w32.WM_SHOWWINDOW,
		w32.WM_CREATE, w32.WM_NCCALCSIZE, w32.WM_NCHITTEST, w32.WM_NCMOUSEMOVE, w32.WM_NCMOUSELEAVE,
		w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONUP, w32.WM_NCLBUTTONDBLCLK, w32.WM_ACTIVATE, w32.WM_DPICHANGED, w32.WM_DROPFILES:
	default:
		return 0, false
	}
	// Ignore Wails' internal message window.
	if w32.GetWindowLong(hwnd, w32.GWL_STYLE)&w32.WS_CAPTION != w32.WS_CAPTION {
		return 0, false
	}
	dpi := w32.GetDpiForWindow(hwnd)
	switch msg {
	case refreshCaption:
		clipWebView(hwnd, int(dpi))
		return 0, true
	case w32.WM_PARENTNOTIFY, w32.WM_SIZE, w32.WM_SHOWWINDOW:
		// Run after Wails has applied the new child bounds.
		if msg != w32.WM_PARENTNOTIFY || uint16(wp) == w32.WM_CREATE {
			w32.PostMessage(hwnd, refreshCaption, 0, 0)
		}
	case w32.WM_CREATE:
		// Accept Explorer drops over the host as well as the WebView.
		if w32.GetWindowText(hwnd) == "HShare" {
			w32.DragAcceptFiles(hwnd, true)
		}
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
		w32.PostMessage(hwnd, refreshCaption, 0, 0)
		_ = w32.ExtendFrameIntoClientAreaWithMargins(hwnd, w32.MARGINS{CyTopHeight: int32(40 * dpi / 96)})
	case w32.WM_DROPFILES:
		defer w32.DragFinish(wp)
		if w32.GetWindowText(hwnd) == "HShare" {
			_, count := w32.DragQueryFile(wp, 0xffffffff)
			var paths []string
			for i := uint(0); i < count; i++ {
				path, _ := w32.DragQueryFile(wp, i)
				paths = append(paths, path)
			}
			go d.dropped(paths)
		}
		return 0, true
	case w32.WM_NCMOUSEMOVE, w32.WM_NCMOUSELEAVE, w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONUP, w32.WM_NCLBUTTONDBLCLK:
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
		if y >= 0 && y < int(60*dpi/96) {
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
			if image.Pt(x, y).In(modeSwitchBounds(width, int(dpi))) && w32.GetWindowText(hwnd) == "HShare" {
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
