package proto

import (
	"bytes"
	"testing"
)

func TestVarint(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 300, 16383, 16384, 1 << 35} {
		b := AppendVarint(nil, v)
		got, n, err := ReadVarint(b)
		if err != nil || got != v || n != len(b) {
			t.Fatalf("varint %d: got %d n=%d err=%v bytes=%x", v, got, n, err, b)
		}
	}
	if _, _, err := ReadVarint([]byte{0x80, 0x80, 0x80}); err == nil {
		t.Fatal("expected truncation error")
	}
	if _, _, err := ReadVarint([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}); err == nil {
		t.Fatal("expected overlong error")
	}
}

func TestTLVRoundTrip(t *testing.T) {
	c := CheckAbility{
		Summary:     "00112233445566778899aabbccddeeff",
		Nickname:    "MyPC",
		BtName:      "MyPC-BT",
		ChannelType: ChannelWiFi | ChannelP2P,
		Err:         0,
		OSVersion:   "Windows 11",
		Extra:       []TLV{{Type: 0x20, Value: []byte{9, 8, 7}}},
	}
	b := c.Encode()
	// First record: type 0x00, varint length 32 -> single length byte 0x20.
	if b[0] != TLVDeviceID || b[1] != 32 {
		t.Fatalf("unexpected header %x", b[:4])
	}
	g, err := DecodeCheckAbility(b)
	if err != nil {
		t.Fatal(err)
	}
	if g.Summary != c.Summary || g.Nickname != c.Nickname || g.BtName != c.BtName ||
		g.ChannelType != c.ChannelType || g.OSVersion != c.OSVersion || len(g.Extra) != 1 {
		t.Fatalf("round trip mismatch: %+v", g)
	}
	// Multi-byte varint length (140 bytes -> 2-byte varint).
	long := CheckAbility{Summary: "s", ChannelType: ChannelWiFi, Nickname: string(bytes.Repeat([]byte("a"), 140))}
	b2 := long.Encode()
	recs, err := DecodeTLV(b2)
	if err != nil || len(recs) == 0 {
		t.Fatalf("long decode: %v", err)
	}
	g2, err := DecodeCheckAbility(b2)
	if err != nil || g2.Nickname != long.Nickname {
		t.Fatalf("long mismatch: %v len=%d", err, len(g2.Nickname))
	}
	// Corruption: truncated value.
	if _, err := DecodeTLV([]byte{TLVDeviceID, 40, 1, 2, 3}); err == nil {
		t.Fatal("expected length error")
	}
	// Mandatory fields missing (no FlagWord / ChannelType).
	mini := EncodeTLVString(nil, TLVDeviceID, "x")
	if _, err := DecodeCheckAbility(mini); err == nil {
		t.Fatal("expected mandatory-field error")
	}
}

func TestAdvTLV(t *testing.T) {
	var b []byte
	var err error
	b, err = EncodeAdvTLV(b, TLVDeviceID, []byte("0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	b, err = EncodeAdvTLV(b, TLVNickname, []byte("PC"))
	if err != nil {
		t.Fatal(err)
	}
	b, err = EncodeAdvTLV(b, TLVChannelType, []byte{0x03})
	if err != nil {
		t.Fatal(err)
	}
	// header byte for type 0, len 16 = 0x10
	if b[0] != 0x10 {
		t.Fatalf("bad adv header %x", b[0])
	}
	recs, err := DecodeAdvTLV(b)
	if err != nil || len(recs) != 3 {
		t.Fatalf("decode: %v %d", err, len(recs))
	}
	if recs[0].Type != TLVDeviceID || string(recs[0].Value) != "0123456789abcdef" || string(recs[1].Value) != "PC" {
		t.Fatalf("bad recs %+v", recs)
	}
	if _, err := EncodeAdvTLV(nil, TLVNickname, make([]byte, 32)); err == nil {
		t.Fatal("expected length rejection")
	}
	if _, err := DecodeAdvTLV([]byte{0x25, 1, 2}); err == nil {
		t.Fatal("expected truncated error")
	}
}
