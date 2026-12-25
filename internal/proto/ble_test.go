package proto

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBLEAdvEncodeDecodeRoundTrip(t *testing.T) {
	mfg := EncodeBLEMfgAdv("7E91A9A914DD", BLEFlagsHonorPC, DefaultPCBusinessData)
	wantMfg, _ := hex.DecodeString("0e5389010001010001067e91a9a914dd")
	if !bytes.Equal(mfg, wantMfg) {
		t.Fatalf("mfg mismatch:\ngot  %x\nwant %x", mfg, wantMfg)
	}

	svc := EncodeBLESvcData("DESKTOP-EXAMPLE")
	// Prepend 0xFE35 little-endian UUID as Windows DataSection 0x16 carries it.
	sec := append([]byte{0x35, 0xFE}, svc...)

	info, ok := DecodeBLEAdv(
		[]BLEMfg{{Company: BLECompanyHuawei, Data: mfg}},
		[]BLESection{{Type: 0x16, Data: sec}},
	)
	if !ok {
		t.Fatal("DecodeBLEAdv returned ok=false")
	}
	if info.Summary != "7E91A9A914DD" {
		t.Fatalf("summary=%q, want 7E91A9A914DD", info.Summary)
	}
	if info.DeviceName != "DESKTOP-EXAMPLE" {
		t.Fatalf("name=%q, want DESKTOP-EXAMPLE", info.DeviceName)
	}
	if info.NearbyVer != 9 || !info.IsShare || info.DeviceType != DevicePC {
		t.Fatalf("unexpected decoded fields: %+v", info)
	}
}

func TestBLEAdvDecodeRealPhone(t *testing.T) {
	// Real Mate 60 Pro packet shape observed in HnTrustCircleService.log:
	// Company 0x027D, 0x0E, flags 0x9089, biz 000000 010001, summary 1122334455AA
	mfg, _ := hex.DecodeString("0e9089000000010001061122334455aa")
	name := []byte("ExampleUser的Mate 60 Pro")
	sec := append([]byte{0x35, 0xFE, 0x0F, byte(0x60 | len(name))}, name...)

	info, ok := DecodeBLEAdv(
		[]BLEMfg{{Company: BLECompanyHuawei, Data: mfg}},
		[]BLESection{{Type: 0x16, Data: sec}},
	)
	if !ok {
		t.Fatal("failed to decode real phone BLE adv")
	}
	if info.Summary != "1122334455AA" {
		t.Fatalf("summary=%q", info.Summary)
	}
	if info.DeviceName != "ExampleUser的Mate 60 Pro" {
		t.Fatalf("name=%q", info.DeviceName)
	}
	if !info.IsShare || !info.IsHuawei || info.DeviceType != DevicePhone || info.NearbyVer != 9 {
		t.Fatalf("unexpected phone info: %+v", info)
	}
}

