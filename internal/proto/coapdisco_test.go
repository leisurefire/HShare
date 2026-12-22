package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

// Anonymized share_discover payload (ASCII hex of the 42-byte record, from
// frame 46, PC -> 255.255.255.255:5700).
const capturedShareHex = "7F19530059617001007101007205484F4E4F5273067E91A9A914DD4445534B544F502D4558414D504C45"

func TestParseShareDiscoverCaptured(t *testing.T) {
	sd, err := ParseShareDiscover([]byte(capturedShareHex))
	if err != nil {
		t.Fatal(err)
	}
	if sd.Name != "DESKTOP-EXAMPLE" {
		t.Fatalf("name=%q", sd.Name)
	}
	if sd.Tag != "HONOR" || len(sd.Token) != 6 || sd.Token[0] != 0x7e {
		t.Fatalf("tag=%q token=%x", sd.Tag, sd.Token)
	}
	// Re-encode binary and wire forms must return the exact captured bytes.
	if got := strings.ToUpper(string(sd.EncodeWire())); got != capturedShareHex {
		t.Fatalf("wire mismatch:\n%s\n%s", got, capturedShareHex)
	}
	if b, _ := ParseShareDiscover(sd.Encode()); b.Name != "DESKTOP-EXAMPLE" {
		t.Fatalf("binary form round-trip failed")
	}
}

func TestShareDiscoverBuild(t *testing.T) {
	sd := BuildShareDiscover("MYPC")
	if sd.Name != "MYPC" || sd.Tag != "HONOR" {
		t.Fatalf("%+v", sd)
	}
	wire := sd.EncodeWire()
	sd2, err := ParseShareDiscover(wire)
	if err != nil || sd2.Name != "MYPC" {
		t.Fatalf("round trip: %v %+v", err, sd2)
	}
	if len(sd.Encode()) != 31 {
		t.Fatalf("binary len=%d", len(sd.Encode()))
	}
}

func TestDiscoverPayloadParseCaptured(t *testing.T) {
	pc := `{"capabilityBitmap":[50331712],"coapUri":"coap://192.168.1.10/device_discover","deviceHash":"0EA37C243F60974B","deviceId":"{\n\"UDID\": \"0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF\"\n}","devicename":"DESKTOP-EXAMPLE","hicomversion":"2.1.0.0","mode":1,"serviceData":"gId:52,nId:0EA37C243F60974B,nType:0C,cScore:0,nScore:14,EID:0,ENID:,ENSC:0,ENTY:,unLock:true,account:BFDE17,coapType:1,port:58339,ipHash:805EBF20,appActive:false,sleepModeInterval:0,isCloudConn:true,coapRandom:16703,","type":12,"wlanIp":"192.168.1.10"}`
	var p DiscoverPayload
	if err := json.Unmarshal([]byte(pc), &p); err != nil {
		t.Fatal(err)
	}
	if p.DevicePort() != 58339 || p.DeviceName != "DESKTOP-EXAMPLE" || p.Type != PCType {
		t.Fatalf("parsed: %+v port=%d", p, p.DevicePort())
	}
	udid := ParseUDID(p.DeviceID)
	if udid != "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF" {
		t.Fatalf("udid=%q", udid)
	}
	d := p.ToDeviceInfo("192.168.1.10")
	if d.Summary != "0EA37C243F60974B" || d.Port != 58339 || d.Capability != 50331712 || d.UDID != udid {
		t.Fatalf("info: %+v", d)
	}
	// Phone payload.
	phone := `{"deviceId":"{\"UDID\":\"FEDCBA9876543210FEDCBA9876543210FEDCBA9876543210FEDCBA9876543210\"}","devicename":"ExampleUser的Mate 60 Pro","type":14,"mode":1,"deviceHash":"123456789012345678","serviceData":"port:45761,","extendServiceData":"nbVer:9,OH:1,abl:31,rssi:-50","wlanIp":"192.168.1.3","capabilityBitmap":[192],"bType":0,"bData":"","seqNo":12843}`
	var pp DiscoverPayload
	if err := json.Unmarshal([]byte(phone), &pp); err != nil {
		t.Fatal(err)
	}
	if pp.DevicePort() != 45761 || pp.Type != PhoneType || pp.DeviceName != "ExampleUser的Mate 60 Pro" || pp.CapabilityBitmap[0] != 192 {
		t.Fatalf("phone: %+v", pp)
	}
	pd := pp.ToDeviceInfo("192.168.1.3")
	if pd.DeviceType != DevicePhone || pd.Summary != "123456789012345678" || pd.Port != 45761 {
		t.Fatalf("phone info: %+v", pd)
	}
}

func TestBuildPCPayload(t *testing.T) {
	p := NewPCPayload("MYPC", "AABB", "192.168.1.50", "12345", 0)
	if p.Type != PCType || p.CoAPUri != "coap://192.168.1.50/device_discover" || p.DevicePort() != 12345 {
		t.Fatalf("%+v", p)
	}
	if p.DeviceHash != BuildDeviceHash("AABB") || len(p.DeviceHash) != 16 {
		t.Fatalf("hash=%q", p.DeviceHash)
	}
	if !strings.Contains(p.ServiceData, "port:12345") || !strings.Contains(p.ServiceData, "nId:"+p.DeviceHash) {
		t.Fatalf("serviceData=%q", p.ServiceData)
	}
	// Deterministic.
	if NewPCPayload("MYPC", "AABB", "192.168.1.50", "12345", 0).DeviceHash != p.DeviceHash {
		t.Fatal("non-deterministic hash")
	}
}
