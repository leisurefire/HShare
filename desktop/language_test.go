package main

import (
	"errors"
	"strings"
	"testing"

	"honshare/internal/ui"
)

func TestDisplayLanguage(t *testing.T) {
	old := ui.English
	defer func() { ui.English = old }()
	for id, want := range map[uint16]string{0x0804: "zh-CN", 0x0404: "zh-CN", 0x0c04: "zh-CN", 0x1004: "zh-CN", 0x0409: "en", 0x0411: "en", 0x0407: "en", 0: "en"} {
		ui.English = !chineseUI(id)
		panel, err := panelOptions("sharing")
		if err != nil || language() != want || !strings.HasSuffix(panel.URL, "&lang="+want) || mainWindowOptions().URL != "/?lang="+want {
			t.Fatal(id, panel.URL)
		}
		if want == "en" {
			if trayStatus(State{Ready: true, Invisible: true}) != "Hidden" || !strings.Contains(toastOptions("test", Request{Kind: "text"}).Body, "send text") || !strings.Contains(explain("Compact mode → Windows compatibility · dtcp: receiver rejected transfer (reject, previewOK=false)"), "No retry") {
				t.Fatal("inconsistent English strings")
			}
		}
	}
}

func TestCancelPickerPreservesSelection(t *testing.T) {
	d := Desktop{files: []File{{Name: "keep.txt"}}}
	for _, err := range []error{nil, errors.New("cancelled by user"), errors.New("Canceled by user")} {
		if changed, problem := d.addSelection(nil, err); changed || problem != nil || len(d.files) != 1 || d.files[0].Name != "keep.txt" {
			t.Fatal(err)
		}
	}
	denied := errors.New("access denied")
	if _, err := d.addSelection(nil, denied); !errors.Is(err, denied) {
		t.Fatal("picker error lost")
	}
}

func TestDriverTrayStatus(t *testing.T) {
	old := ui.English
	defer func() { ui.English = old }()
	for id, name := range map[string]string{"intel-ioctl": "Intel", "realtek-ioctl": "Realtek", "realtek-dll": "Realtek", "qualcomm-hci": "Qualcomm", "mediatek-ioctl": "MediaTek"} {
		for _, english := range []bool{false, true} {
			ui.English = english
			status := trayStatus(State{Ready: true, Bluetooth: true, Radio: map[string]any{"backend_used": id}})
			if !strings.Contains(status, name) || !strings.Contains(status, ui.Text("公开发现", "Discoverable")) {
				t.Fatal(id, status)
			}
		}
	}
}