func TestBLEAdvVariantsAndNamePreservation(t *testing.T) {
	// 1. EncodeBLESvcDataMax fits Windows 11 GattServiceProvider 18B ServiceData cap.
	sd := EncodeBLESvcDataMax("这是一个非常长的中文设备名称HonShare-PC", 16)
	if len(sd) > 18 {
		t.Fatalf("EncodeBLESvcDataMax len=%d, want <= 18", len(sd))
	}
	// 2. 0x0F inside ManufacturerData.
	name := []byte("Mate 60 Pro")
	mfg0f := append([]byte{0x0F, byte(0x60 | len(name))}, name...)
	info, ok := DecodeBLEAdv([]BLEMfg{{Company: BLECompanyHuawei, Data: mfg0f}}, nil)
	if !ok || !info.IsShare || info.DeviceName != "Mate 60 Pro" {
		t.Fatalf("0x0F in mfg decode failed: ok=%v info=%+v", ok, info)
	}
	// 3. 0x0E inside 0xFE35 ServiceData.
	mfg0e := EncodeBLEMfgAdv("7E91A9A914DD", BLEFlagsHonorPC, DefaultPCBusinessData)
	sec0e := append([]byte{0x35, 0xFE}, mfg0e...)
	info2, ok := DecodeBLEAdv(nil, []BLESection{{Type: 0x16, Data: sec0e}})
	if !ok || !info2.IsShare || info2.Summary != "7E91A9A914DD" {
		t.Fatalf("0x0E in FE35 svc decode failed: ok=%v info=%+v", ok, info2)
	}
	// 4. DeviceTable preserves real nickname when later hex-only BLE summary arrives.
	tbl := NewDeviceTable(0)
	tbl.Upsert(DeviceInfo{Summary: "1122334455AA", BLESummary: "1122334455AA", Nickname: "ExampleUser的Mate 60 Pro", BtName: "ExampleUser的Mate 60 Pro", BLEAddr: "AA:BB:CC:DD:EE:FF"})
	tbl.Upsert(DeviceInfo{Summary: "1122334455AA", BLESummary: "1122334455AA", Nickname: "1122334455AA", BtName: "1122334455AA", BLEAddr: "AA:BB:CC:DD:EE:FF"})
	got, ok := tbl.Get("1122334455AA")
	if !ok || got.Nickname != "ExampleUser的Mate 60 Pro" {
		t.Fatalf("DeviceTable overwrote real nickname: ok=%v got=%+v", ok, got)
	}
	// 5. Single-packet 0x0E + inline TLV3 name (24B MfgData -> 28B AD + 3B Flags = 31B).
	mfgInline := EncodeBLEMfgAdvWithName("657C82DF9AAF", BLEFlagsHonorPC, DefaultPCBusinessData, "HonShare-PC", 7)
	if len(mfgInline) != 24 {
		t.Fatalf("EncodeBLEMfgAdvWithName(7) len=%d, want 24", len(mfgInline))
	}
	info3, ok := DecodeBLEAdv([]BLEMfg{{Company: BLECompanyHuawei, Data: mfgInline}}, nil)
	if !ok || !info3.IsShare || info3.Summary != "657C82DF9AAF" || info3.DeviceName != "HonShar" {
		t.Fatalf("inline TLV3 decode failed: ok=%v info=%+v", ok, info3)
	}
	// 6. 18B GATT 0xFE35 ServiceData with 0x0E + 1-byte name.
	gatt18 := EncodeBLEMfgAdvWithName("657C82DF9AAF", BLEFlagsHonorPC, DefaultPCBusinessData, "HonShare-PC", 1)
	if len(gatt18) != 18 {
		t.Fatalf("EncodeBLEMfgAdvWithName(1) len=%d, want 18", len(gatt18))
	}
	// 7. BLEPublish=true address is preserved over subsequent Subscribe-only packet,
	//    and CoAP + truncated BLE records merge cleanly via DeviceHash.
	tbl2 := NewDeviceTable(0)
	tbl2.Upsert(DeviceInfo{
		Summary: "123456789012345678", UDID: "FEDCBA98", Nickname: "ExampleUser的Mate 60 Pro",
		BtName: "ExampleUser的Mate 60 Pro", IP: "192.168.1.3", Port: 36137,
		DeviceHash: "1234567890ABCDEF1234567890ABCDEF12345678",
	})
	tbl2.Upsert(DeviceInfo{
		Summary: "1122334455AA", BLESummary: "1122334455AA", BLEPublish: true,
		Nickname: "ExampleUser的Mate 60...", BtName: "ExampleUser的Mate 60...",
		BLEAddr: "42:00:00:00:00:01", BLEAddrType: "random", IsHuawei: true,
		DeviceHash: "1234567890ABCDEF1234567890ABCDEF12345678", Transport: "ble",
	})
	// Later subscribe-only packet from different RPA must not overwrite publish BLEAddr.
	tbl2.Upsert(DeviceInfo{
		Summary: "1122334455AA", BLESummary: "1122334455AA", BLEPublish: false,
		Nickname: "1122334455AA", BtName: "1122334455AA",
		BLEAddr: "42:00:00:00:00:02", BLEAddrType: "random", IsHuawei: true, Transport: "ble",
	})
	devs := tbl2.List()
	if len(devs) != 1 {
		t.Fatalf("expected 1 merged device, got %d: %+v", len(devs), devs)
	}
	if devs[0].Nickname != "ExampleUser的Mate 60 Pro" || devs[0].BLEAddr != "42:00:00:00:00:01" || devs[0].Transport != "ble+lan" {
		t.Fatalf("unexpected merged device: %+v", devs[0])
	}
}

func TestHuaweiShareMultiStackAdv(t *testing.T) {
	// 1. Huawei Share 0x0E (flags 0x53F8) + 0x0F (TLV2 nickName + TLV3 btName)
	mfg := EncodeBLEMfgAdv("657C82DF9AAF", BLEFlagsHuaweiPCManager, DefaultPCBusinessData)
	wantMfg, _ := hex.DecodeString("0e53f801000101000106657c82df9aaf")
	if !bytes.Equal(mfg, wantMfg) {
		t.Fatalf("huawei 0x0E mismatch:\ngot  %x\nwant %x", mfg, wantMfg)
	}
	svc := EncodeBLESvcDataHuawei("HonShare", "HonShare-PC")
	if len(svc) > 27 {
		t.Fatalf("EncodeBLESvcDataHuawei len=%d > 27 (must fit 31B legacy ScanRsp)", len(svc))
	}
	sec := append([]byte{0x35, 0xFE}, svc...)
	info, ok := DecodeBLEAdv(
		[]BLEMfg{{Company: BLECompanyHuawei, Data: mfg}},
		[]BLESection{{Type: 0x16, Data: sec}},
	)
	if !ok {
		t.Fatal("DecodeBLEAdv failed for Huawei Share 0x0E/0x0F")
	}
	if !info.IsShare || !info.IsPublish || !info.IsHuawei || info.DeviceType != DevicePC {
		t.Fatalf("unexpected Huawei Share info: %+v", info)
	}
	if info.DeviceName != "HonShare-PC" {
		t.Fatalf("expected TLV3 btName 'HonShare-PC', got %q", info.DeviceName)
	}

	// 2. Long Unicode name truncation fits within 27-byte 0x0F payload budget.
	svcLong := EncodeBLESvcDataHuawei("这是一个很长的昵称测试ABCDE", "DESKTOP-SUPERLONGNAME12345")
	if len(svcLong) > 27 {
		t.Fatalf("long EncodeBLESvcDataHuawei len=%d > 27", len(svcLong))
	}

	// 3. Huawei Share 0x1E Secure Adv.
	fakePub := bytes.Repeat([]byte{0x30, 0x82, 0x01, 0x22}, 74)
	adv1e := EncodeBLESecure1E(fakePub)
	if len(adv1e) != 22 || adv1e[0] != BLEAdvTypeSecureMfg1E || adv1e[1] != 0xF4 {
		t.Fatalf("unexpected 0x1E adv: %x", adv1e)
	}
	info1e, ok := DecodeBLEAdv([]BLEMfg{{Company: BLECompanyHuawei, Data: adv1e}}, nil)
	if !ok || len(info1e.DeviceHash) != 20 {
		t.Fatalf("DecodeBLEAdv(0x1E) failed: ok=%v info=%+v", ok, info1e)
	}
}

