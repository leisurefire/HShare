package proto

import (
	"errors"
	"fmt"
)

// TLV codec for HONOR/Huawei Share checkability and capability records.
//
// Record layout (little-endian):
//
//	[type: u8][len: unsigned LEB128 varint][value: len bytes]
//
// Unknown types are skipped safely; lengths are validated against remaining bytes.
//
// Field type numbers:
//
//	0x00 deviceId
//	0x01 accountId
//	0x02 nickname
//	0x03 btName
//	0x04 reserved / flags
//	0x05 channelType (peer ability bitset)
//	0x06 flag word (mandatory-field bitmask)
//	0x07 osVersion

// TLV field type identifiers.
const (
	TLVDeviceID    byte = 0x00
	TLVAccountID   byte = 0x01
	TLVNickname    byte = 0x02
	TLVBtName      byte = 0x03
	TLVFlags       byte = 0x04
	TLVChannelType byte = 0x05
	TLVFlagWord    byte = 0x06
	TLVOSVersion   byte = 0x07
)

// MaxTLVValue guards against absurd allocations from hostile input.
const MaxTLVValue = 16 * 1024

// AppendVarint appends v as an unsigned LEB128 varint.
func AppendVarint(b []byte, v uint64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			c |= 0x80
		}
		b = append(b, c)
		if v == 0 {
			return b
		}
	}
}

