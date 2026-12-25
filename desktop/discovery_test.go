package main

import (
	"strings"
	"testing"
	"time"

	"honshare/internal/proto"
)

func TestCheckObserveConflictsAndTrays(t *testing.T) {
	var c Check
	for _, tc := range []struct {
		exe, svc string
	}{
		{"HnTrustCircleService.exe", "HONOR TrustCircle (HnTrustCircleService)"},
		{"MateBookService.exe", "Huawei MateBook Service (MateBookService)"},
		{"HwDistributedMainService.exe", "Huawei Distributed (HwDistributedMainService)"},
		{"HnrSmService.exe", "Honor Share Manager (HnrSmService)"},
		{"HonorShare.exe", ""},
		{"HonorConnect.exe", ""},
		{"svchost.exe", "Custom Host (MateBookService)"},
		{"PcManagerTray.exe", ""},
		{"HonorWorkStation.exe", ""},
		{"HiHonorNote.exe", ""},
		{"notepad.exe", ""},
	} {
		c.observe(tc.exe, tc.svc)
	}
	if len(c.Conflicts) != 7 {
		t.Fatalf("expected 7 conflicts, got %d: %v", len(c.Conflicts), c.Conflicts)
	}
	if len(c.Trays) != 3 {
		t.Fatalf("expected 3 trays, got %d: %v", len(c.Trays), c.Trays)
	}
	joined := strings.Join(c.Conflicts, "\n")
	for _, want := range []string{"MateBookService.exe", "HwDistributedMainService.exe", "HnrSmService.exe", "HonorShare.exe", "HonorConnect.exe", "svchost.exe"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in conflicts: %v", want, c.Conflicts)
		}
	}
}

func TestStartupDiscoveryAndEnhancedAvailability(t *testing.T) {
	win := Check{Windows: true}
	for _, mode := range []string{"auto", "intel-ioctl", "realtek-ioctl", "qualcomm-hci", "mediatek-ioctl", "realtek-dll", "winrt-compat", "winrt-compact", "winrt"} {
		if got := startupDiscovery(mode, win); got != mode {
			t.Fatalf("startupDiscovery(%q) = %q, want %q", mode, got, mode)
		}
	}
	if got := startupDiscovery("bogus", win); got != "winrt-compat" {
		t.Fatalf("unknown mode fell back to %q, want winrt-compat", got)
	}

	info := map[string]any{
		"intel_ioctl_available":    false,
		"realtek_ioctl_available":  true,
		"qualcomm_hci_available":   true,
		"mediatek_ioctl_available": true,
		"realtek_available":        true,
	}
	if enhancedModeAvailable("intel-ioctl", info) {
		t.Fatal("intel-ioctl should be unavailable")
	}
	for _, mode := range []string{"realtek-ioctl", "qualcomm-hci", "mediatek-ioctl", "realtek-dll"} {
		if !enhancedModeAvailable(mode, info) {
			t.Fatalf("%s should be available", mode)
		}
	}
}

func TestClassifyConflicts(t *testing.T) {
	var c Check
	c.observe("PCManagerTray.exe", "")
	c.observe("HnOfficeCenterTray.exe", "")
	c.observe("OtherService.exe", "")
	if len(c.Trays) != 2 || len(c.Conflicts) != 0 {
		t.Fatal(c)
	}
	c.observe("HNTRUSTCIRCLESERVICE.EXE", "Trust Service (Trust)")
	c.observe("NearbyService.exe", "")
	c.observe("HiConnectivityService.exe", "")
	if len(c.Conflicts) != 3 || !strings.Contains(c.Conflicts[0], "Trust Service") {
		t.Fatal(c)
	}
}

func TestCompactRejectionStage(t *testing.T) {
	prefix := "精简广播 → Windows 兼容 · dtcp: receiver rejected transfer (reject, previewOK="
	if !strings.Contains(explain(prefix+"false)"), "未重发") || !strings.Contains(explain(prefix+"true)"), "已确认预览") {
		t.Fatal("wrong phase for compact send")
	}
}
func TestPhoneDiscoveryTransitions(t *testing.T) {
	table := proto.NewDeviceTable(time.Minute)
	lan := proto.DeviceInfo{UDID: "uid", DeviceHash: "abc", Nickname: "test", Summary: "coap", DeviceType: proto.DevicePhone, IP: "192.0.2.1"}
	table.Upsert(lan)
	if !peer(lan).Waiting {
		t.Fatal("CoAP-only phone incorrectly treated as LAN peer")
	}
	radio := proto.DeviceInfo{DeviceHash: "abc", BLEAddr: "00:00:00:00:00:01", BLESummary: "AABBCCDDEEFF", Summary: "AABBCCDDEEFF", Nickname: "test", BLEPublish: true}
	if !table.Upsert(radio) {
		t.Fatal("no notification when Bluetooth became available")
	}
	for _, next := range []proto.DeviceInfo{radio, lan, radio, lan} {
		table.Upsert(next)
		d, ok := table.Get(peer(lan).Key)
		if !ok || peer(d).Waiting || peer(d).Key != peer(lan).Key || d.BLEAddr != radio.BLEAddr {
			t.Fatal(d)
		}
	}
}
func TestErrorStage(t *testing.T) {
	for input, part := range map[string]string{"BLE incoming session: accept p2p tcp": "直连", "BLE GATT connect: timed out": "蓝牙", "DFile timeout": "文件", "dial DTCP:Cmd": "预览"} {
		if !strings.Contains(explain(input), part) {
			t.Fatal(input)
		}
	}
}

func TestDiscoveryPreference(t *testing.T) {
	c := Check{Windows: true}
	if startupDiscovery("", c) != "winrt-compat" || startupDiscovery("bad", c) != "winrt-compat" {
		t.Fatal("wrong fresh install profile")
	}
	if startupDiscovery("winrt", c) != "winrt" {
		t.Fatal("overrode standard preference")
	}
	for _, mode := range []string{"intel-ioctl", "realtek-dll", "winrt-compat", "winrt-compact", "auto"} {
		if startupDiscovery(mode, c) != mode {
			t.Fatal("lost choice", mode)
		}
	}
	c.Conflicts = []string{"NearbyService.exe"}
	if startupDiscovery("intel-ioctl", c) != "intel-ioctl" || startupDiscovery("winrt-compat", c) != "winrt-compat" {
		t.Fatal("unexpected service handling")
	}
	if startupDiscovery("", Check{}) != "" {
		t.Fatal("WinRT on other platform")
	}
}
