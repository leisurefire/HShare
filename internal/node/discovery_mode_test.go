package node

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"honshare/internal/proto"
	"honshare/internal/winrt"
)

// Opt in with the absolute path of a built Windows helper. This checks the
// bridge-to-UI data path without starting a scanner, publisher or transfer.
func TestInstalledRadioProbe(t *testing.T) {
	path := os.Getenv("HSHARE_PROBE_BRIDGE")
	if path == "" {
		t.Skip("no bridge selected")
	}
	b, err := winrt.Start(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	r, err := b.Info()
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{radio: *r, bridge: b}
	info := n.BLEInfo()
	t.Logf("default=%s hardware=%s driver=%s Intel=%v (%s v%d) Realtek DLL=%v eligible=%v", r.RadioVendor, r.RadioHardware, r.RadioDriver, info["intel_ioctl_available"], r.IntelIoctlVendor, r.IntelApiVer, r.RealtekDllAvailable, info["realtek_available"])
	if info["enabled"] != true || r.RadioHardware == "" || r.RadioDriver == "" {
		t.Fatal("default radio metadata unavailable")
	}
	if r.RadioVendor != "Realtek" && info["realtek_available"] == true {
		t.Fatal("unmatched Realtek plugin")
	}
	if r.RadioVendor == "Intel" && r.IntelIoctlAvailable && info["intel_ioctl_available"] != true {
		t.Fatal("Intel interface missing from desktop diagnostics")
	}
}

func TestRegisteredServiceRequiresOEM(t *testing.T) {
	r := map[string]any{"backend_used": "intel-ioctl", "gatt_status": "Registered", "intel_slots": []any{"one"}}
	if validateBroadcast("intel-ioctl", r) == nil {
		t.Fatal("missing discoverability flag")
	}
	r["gatt_discoverable"] = false
	if err := validateBroadcast("intel-ioctl", r); err != nil {
		t.Fatal(err)
	}
	r["gatt_error"] = "registration failed"
	if validateBroadcast("intel-ioctl", r) == nil {
		t.Fatal("ignored GATT failure")
	}
	delete(r, "gatt_error")
	r["backend_used"] = "winrt"
	r["single_status"] = "Started(Success)"
	if validateBroadcast("winrt", r) == nil {
		t.Fatal("WinRT must confirm a real advertisement")
	}
}

// Explicit local opt-in only. Uses anonymous flags or a dummy manufacturer
// section, no HShare name, sender identity, receive handler or file transfer.
func TestBridgeStopCycles(t *testing.T) {
	path := os.Getenv("HSHARE_TEST_STOP_BRIDGE")
	if path == "" {
		t.Skip("no test bridge selected")
	}
	b, err := winrt.Start(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	r, err := b.Info()
	if err != nil {
		t.Fatal(err)
	}
	if !intelPlugin.available(*r) {
		t.Skip("no Intel OEM interface")
	}
	if err := b.ScanStart(true, false); err != nil {
		t.Fatal(err)
	}
	defer b.ScanStop()
	for _, count := range []int{3, 0, 3, 2, 0} {
		req := winrt.AdvStartReq{Backend: "intel-ioctl", GattServer: true}
		if count == 0 {
			req.Backend = "winrt"
			req.SingleLegacy = true
			req.MfgCompany = 0xffff
			req.MfgData = []byte{0}
		}
		for i := 0; i < count; i++ {
			req.Slots = append(req.Slots, winrt.AdvSlot{RawAdv: []byte{2, 1, 4}})
		}
		result, err := b.AdvStart(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateBroadcast(req.Backend, result); err != nil {
			t.Fatal(err, result)
		}
		if count != 0 {
			if slots, _ := result["intel_slots"].([]any); len(slots) != count {
				t.Fatal("incomplete OEM start")
			}
		}
		for i := 0; i < 2; i++ {
			if err := b.AdvStop(false); err != nil {
				t.Fatalf("%s %d slots, stop %d: %v", req.Backend, count, i+1, err)
			}
		}
		t.Logf("%s %d OEM slots, GATT %s: two stops confirmed", req.Backend, count, result["gatt_status"])
	}
}
func TestDiscoveryPrivacy(t *testing.T) {
	n, err := New(Config{StartHidden: true, ReceiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	n.sendBeacon() // no UDP socket: hidden mode must return before any write
	if !n.Hidden() || n.permitSender([]byte("x")) || n.StartLimited() == nil || n.SwitchDiscovery("auto", false) == nil {
		t.Fatal("must stay hidden with no history")
	}
	n.rememberSender([]byte("first"))
	n.rememberSender([]byte("first"))
	if n.KnownSenders() != 1 {
		t.Fatal("key dedup")
	}
	n.limited.Store(true)
	if !n.permitSender([]byte("first")) || n.permitSender([]byte("other")) || n.permitSender(nil) {
		t.Fatal("sender check")
	}
	if n.ClearSenders() == nil {
		t.Fatal("must stop restricted broadcasts before clearing")
	}
	if err := n.SetHidden(true, "", false); err != nil {
		t.Fatal(err)
	}
	if n.ClearSenders() != nil || n.KnownSenders() != 0 || n.Limited() {
		t.Fatal("reset")
	}
	if err := n.SetHidden(false, "", false); err != nil || n.Hidden() {
		t.Fatal("restore")
	}
}
func TestIntelCorrelationOnly(t *testing.T) {
	key := []byte("local-key-for-test-only")
	a, b := proto.EncodeBLESecureAdv(key, "0123456789AB")
	req := winrt.AdvStartReq{Backend: "intel-ioctl", SvcData: []byte("secret"), MfgData: []byte("secret"), Slots: []winrt.AdvSlot{{SvcData: []byte("secret")}, {MfgData: a, SvcData: b}, {MfgData: proto.EncodeBLESecure1E(key)}}}
	if err := restrictIntel(&req); err != nil {
		t.Fatal(err)
	}
	if len(req.Slots) != 2 || len(req.SvcData)+len(req.MfgData)+len(req.GattServiceData) != 0 || req.Slots[0].MfgData[0] != 0x1f || req.Slots[1].MfgData[0] != 0x1e {
		t.Fatal("unexpected public data")
	}
	if restrictIntel(&req) == nil {
		t.Fatal("must reject incomplete input")
	}
}
func TestBLECacheAndCompatibility(t *testing.T) {
	n, _ := New(Config{ReceiveDir: t.TempDir()})
	var req winrt.AdvStartReq
	name := "我的电脑Pro"
	summary := "010203040506"
	mfg := proto.EncodeBLEMfgAdv(summary, proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData)
	short := proto.EncodeBLEMfgAdvWithName(summary, proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData, name, 7)
	compatIdentity(&req, mfg, short, proto.EncodeBLESvcDataMax(name, 16))
	if len(req.MfgData)+7 > 31 || len(req.GattServiceData) > 18 || len(req.SingleSvcData) > 0 {
		t.Fatal("legacy budget")
	}
	ev := winrt.BLEAdvEvent{Addr: "11:22:33:44:55:66", RSSI: -55, Mfg: []winrt.BLEAdvMfg{{Company: proto.BLECompanyHuawei, Data: proto.EncodeBLEMfgAdvWithName(summary, proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData, name, 22)}}}
	n.onBLEAdv(ev)
	ev.Mfg[0].Data = short
	n.onBLEAdv(ev)
	if ds := n.Devices(); len(ds) != 1 || ds[0].Nickname != name {
		t.Fatal(ds)
	}
	ev.Mfg[0].Data = proto.EncodeBLEMfgAdv("F10203040506", proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData)
	n.onBLEAdv(ev)
	if ds := n.Devices(); len(ds) != 1 || ds[0].Nickname == name {
		t.Fatal(ds)
	}
}

func TestDiscoveryPlugins(t *testing.T) {
	intel := winrt.AdapterInfo{RadioVendor: "Intel", IntelIoctlAvailable: true, RealtekDllAvailable: true}
	rtk := winrt.AdapterInfo{RadioVendor: "Realtek", RealtekDllAvailable: true, IntelIoctlAvailable: true}
	for _, tc := range []struct {
		name, choice string
		radio        winrt.AdapterInfo
		blocked      bool
		fail, want   string
	}{
		{"intel with unrelated DLL", "auto", intel, false, "", "intel-ioctl"},
		{"realtek with second radio", "auto", rtk, false, "", "realtek-dll"},
		{"no vendor opt-in", "winrt-compat", intel, false, "", "compat"},
		{"services busy", "auto", intel, true, "", "compat"},
		{"no silent vendor switch", "intel-ioctl", rtk, false, "", "compat"},
		{"stale Realtek setting", "realtek-dll", intel, false, "", "compat"},
		{"unknown radio", "auto", winrt.AdapterInfo{RealtekDllAvailable: true}, false, "", "compat"},
		{"generic Intel", "auto", winrt.AdapterInfo{RadioVendor: "Intel", RealtekDllAvailable: true}, false, "", "compat"},
		{"generic Realtek", "auto", winrt.AdapterInfo{RadioVendor: "Realtek"}, false, "", "compat"},
		{"AMD wireless", "auto", winrt.AdapterInfo{RadioVendor: "MediaTek", RealtekDllAvailable: true}, false, "", "compat"},
		{"Qualcomm", "auto", winrt.AdapterInfo{RadioVendor: "Qualcomm"}, false, "", "compat"},
		{"bad OEM slots", "auto", intel, false, "slots", "intel-ioctl compat"},
		{"DLL open failed", "auto", rtk, false, "realtek-dll", "realtek-dll compat"},
		{"truncated GATT", "auto", intel, true, "partial", "compat single-legacy"},
		{"compact explicit", "winrt-compact", intel, false, "", "compact"},
		{"no publisher", "winrt-compat", intel, false, "publisher", "compat single-legacy gatt-0e-pure"},
		{"no GATT", "auto", intel, false, "all", "intel-ioctl compat single-legacy gatt-0e-pure"},
		{"invalid choice", "invalid", intel, false, "invalid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			note, err := runDiscovery(tc.choice, tc.radio, tc.blocked, func(backend, profile, stack string) (map[string]any, error) {
				if stack != "dual" {
					t.Fatal(stack)
				}
				label := profile
				if backend != "winrt" {
					label = backend
				}
				calls = append(calls, label)
				if tc.fail == label || tc.fail == "all" {
					return nil, errors.New("unavailable")
				}
				res := map[string]any{"backend_used": backend, "gatt_status": "Started", "single_status": "Started(Success)"}
				if tc.fail == "partial" && profile == "compat" {
					res["gatt_status"] = "StartedWithoutAllAdvertisementData"
				}
				if tc.fail == "publisher" {
					res["single_status"] = "Aborted(ResourceInUse)"
				}
				if tc.fail != "slots" && backend != "winrt" {
					res[strings.Split(backend, "-")[0]+"_slots"] = []any{"ok"}
				}
				return res, nil
			})
			if got := strings.Join(calls, " "); got != tc.want || (err != nil) != (tc.fail == "all" || tc.fail == "invalid") || len(calls) > 1 && note == "" {
				t.Fatalf("got %q, want %q, note=%q err=%v", got, tc.want, note, err)
			}
		})
	}
}

func TestCompactPacket(t *testing.T) {
	for _, name := range []string{"工作室电脑", "Bluetooth", "🎧私人电脑"} {
		short := proto.EncodeBLEMfgAdvWithName("012345ABCD67", proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData, name, 7)
		req := winrt.AdvStartReq{SvcData: proto.EncodeBLESvcData(name), GattServer: true}
		compactAdvertisement(&req, short, name)
		if 3+4+len(req.MfgData) > 31 || len(req.GattServiceData) > 9 || len(req.SvcData) != 0 || !req.SingleLegacy || *req.MfgLegacy || *req.SvcLegacy || req.UseExtended {
			t.Fatal("packet budget", req)
		}
		info, ok := proto.DecodeBLEAdv([]proto.BLEMfg{{Company: proto.BLECompanyHuawei, Data: req.MfgData}}, nil)
		if !ok || info.DeviceName == "" || !strings.HasPrefix(name, info.DeviceName) || !utf8.Valid(req.GattServiceData[2:]) || string(req.GattServiceData[2:]) != info.DeviceName {
			t.Fatal(info)
		}
	}
}

func TestOEMResultMustConfirmGATTAndSlots(t *testing.T) {
	res := map[string]any{"backend_used": "intel-ioctl", "intel_slots": []any{"a"}}
	if validateBroadcast("intel-ioctl", res) == nil {
		t.Fatal("missing GATT status")
	}
	res["gatt_status"] = "Started"
	if err := validateBroadcast("intel-ioctl", res); err != nil {
		t.Fatal(err)
	}
	if validateBroadcast("realtek-dll", res) == nil {
		t.Fatal("wrong backend accepted")
	}
	delete(res, "intel_slots")
	if validateBroadcast("intel-ioctl", res) == nil {
		t.Fatal("no slots")
	}
	res["backend_used"] = "winrt"
	res["single_status"] = "Aborted(RadioNotAvailable)"
	if validateBroadcast("winrt", res) == nil {
		t.Fatal("failed publisher")
	}
	res["single_status"] = "Started(Success)"
	if err := validateBroadcast("winrt", res); err != nil {
		t.Fatal(err)
	}
}

func TestCompatibilityPublishers(t *testing.T) {
	const id = "012345ABCD67"
	name := "工作室电脑"
	mfg := proto.EncodeBLEMfgAdv(id, proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData)
	svc := proto.EncodeBLEExtendedNames(name, name)
	short := proto.EncodeBLEMfgAdvWithName(id, proto.BLEFlagsHuaweiPCManager, proto.DefaultPCBusinessData, name, 7)
	key := []byte("test-key-for-identity-only")
	mf, sv := proto.EncodeBLESecureAdv(key, id)
	for _, ext := range []bool{false, true} {
		plan := compatPublishers(ext, mfg, svc, short, mf, sv, proto.EncodeBLESecure1E(key))
		if len(plan) < 4 || plan[0].Group != "identity" || plan[0].Extended != ext {
			t.Fatal(plan)
		}
		for _, p := range plan {
			size := 3
			if len(p.Manufacturer) > 0 {
				size += 4 + len(p.Manufacturer)
			}
			if len(p.Service) > 0 {
				size += 4 + len(p.Service)
			}
			if !p.Extended && size > 31 {
				t.Fatalf("legacy packet %s too large: %d", p.Group, size)
			}
			if p.Group != "identity" {
				continue
			}
			info, ok := proto.DecodeBLEAdv([]proto.BLEMfg{{Company: proto.BLECompanyHuawei, Data: p.Manufacturer}}, []proto.BLESection{{Type: 0x16, Data: append([]byte{0x35, 0xfe}, p.Service...)}})
			if !ok || info.Summary != id || info.DeviceName == "" || !strings.HasPrefix(name, info.DeviceName) || p.Extended && info.DeviceName != name {
				t.Fatalf("bad identity: %+v", info)
			}
		}
	}
}
func TestDiscoveryRoutesAdvertiseLocalSubnet(t *testing.T) {
	n, err := New(Config{Nickname: "TestPC", ReceiveDir: "."})
	if err != nil {
		t.Fatal(err)
	}
	n.bleBackendUsed = "winrt"
	n.bleAdvMode = "compat"
	n.rsaPubDER = []byte("test-key-for-identity-only")
	for _, tc := range []struct {
		ip   string
		bits int
		want string
	}{
		{"192.168.12.42", 24, "192.168.12.255"}, {"10.23.4.2", 23, "10.23.5.255"}, {"127.0.0.1", 8, ""}, {"169.254.2.3", 16, ""}, {"10.0.0.2", 32, ""},
	} {
		route, ok := subnetRoute(&net.IPNet{IP: net.ParseIP(tc.ip), Mask: net.CIDRMask(tc.bits, 32)})
		if ok != (tc.want != "") {
			t.Fatal(tc)
		}
		if !ok {
			continue
		}
		p := n.pcDiscoverPayload(route.source.String())
		if route.broadcast.String() != tc.want || p.WLANIP != tc.ip || !strings.Contains(p.CoAPUri, tc.ip) || !strings.Contains(p.ExtendServiceData, "summary:") {
			t.Fatal(tc, p)
		}
	}
	n.bleBackendUsed = "intel-ioctl"
	n.bleAdvMode = "single-legacy"
	if payload := n.pcDiscoverPayload("192.168.12.42"); payload.ExtendServiceData != "" {
		t.Fatal("changed OEM dual profile")
	}
}

func TestCompactSendProfile(t *testing.T) {
	for _, tc := range []struct {
		name, fail, order       string
		hidden, limited, reject bool
		sends                   int
	}{
		{"normal", "", "compat compact", false, false, false, 1},
		{"reject once", "", "compat compact", false, false, true, 1},
		{"fallback before offer", "compat", "compat single-legacy compact", false, false, false, 1},
		{"failed preparation", "both", "compat single-legacy compact", false, false, false, 0},
		{"hidden", "", "", true, false, false, 1},
		{"limited", "", "", true, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, _ := New(Config{Nickname: "PC", StartHidden: tc.hidden, ReceiveDir: t.TempDir()})
			n.bleBackendUsed = "winrt"
			n.bleAdvMode = "compact"
			n.limited.Store(tc.limited)
			var started []string
			sends := 0
			rejected := errors.New("dtcp: receiver rejected transfer (reject, previewOK=false)")
			err := n.withSendProfile(func(backend, mode, stack string) (map[string]any, error) {
				if backend != "winrt" || stack != "dual" {
					t.Fatal(backend, stack)
				}
				started = append(started, mode)
				if mode == tc.fail || tc.fail == "both" && mode != "compact" {
					return nil, errors.New("unavailable")
				}
				return map[string]any{"backend_used": "winrt", "gatt_status": "Started", "single_status": "Started(Success)"}, nil
			}, func() error {
				sends++
				if !tc.hidden && (len(started) == 0 || started[len(started)-1] == "compact") {
					t.Fatal("sent in compact mode")
				}
				if tc.reject {
					return rejected
				}
				return nil
			})
			if sends != tc.sends || strings.Join(started, " ") != tc.order || (tc.reject || tc.sends == 0) != (err != nil) || tc.reject && !errors.Is(err, rejected) {
				t.Fatal(sends, started, err)
			}
		})
	}
}