// ReadVarint decodes an unsigned LEB128 varint from b, returning the value and
// the number of bytes consumed. Mirrors the vendor reader: at most 7 bits per
// byte, MSB = continuation, stops on the first byte with MSB clear.
func ReadVarint(b []byte) (uint64, int, error) {
	var v uint64
	var shift uint
	for i := 0; i < len(b) && i < 10; i++ {
		c := b[i]
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, errors.New("tlv: truncated or overlong varint")
}

// TLV is one type/length/value record.
type TLV struct {
	Type  byte
	Value []byte
}

// EncodeTLV appends one record.
func EncodeTLV(dst []byte, typ byte, value []byte) []byte {
	dst = append(dst, typ)
	dst = AppendVarint(dst, uint64(len(value)))
	return append(dst, value...)
}

// EncodeTLVString appends a string record.
func EncodeTLVString(dst []byte, typ byte, s string) []byte {
	return EncodeTLV(dst, typ, []byte(s))
}

// EncodeTLVUint appends an unsigned integer record in minimal little-endian
// width (1..8 bytes).
func EncodeTLVUint(dst []byte, typ byte, v uint64) []byte {
	var tmp [8]byte
	n := 0
	for {
		tmp[n] = byte(v)
		n++
		v >>= 8
		if v == 0 {
			break
		}
	}
	return EncodeTLV(dst, typ, tmp[:n])
}

// DecodeTLV parses all records in b. Unknown types are preserved (callers may
// skip them). It errors on a truncated header, an overlong varint, or a value
// that runs past the buffer.
func DecodeTLV(b []byte) ([]TLV, error) {
	var out []TLV
	for off := 0; off < len(b); {
		typ := b[off]
		off++
		n, used, err := ReadVarint(b[off:])
		if err != nil {
			return nil, fmt.Errorf("tlv: field 0x%02x: %w", typ, err)
		}
		off += used
		if n > MaxTLVValue || n > uint64(len(b)-off) {
			return nil, fmt.Errorf("tlv: error length[%d], offset[%d]", n, off)
		}
		out = append(out, TLV{Type: typ, Value: append([]byte(nil), b[off:off+int(n)]...)})
		off += int(n)
	}
	return out, nil
}

// TLVMap indexes decoded records by type; first occurrence wins.
func TLVMap(recs []TLV) map[byte][]byte {
	m := make(map[byte][]byte, len(recs))
	for _, r := range recs {
		if _, ok := m[r.Type]; !ok {
			m[r.Type] = r.Value
		}
	}
	return m
}

// TLVUint decodes a minimal little-endian unsigned integer record.
// It returns 0, false if the record is empty or longer than 8 bytes.
func TLVUint(v []byte) (uint64, bool) {
	if len(v) == 0 || len(v) > 8 {
		return 0, false
	}
	var out uint64
	for i := len(v) - 1; i >= 0; i-- {
		out = out<<8 | uint64(v[i])
	}
	return out, true
}

// ---------------------------------------------------------------------------
// CheckAbility message (CCMP CMD_DATA_CHANNEL_NEGOTIATION_REQ/RESP)
// ---------------------------------------------------------------------------

// CheckAbility is the decoded checkability TLV message exchanged by the
// channel-manager state machine right after the encrypted control channel is
// established.
type CheckAbility struct {
	Summary      string // 16-byte device summary (hex string in vendor JSON)
	Nickname     string
	BtName       string
	ChannelType  uint32 // CHANNEL_WIFI / CHANNEL_P2P / CHANNEL_BLE bitmask
	Err          uint32 // response result, 0 = ok
	OSVersion    string
	PopupTimeout uint32
	Extra        []TLV // unknown records preserved for forward compatibility
}

// Channel capability bits.
const (
	ChannelWiFi uint32 = 1 << 0
	ChannelP2P  uint32 = 1 << 1
	ChannelBLE  uint32 = 1 << 2
)

// ---------------------------------------------------------------------------
// Compact BLE advertisement business-data TLV
// ---------------------------------------------------------------------------

// EncodeAdvTLV encodes one advertisement TLV record in compact BLE form:
//
//	byte0: type in bits 7..5 (3 bits), length in bits 4..0 (5 bits, <= 31)
//	bytes 1..len: value
//
// Types match the standard discovery field IDs (0 deviceId .. 7 deviceHash).
func EncodeAdvTLV(dst []byte, typ byte, value []byte) ([]byte, error) {
	if typ > 7 {
		return nil, fmt.Errorf("adv tlv: type %d out of range", typ)
	}
	if len(value) > 31 {
		return nil, fmt.Errorf("adv tlv: value too long (%d > 31)", len(value))
	}
	dst = append(dst, typ<<5|byte(len(value)))
	return append(dst, value...), nil
}

// DecodeAdvTLV parses compact advertisement TLV records. A zero type byte
// terminates the list (the vendor loop treats a zero header byte as end).
func DecodeAdvTLV(b []byte) ([]TLV, error) {
	var out []TLV
	for off := 0; off < len(b); {
		h := b[off]
		off++
		if h == 0 {
			break
		}
		typ := h >> 5
		n := int(h & 0x1f)
		if n > len(b)-off {
			return nil, fmt.Errorf("adv tlv: truncated value for type %d", typ)
		}
		out = append(out, TLV{Type: typ, Value: append([]byte(nil), b[off:off+n]...)})
		off += n
	}
	return out, nil
}

// Encode serialises c as TLV records using the observed field ids.
func (c CheckAbility) Encode() []byte {
	var b []byte
	if c.Summary != "" {
		b = EncodeTLVString(b, TLVDeviceID, c.Summary)
	}
	b = EncodeTLVString(b, TLVNickname, c.Nickname)
	b = EncodeTLVString(b, TLVBtName, c.BtName)
	b = EncodeTLVUint(b, TLVChannelType, uint64(c.ChannelType))
	flags := uint64(c.Err) & 0xffff
	b = EncodeTLVUint(b, TLVFlagWord, flags)
	if c.OSVersion != "" {
		b = EncodeTLVString(b, TLVOSVersion, c.OSVersion)
	}
	for _, e := range c.Extra {
		b = EncodeTLV(b, e.Type, e.Value)
	}
	return b
}

// DecodeCheckAbility parses a checkability TLV payload.
func DecodeCheckAbility(b []byte) (CheckAbility, error) {
	var c CheckAbility
	recs, err := DecodeTLV(b)
	if err != nil {
		return c, err
	}
	var dn, ct, dt bool
	for _, r := range recs {
		switch r.Type {
		case TLVDeviceID:
			c.Summary = string(r.Value)
			dn = true
		case TLVNickname:
			c.Nickname = string(r.Value)
		case TLVBtName:
			c.BtName = string(r.Value)
		case TLVChannelType:
			if v, ok := TLVUint(r.Value); ok {
				c.ChannelType = uint32(v)
				ct = true
			}
		case TLVFlagWord:
			if v, ok := TLVUint(r.Value); ok {
				c.Err = uint32(v & 0xffff)
				dt = true
			}
		case TLVOSVersion:
			c.OSVersion = string(r.Value)
		default:
			c.Extra = append(c.Extra, r)
		}
	}
	// Mirrors the vendor's "Missing mandatory fields: dn=%d, ct=%d, dt=%d"
	// check (device id, channel type, flag word).
	if !dn || !ct || !dt {
		return c, fmt.Errorf("tlv: missing mandatory fields: dn=%v ct=%v dt=%v", dn, ct, dt)
	}
	return c, nil
}
