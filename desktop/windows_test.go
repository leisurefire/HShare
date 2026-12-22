package main

import (
	"runtime"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestWindowOptions(t *testing.T) {
	main := mainWindowOptions()
	if main.Frameless || !main.EnableFileDrop || (runtime.GOOS == "windows" && (main.Title != "HShare" || main.Windows.DisableIcon || main.BackgroundType == application.BackgroundTypeSolid)) {
		t.Fatal("native main frame or drop target changed")
	}
	for page, name := range map[string]string{"privacy": "settings", "wifi": "settings", "bluetooth": "settings", "profile": "profile"} {
		o, err := panelOptions(page)
		if err != nil || o.Name != name || o.URL != "/?panel="+page || o.Frameless || o.EnableFileDrop || o.Title == "" {
			t.Fatalf("invalid panel %q", page)
		}
	}
	if _, err := panelOptions("file:///"); err == nil {
		t.Fatal("unexpected panel accepted")
	}
}
