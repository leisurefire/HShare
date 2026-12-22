package coap

import (
	"encoding/hex"
	"testing"
)

// Anonymized capture vectors from wlan_live_00001_20261219194414.pcapng
// (HNOfficeCenter 192.168.1.10 <-> Mate 60 Pro 192.168.1.3).
const (
	// frame 6: phone -> PC, NON POST, Uri-Path "device_discover"
	vecPhoneDiscover = "500231f53c3139322e3136382e312e31308d026465766963655f646973636f766572ff" // truncated prefix (header+opts+FF)
	// frame 46: PC -> broadcast:5700, NON GET, Uri-Path "share_discover"
	vecShareDiscover = "50013f58bd0173686172655f646973636f766572ff374631393533303035393631373030313030373130313030373230353438344634453446353237333036374539314139413931344444343434353533344235343446353032443435353834313444353034433435"
	// frame 2432: PC -> broadcast:5684, NON POST, Uri-Path "device_discover"
	vecPCDiscover = "5002745cbd026465766963655f646973636f766572ff7b226361706162696c6974794269746d6170223a5b35303333313731325d2c22636f6170557269223a22636f61703a2f2f3139322e3136382e312e31302f6465766963655f646973636f766572222c2264657669636548617368223a2230454133374332343346363039373442222c226465766963654964223a227b5c6e5c22554449445c223a205c22303132333435363738394142434445463031323334353637383941424344454630313233343536373839414243444546303132333435363738394142434445465c225c6e7d222c226465766963656e616d65223a224445534b544f502d4558414d504c45222c226869636f6d76657273696f6e223a22322e312e302e30222c226d6f6465223a312c227365727669636544617461223a226749643a35322c6e49643a35323234343344374145334234374234412c6e547970653a30432c6353636f72653a302c6e53636f72653a31342c4549443a302c454e49443a2c454e53433a302c454e54593a2c756e4c6f636b3a747275652c6163636f756e743a4246444531372c636f6170547970653a312c706f72743a35383333392c6970486173683a38303545424632302c6170704163746976653a66616c73652c736c6565704d6f6465496e74657276616c3a302c6973436c6f7564436f6e6e3a747275652c636f617052616e646f6d3a31363730332c222c2274797065223a31322c22776c616e4970223a223139322e3136382e312e3130227d00"
	// frame 8: phone -> PC:52478, NON 4.04 Not Found, MID 0x1df7
	vecNotFound = "50841df7ff4e6f7420466f756e64"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeCapturedShareDiscover(t *testing.T) {
	m, err := Decode(mustHex(t, vecShareDiscover))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != 1 || m.Type != TypeNON || m.Code != CodeGET {
		t.Fatalf("header: %+v", m)
	}
	if got := m.UriPaths(); len(got) != 1 || got[0] != "share_discover" {
		t.Fatalf("uri: %v", got)
	}
	if len(m.Payload) != 84 || m.Payload[0] != '7' || m.Payload[1] != 'F' {
		t.Fatalf("payload len=%d head=%q", len(m.Payload), m.Payload[:min(8, len(m.Payload))])
	}
	// Round-trip encode must be byte-identical for a decoded message.
	if string(m.Encode()) != string(mustHex(t, vecShareDiscover)) {
		t.Fatalf("re-encode mismatch:\n%x\n%x", m.Encode(), mustHex(t, vecShareDiscover))
	}
}

func TestDecodeCapturedPCDeviceDiscover(t *testing.T) {
	b := mustHex(t, vecPCDiscover)
	m, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeNON || m.Code != CodePOST || m.MID != 0x745c {
		t.Fatalf("header: %+v", m)
	}
	if got := m.UriPaths(); len(got) != 1 || got[0] != "device_discover" {
		t.Fatalf("uri: %v", got)
	}
	// payload ends with a trailing NUL byte in the capture
	if len(m.Payload) == 0 || m.Payload[0] != '{' {
		t.Fatalf("payload head: %q", m.Payload[:min(8, len(m.Payload))])
	}
	if string(m.Encode()) != string(b) {
		t.Fatalf("re-encode mismatch")
	}
}

func TestDecodeNotFound(t *testing.T) {
	m, err := Decode(mustHex(t, vecNotFound))
	if err != nil {
		t.Fatal(err)
	}
	if m.Code != CodeNotFound || m.Type != TypeNON || string(m.Payload) != "Not Found" {
		t.Fatalf("got %+v payload=%q", m, m.Payload)
	}
}

func TestDecodePhoneDiscoverPrefix(t *testing.T) {
	// Prefix only (options + FF marker); payload is truncated so we just
	// verify the option decoding of the phone's frame.
	b := mustHex(t, vecPhoneDiscover)
	m, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.MID != 0x31f5 || m.Code != CodePOST {
		t.Fatalf("header %+v", m)
	}
	// phone puts its IP as Uri-Host (option 3) then Uri-Path (11).
	p := m.UriPaths()
	if len(p) != 1 || p[0] != "device_discover" {
		t.Fatalf("paths: %q", p)
	}
	if len(m.Options) < 2 || m.Options[0].Num != 3 || string(m.Options[0].Value) != "192.168.1.10" {
		t.Fatalf("options: %+v", m.Options)
	}
}
