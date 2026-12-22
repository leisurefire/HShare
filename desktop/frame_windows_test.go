package main

import (
	"image"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

func TestNativeCaptionButtons(t *testing.T) {
	for _, dpi := range []int{96, 120, 144, 192} {
		width := 980 * dpi / 96
		left := width - 139*dpi/96
		height := 29 * dpi / 96
		switchArea := modeSwitchBounds(width, dpi)
		if !image.Pt(width/2, 48*dpi/96).In(switchArea) ||
			image.Pt(width/2, 56*dpi/96).In(switchArea) ||
			image.Pt(width/2+110*dpi/96, 32*dpi/96).In(switchArea) {
			t.Fatalf("mode switch overlaps drag region at dpi=%d", dpi)
		}
		for offset, want := range map[int]uintptr{23: w32.HTCLOSE, 69: w32.HTMAXBUTTON, 115: w32.HTMINBUTTON, 170: 0} {
			x := width - offset*dpi/96
			if got := buttonAt(x, 15*dpi/96, width, left, height); got != want {
				t.Fatalf("dpi=%d offset=%d hit=%d", dpi, offset, got)
			}
			if buttonAt(x, height, width, left, height) != 0 {
				t.Fatal("button extends into content")
			}
		}
	}
}