func TestBLEAddressExpiresWhileCoAPContinues(t *testing.T) {
	table := NewDeviceTable(time.Minute)
	lan := DeviceInfo{UDID: "a", DeviceHash: "aa", Summary: "share", Nickname: "test", IP: "192.0.2.1"}
	table.Upsert(lan)
	table.Upsert(DeviceInfo{DeviceHash: "aa", BLESummary: "000000000001", Summary: "000000000001", Nickname: "test", BLEAddr: "AA:BB:CC:DD:EE:01", BLEPublish: true})
	device := table.devices[lan.TableKey()]
	if device.BLEAddr == "" {
		t.Fatal("not merged")
	}
	device.BLESeen = time.Now().Add(-2 * time.Minute)
	table.devices[lan.TableKey()] = device
	if !table.Upsert(lan) {
		t.Fatal("stale BLE route should cause a refresh")
	}
	d, ok := table.Get(lan.TableKey())
	if !ok || d.BLEAddr != "" || d.BLEPublish {
		t.Fatalf("stale route: %+v", d)
	}
}

func TestShareNameFields(t *testing.T) {
	for _, encode := range []func(string, string) []byte{EncodeBLESvcDataHuawei, EncodeBLEExtendedNames} {
		for _, nick := range []string{"", "MagicBook", "magicbook", " MagicBook "} {
			if got := encode(nick, "MagicBook"); !bytes.Equal(got, []byte("\x0f\x69MagicBook")) {
				t.Fatalf("unexpected duplicated name packet: %x", got)
			}
		}
		if got := encode("小林", "MagicBook"); !bytes.Equal(got, []byte("\x0f\x46小林\x69MagicBook")) {
			t.Fatalf("nickname and device TLVs: %x", got)
		}
	}
	for _, pair := range [][2]string{{"", "非常长的设备名字还有表情🙂"}, {"😃好长的中文昵称", "电脑设备名称很长很长"}, {"123456789012A", "123456789012B"}, {strings.Repeat("🙂", 20), "PC"}} {
		pkt := EncodeBLESvcDataHuawei(pair[0], pair[1])
		if len(pkt) > 27 {
			t.Fatal("legacy length", len(pkt))
		}
		names := map[byte]string{}
		parseCompactTLVs(pkt[1:], func(tag byte, value []byte) {
			if len(value) == 0 || !utf8.Valid(value) {
				t.Fatal("invalid truncated field")
			}
			names[tag] = string(value)
		})
		if names[3] == "" || names[3] == names[2] {
			t.Fatal("missing or duplicated device name", names)
		}
	}
}

func TestBLECannotRefreshExpiredLANRoute(t *testing.T) {
	table := NewDeviceTable(time.Minute)
	peer := DeviceInfo{Summary: "device", BLESummary: "device", DeviceHash: "aa", BLEAddr: "11:22:33:44:55:66"}
	lan := peer
	lan.IP, lan.DTCPPort, lan.DFilePort = "192.0.2.1", 1111, 2222
	table.Upsert(lan)
	old := table.devices[peer.TableKey()]
	old.LANSeen = time.Now().Add(-2 * time.Minute)
	table.devices[peer.TableKey()] = old
	table.Upsert(peer)
	got, ok := table.Get(peer.TableKey())
	if !ok || got.IP != "" || got.DTCPPort != 0 || got.DFilePort != 0 || got.BLEAddr != peer.BLEAddr {
		t.Fatal(got)
	}
	table.Upsert(lan)
	peer.DeviceHash = "bb"
	table.Upsert(peer)
	if got, _ := table.Get(peer.TableKey()); got.IP != "" {
		t.Fatal("conflicting hash inherited a LAN endpoint")
	}
}
