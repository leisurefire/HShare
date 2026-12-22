package main

import (
	"honshare/internal/proto"
	"strings"
	"testing"
	"time"
)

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
	lan := proto.DeviceInfo{UDID: "uid", Nickname: "test", Summary: "coap", DeviceType: proto.DevicePhone, IP: "192.0.2.1"}
	table.Upsert(lan)
	if !peer(lan).Waiting {
		t.Fatal("CoAP-only phone incorrectly treated as LAN peer")
	}
	radio := proto.DeviceInfo{BLEAddr: "00:00:00:00:00:01", BLESummary: "AABBCCDDEEFF", Summary: "AABBCCDDEEFF", Nickname: "test", BLEPublish: true}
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
