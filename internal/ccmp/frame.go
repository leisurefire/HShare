// Package ccmp implements the HONOR/Huawei Share CCMP wire framing,
// hybrid RSA-OAEP + AES-CFB encryption, handshake state machine, ResourceCommand
// (module 4), and WifiP2pCommand (module 33) protocols.
package ccmp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	FrameSyncByte byte = 0x7F

	// Encryption flags in CCMP EncHeader.
	EncPlain   uint32 = 0 // 80 80
	EncCFB     uint32 = 1 // 81 8a 81 88 <8B salt> (HMAC-SHA256(RootKey, salt) -> AES-128-CFB)
	EncSession uint32 = 2 // 82 92 81 90 <16B IV>  (HMAC-SHA256(IV[0:8], aesKey) -> AES-256-CFB)

	// CCMP module IDs.
	ModControl  uint32 = 0  // ChannelManagerProtocol handshake + BT MAC
	ModResource uint32 = 4  // ResourceManager (negotiation + socket create + keepalive)
	ModWifiP2p  uint32 = 33 // 0x21 WifiP2pCommand (GC info, PC summary, disconnect)
)

var (
	ErrIncomplete = errors.New("ccmp: incomplete frame")
	ErrBadSync    = errors.New("ccmp: missing 0x7f sync byte")
	ErrBadCRC     = errors.New("ccmp: crc16 mismatch")
	ErrBadVarint  = errors.New("ccmp: malformed EA varint")
)

// EncodeEA encodes an unsigned integer using 7-bit-per-byte LSB-first
// EA encoding where MSB=1 marks the LAST byte.
func EncodeEA(v uint32) []byte {
	if v == 0 {
		return []byte{0x80}
	}
	var out [5]byte
	n := 0
	for {
		b := byte(v & 0x7F)
		v >>= 7
		if v == 0 {
			out[n] = b | 0x80
			n++
			return append([]byte(nil), out[:n]...)
		}
		out[n] = b
		n++
	}
}

// DecodeEA decodes one EA varint from b. Returns (value, bytesRead, err).
func DecodeEA(b []byte) (uint32, int, error) {
	if len(b) == 0 {
		return 0, 0, ErrIncomplete
	}
	var v uint32
	for i := 0; i < len(b) && i < 5; i++ {
		c := b[i]
		v |= uint32(c&0x7F) << (7 * i)
		if c&0x80 != 0 {
			return v, i + 1, nil
		}
	}
	if len(b) < 5 {
		return 0, 0, ErrIncomplete
	}
	return 0, 0, ErrBadVarint
}

// EncodeEATLV appends EA(tag) || EA(len(val)) || val.
func EncodeEATLV(tag uint32, val []byte) []byte {
	tb := EncodeEA(tag)
	lb := EncodeEA(uint32(len(val)))
	out := make([]byte, 0, len(tb)+len(lb)+len(val))
	out = append(out, tb...)
	out = append(out, lb...)
	out = append(out, val...)
	return out
}

// EATLV is a single decoded EA-TLV entry.
type EATLV struct {
	Tag   uint32
	Value []byte
}

// DecodeEATLVs parses a sequence of EA-TLVs from b.
func DecodeEATLVs(b []byte) ([]EATLV, error) {
	var out []EATLV
	off := 0
	for off < len(b) {
		tag, n, err := DecodeEA(b[off:])
		if err != nil {
			return out, err
		}
		off += n
		l, n, err := DecodeEA(b[off:])
		if err != nil {
			return out, err
		}
		off += n
		if off+int(l) > len(b) {
			return out, ErrIncomplete
		}
		val := make([]byte, l)
		copy(val, b[off:off+int(l)])
		off += int(l)
		out = append(out, EATLV{Tag: tag, Value: val})
	}
	return out, nil
}

