// Package coap implements the minimal CoAP (RFC 7252) subset used by the
// HONOR Share discovery layer, as observed in the capture of a HONOR PC
// (HNOfficeCenter) talking to a HONOR Mate 60 Pro on the local WLAN:
//
//	UDP 5684: NON POST device_discover with a JSON payload (periodic, ~1s)
//	UDP 5700: NON GET  share_discover with a 42-byte binary payload
//	UDP 5684: responses (NON ACK) e.g. 0x44 "4.04 Not Found"
//
// The CoAP header is 4 bytes (ver/type/tkl, code, message-id) followed by an
// optional token, options (delta/length encoded, Uri-Path option 11), and an
// 0xFF payload marker. Options observed: Uri-Path (11) = "device_discover" /
// "share_discover"; the PC also sends the full URI as a literal Uri-Path.
package coap

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Message types.
const (
	TypeCON = 0
	TypeNON = 1
	TypeACK = 2
	TypeRST = 3
)

// Codes (class.detail packed as 3+5 bits).
const (
	CodeEmpty            = 0x00
	CodeGET              = 0x01
	CodePOST             = 0x02
	CodePUT              = 0x03
	CodeDELETE           = 0x04
	CodeCreated          = 0x41 // 2.01
	CodeChanged          = 0x42 // 2.02
	CodeContent          = 0x45 // 2.05
	CodeBadRequest       = 0x80 // 4.00
	CodeNotFound         = 0x84 // 4.04
	CodeMethodNotAllowed = 0x85 // 4.05
)

// Option numbers used.
const (
	OptUriPath       = 11
	OptContentFormat = 12
	OptUriQuery      = 15
)

// Option is one CoAP option.
type Option struct {
	Num   uint16
	Value []byte
}

// Message is a decoded CoAP message.
type Message struct {
	Version uint8
	Type    uint8
	Code    uint8
	MID     uint16
	Token   []byte
	Options []Option
	Payload []byte
}

// NewNON creates a non-confirmable message with a new MID.
func NewNON(code uint8, mid uint16) *Message {
	return &Message{Version: 1, Type: TypeNON, Code: code, MID: mid}
}

// NewACK creates a response/acknowledgement message.
func NewACK(code uint8, mid uint16) *Message {
	return &Message{Version: 1, Type: TypeACK, Code: code, MID: mid}
}

// AddOption appends an option (options must be added in ascending number
// order for encoding; Encode sorts them).
func (m *Message) AddOption(num uint16, val []byte) *Message {
	m.Options = append(m.Options, Option{Num: num, Value: val})
	return m
}

// AddStringOption adds a string-valued option.
func (m *Message) AddStringOption(num uint16, s string) *Message {
	return m.AddOption(num, []byte(s))
}

// UriPaths returns all Uri-Path option values in order.
func (m *Message) UriPaths() []string {
	var out []string
	for _, o := range m.Options {
		if o.Num == OptUriPath {
			out = append(out, string(o.Value))
		}
	}
	return out
}

// Encode serialises the message.
func (m *Message) Encode() []byte {
	ver := m.Version
	if ver == 0 {
		ver = 1
	}
	tkl := len(m.Token)
	if tkl > 8 {
		tkl = 8
	}
	out := make([]byte, 4, 4+tkl+len(m.Payload)+16)
	out[0] = ver<<6 | (m.Type&3)<<4 | uint8(tkl)
	out[1] = m.Code
	binary.BigEndian.PutUint16(out[2:4], m.MID)
	out = append(out, m.Token[:tkl]...)
	// stable sort options by number
	opts := append([]Option(nil), m.Options...)
	for i := 1; i < len(opts); i++ {
		for j := i; j > 0 && opts[j].Num < opts[j-1].Num; j-- {
			opts[j], opts[j-1] = opts[j-1], opts[j]
		}
	}
	var prev uint16
	for _, o := range opts {
		delta := int(o.Num) - int(prev)
		prev = o.Num
		out = appendOptionHeader(out, delta, len(o.Value))
		out = append(out, o.Value...)
	}
	if len(m.Payload) > 0 {
		out = append(out, 0xFF)
		out = append(out, m.Payload...)
	}
	return out
}

func appendOptionHeader(b []byte, delta, length int) []byte {
	encode := func(v int) (nibble byte, ext []byte) {
		switch {
		case v < 13:
			return byte(v), nil
		case v < 269:
			return 13, []byte{byte(v - 13)}
		default:
			var e [2]byte
			binary.BigEndian.PutUint16(e[:], uint16(v-269))
			return 14, e[:]
		}
	}
	dn, de := encode(delta)
	ln, le := encode(length)
	b = append(b, dn<<4|ln)
	b = append(b, de...)
	b = append(b, le...)
	return b
}

// Decode parses a CoAP message.
func Decode(b []byte) (*Message, error) {
	if len(b) < 4 {
		return nil, errors.New("coap: short message")
	}
	m := &Message{
		Version: b[0] >> 6,
		Type:    (b[0] >> 4) & 3,
		Code:    b[1],
		MID:     binary.BigEndian.Uint16(b[2:4]),
	}
	tkl := int(b[0] & 0x0f)
	off := 4
	if tkl > 8 || off+tkl > len(b) {
		return nil, errors.New("coap: bad token length")
	}
	m.Token = append([]byte(nil), b[off:off+tkl]...)
	off += tkl
	var num uint16
	for off < len(b) && b[off] != 0xFF {
		delta := int(b[off] >> 4)
		length := int(b[off] & 0x0f)
		off++
		if delta == 13 {
			if off >= len(b) {
				return nil, errors.New("coap: truncated delta")
			}
			delta = int(b[off]) + 13
			off++
		} else if delta == 14 {
			if off+2 > len(b) {
				return nil, errors.New("coap: truncated delta")
			}
			delta = int(binary.BigEndian.Uint16(b[off:])) + 269
			off += 2
		} else if delta == 15 {
			return nil, errors.New("coap: invalid delta 15")
		}
		if length == 13 {
			if off >= len(b) {
				return nil, errors.New("coap: truncated length")
			}
			length = int(b[off]) + 13
			off++
		} else if length == 14 {
			if off+2 > len(b) {
				return nil, errors.New("coap: truncated length")
			}
			length = int(binary.BigEndian.Uint16(b[off:])) + 269
			off += 2
		} else if length == 15 {
			return nil, errors.New("coap: invalid length 15")
		}
		if off+length > len(b) {
			return nil, errors.New("coap: truncated option value")
		}
		num += uint16(delta)
		m.Options = append(m.Options, Option{Num: num, Value: append([]byte(nil), b[off:off+length]...)})
		off += length
	}
	if off < len(b) && b[off] == 0xFF {
		m.Payload = append([]byte(nil), b[off+1:]...)
	}
	return m, nil
}

// CodeString renders "c.dd Name" for logs.
func CodeString(c uint8) string {
	class := c >> 5
	detail := c & 0x1f
	switch c {
	case CodeEmpty:
		return "0.00 Empty"
	case CodeGET:
		return "0.01 GET"
	case CodePOST:
		return "0.02 POST"
	case CodePUT:
		return "0.03 PUT"
	case CodeDELETE:
		return "0.04 DELETE"
	case CodeCreated:
		return "2.01 Created"
	case CodeChanged:
		return "2.02 Changed"
	case CodeContent:
		return "2.05 Content"
	case CodeBadRequest:
		return "4.00 Bad Request"
	case CodeNotFound:
		return "4.04 Not Found"
	case CodeMethodNotAllowed:
		return "4.05 Method Not Allowed"
	}
	return fmt.Sprintf("%d.%02d", class, detail)
}