// CRC16IBM computes reflected CRC-16/IBM (poly 0xA001, init 0x0000, xorout 0x0000).
func CRC16IBM(b []byte) uint16 {
	var crc uint16
	for _, x := range b {
		crc ^= uint16(x)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// RawFrame represents a parsed CCMP wire frame before payload decryption.
type RawFrame struct {
	Module  uint32
	EncFlag uint32
	EncMeta []byte // inner bytes of EncHeader TLV (empty for flag=0)
	Payload []byte
}

// PackFrame builds a complete CCMP wire frame with sync byte and CRC-16/IBM-LE.
// encHdr must be a valid encoded EncHeader TLV (e.g. [0x80, 0x80] for plaintext).
func PackFrame(mod uint32, encHdr []byte, payload []byte) []byte {
	modB := EncodeEA(mod)
	lenB := EncodeEA(uint32(len(payload)))
	bodyLen := 1 + len(modB) + len(encHdr) + len(lenB) + len(payload)
	out := make([]byte, 0, bodyLen+2)
	out = append(out, FrameSyncByte)
	out = append(out, modB...)
	out = append(out, encHdr...)
	out = append(out, lenB...)
	out = append(out, payload...)
	crc := CRC16IBM(out)
	out = append(out, byte(crc&0xFF), byte(crc>>8))
	return out
}

// UnpackFrame decodes one CCMP wire frame from the start of b.
// Returns (frame, totalConsumed, err). If b does not yet hold a full frame,
// returns ErrIncomplete.
func UnpackFrame(b []byte) (*RawFrame, int, error) {
	if len(b) == 0 {
		return nil, 0, ErrIncomplete
	}
	if b[0] != FrameSyncByte {
		return nil, 0, ErrBadSync
	}
	off := 1
	mod, n, err := DecodeEA(b[off:])
	if err != nil {
		return nil, 0, err
	}
	off += n

	encFlag, n, err := DecodeEA(b[off:])
	if err != nil {
		return nil, 0, err
	}
	off += n

	encLen, n, err := DecodeEA(b[off:])
	if err != nil {
		return nil, 0, err
	}
	off += n
	if encLen > 4096 {
		return nil, 0, fmt.Errorf("ccmp: implausible encLen %d", encLen)
	}
	if off+int(encLen) > len(b) {
		return nil, 0, ErrIncomplete
	}
	encMeta := append([]byte(nil), b[off:off+int(encLen)]...)
	off += int(encLen)

	payLen, n, err := DecodeEA(b[off:])
	if err != nil {
		return nil, 0, err
	}
	off += n
	if payLen > 1<<20 {
		return nil, 0, fmt.Errorf("ccmp: implausible payloadLen %d", payLen)
	}
	if off+int(payLen)+2 > len(b) {
		return nil, 0, ErrIncomplete
	}
	payload := append([]byte(nil), b[off:off+int(payLen)]...)
	bodyEnd := off + int(payLen)
	wantCRC := binary.LittleEndian.Uint16(b[bodyEnd : bodyEnd+2])
	gotCRC := CRC16IBM(b[:bodyEnd])
	if gotCRC != wantCRC {
		return nil, 0, fmt.Errorf("%w: got 0x%04x want 0x%04x", ErrBadCRC, gotCRC, wantCRC)
	}
	return &RawFrame{
		Module:  mod,
		EncFlag: encFlag,
		EncMeta: encMeta,
		Payload: payload,
	}, bodyEnd + 2, nil
}

// FrameReader reads CCMP frames sequentially from an arbitrary byte stream
// (TCP connection or chunked BLE GATT notifications/writes).
type FrameReader struct {
	r   io.Reader
	buf []byte
}

// NewFrameReader wraps r.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: r}
}

// ReadFrame blocks until one valid CCMP frame is assembled or r returns an error.
func (fr *FrameReader) ReadFrame() (*RawFrame, error) {
	tmp := make([]byte, 4096)
	for {
		// Discard any leading non-0x7F bytes.
		for len(fr.buf) > 0 && fr.buf[0] != FrameSyncByte {
			fr.buf = fr.buf[1:]
		}
		if len(fr.buf) > 0 {
			f, consumed, err := UnpackFrame(fr.buf)
			if err == nil {
				fr.buf = append(fr.buf[:0], fr.buf[consumed:]...)
				return f, nil
			}
			if !errors.Is(err, ErrIncomplete) {
				// Resync past bad 0x7F byte.
				fr.buf = fr.buf[1:]
				continue
			}
		}
		n, err := fr.r.Read(tmp)
		if n > 0 {
			fr.buf = append(fr.buf, tmp[:n]...)
		}
		if err != nil {
			// Try parsing buffered data one last time before returning EOF.
			if len(fr.buf) > 0 && fr.buf[0] == FrameSyncByte {
				if f, consumed, uerr := UnpackFrame(fr.buf); uerr == nil {
					fr.buf = append(fr.buf[:0], fr.buf[consumed:]...)
					return f, nil
				}
			}
			return nil, err
		}
	}
}
