// Package proto implements HONOR / Huawei Share wire codecs across BLE
// advertising, CoAP discovery, DTCP command/preview channels, DFile UDP
// framing, and honshare LAN peer-to-peer transfers.
//
// See docs/PROTOCOL.md for the wire specification.
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// LAN control-channel message types.
const (
	MsgEmpty   uint16 = 0x0000
	MsgConnect uint16 = 0x0001 // CMD_DATA_CHANNEL_NEGOTIATION_REQ / connect request
	MsgAccept  uint16 = 0x0002 // CMD_DATA_CHANNEL_NEGOTIATION_RESP
	MsgResult  uint16 = 0x0003 // CMD_DATA_CHANNEL_NEGOTIATION_RESULT
	MsgReady   uint16 = 0x0004 // CMD_BUILD_CONTROL_CHANNEL_SUCCESS
	MsgAuth    uint16 = 0x0005 // EncryptCommand: 0x0a INS_REQ
	MsgAuthAck uint16 = 0x0006 // EncryptCommand: 0x0b INS_RESP
	MsgData    uint16 = 0x0007 // CMD_CREATE_DATA_SOCKET_REQ
	MsgDataOK  uint16 = 0x0008 // CMD_CREATE_DATA_SOCKET_RESP / ACCEPT
	MsgReject  uint16 = 0x0009 // CMD_CREATE_DATA_SOCKET_REJECT
	MsgBusy    uint16 = 0x000a // CMD_CREATE_DATA_SOCKET_BUSY
	MsgClose   uint16 = 0x000b // CMD_CONTROL_CHANNEL_RELEASE
	MsgAccept2 uint16 = 0x000c // CMD_DATA_CHANNEL_NEGOTIATION_RESULT (peer)
	MsgKeepAl  uint16 = 0x000d // CMD_CONTROL_CHANNEL_START_KEEP_ALIVE
	MsgCheck   uint16 = 0x0010 // CCMP checkability TLV exchange (CMD_DATA_CHANNEL_NEGOTIATION_REQ/RESP)
)

// Frame header: 2-byte magic (0x4C48 = "HL"), 1-byte version, 1-byte type,
// 2-byte little-endian payload length.
var Magic = [2]byte{0x4C, 0x48}

const headerLen = 6
const maxPayload = 64 * 1024

// Frame is a decoded CCMP message.
type Frame struct {
	Magic   [2]byte
	Version uint8
	Type    uint16
	Payload []byte
}

// Encode serialises f (magic is forced to Magic).
func (f Frame) Encode() []byte {
	out := make([]byte, headerLen+len(f.Payload))
	out[0], out[1] = Magic[0], Magic[1]
	out[2] = f.Version
	out[3] = byte(f.Type)
	binary.LittleEndian.PutUint16(out[4:6], uint16(len(f.Payload)))
	copy(out[6:], f.Payload)
	return out
}

// DecodeFrame parses one frame from b. It returns io.ErrUnexpectedEOF-like
// short error when more data is needed.
var ErrShort = errors.New("proto: short buffer")

func DecodeFrame(b []byte) (*Frame, int, error) {
	if len(b) < headerLen {
		return nil, 0, ErrShort
	}
	if b[0] != Magic[0] || b[1] != Magic[1] {
		return nil, 0, fmt.Errorf("proto: bad magic %02x%02x", b[0], b[1])
	}
	n := int(binary.LittleEndian.Uint16(b[4:6]))
	if n > maxPayload {
		return nil, 0, fmt.Errorf("proto: payload too large: %d", n)
	}
	if len(b) < headerLen+n {
		return nil, 0, ErrShort
	}
	f := &Frame{Version: b[2], Type: uint16(b[3]), Payload: append([]byte(nil), b[6:6+n]...)}
	return f, headerLen + n, nil
}

// ---------------------------------------------------------------------------
// LAN auth handshake payloads (AES-256-CFB + X25519 ephemeral key exchange).
// ---------------------------------------------------------------------------

const (
	KeyLen   = 32 // EVP_aes_256_cfb128
	NonceLen = 16
)

// AuthHello is sent by the connector: ephemeral X25519 public key (32 bytes)
// followed by the 16-byte IV.
type AuthHello struct {
	Pub  [32]byte
	IV   [16]byte
	Salt [32]byte // random key, fed into HMAC-SHA256 key derivation
}

func (h AuthHello) Encode() []byte {
	out := make([]byte, 0, 80)
	out = append(out, h.Pub[:]...)
	out = append(out, h.IV[:]...)
	out = append(out, h.Salt[:]...)
	return out
}

func DecodeAuthHello(b []byte) (AuthHello, error) {
	var h AuthHello
	if len(b) < 80 {
		return h, fmt.Errorf("proto: auth hello too short: %d", len(b))
	}
	copy(h.Pub[:], b[0:32])
	copy(h.IV[:], b[32:48])
	copy(h.Salt[:], b[48:80])
	return h, nil
}

// AuthAck is the responder's X25519 public key, encrypted tag and confirm.
type AuthAck struct {
	Pub   [32]byte
	Tag   [32]byte // HMAC-SHA256(rootKey, hello.Salt || ack.Pub)
	Check [32]byte // HMAC-SHA256(sessionKey, "honshare")
}

func (a AuthAck) Encode() []byte {
	out := make([]byte, 0, 96)
	out = append(out, a.Pub[:]...)
	out = append(out, a.Tag[:]...)
	out = append(out, a.Check[:]...)
	return out
}

func DecodeAuthAck(b []byte) (AuthAck, error) {
	var a AuthAck
	if len(b) < 96 {
		return a, fmt.Errorf("proto: auth ack too short: %d", len(b))
	}
	copy(a.Pub[:], b[0:32])
	copy(a.Tag[:], b[32:64])
	copy(a.Check[:], b[64:96])
	return a, nil
}

// ---------------------------------------------------------------------------
// Connect negotiation payloads.
// ---------------------------------------------------------------------------

// ConnReq is the payload of MsgConnect: the session summary / channel bits /
// the port the connector is listening on for the data channel.
type ConnReq struct {
	Flags     uint16
	Channel   uint16 // negotiated channel: 1 = WiFi/TCP, 2 = P2P, 3 = BLE
	Port      uint16
	Summary   [16]byte // peer session id (truncated hash)
	ShareType uint16   // 0 = file, 1 = text
	Version   uint16   // protocol version, e.g. 2
}

func (c ConnReq) Encode() []byte {
	out := make([]byte, 40)
	binary.LittleEndian.PutUint16(out[0:], c.Flags)
	binary.LittleEndian.PutUint16(out[2:], c.Channel)
	binary.LittleEndian.PutUint16(out[4:], c.Port)
	copy(out[6:22], c.Summary[:])
	binary.LittleEndian.PutUint16(out[22:], c.ShareType)
	binary.LittleEndian.PutUint16(out[24:], c.Version)
	return out
}

func DecodeConnReq(b []byte) (ConnReq, error) {
	var c ConnReq
	if len(b) < 26 {
		return c, fmt.Errorf("proto: conn req too short: %d", len(b))
	}
	c.Flags = binary.LittleEndian.Uint16(b[0:])
	c.Channel = binary.LittleEndian.Uint16(b[2:])
	c.Port = binary.LittleEndian.Uint16(b[4:])
	copy(c.Summary[:], b[6:22])
	c.ShareType = binary.LittleEndian.Uint16(b[22:])
	c.Version = binary.LittleEndian.Uint16(b[24:])
	return c, nil
}

// ConnResp is MsgAccept: ok flag, chosen channel, data port, result code.
type ConnResp struct {
	Result  uint16
	Channel uint16
	Port    uint16
	Version uint16
}

func (c ConnResp) Encode() []byte {
	out := make([]byte, 8)
	binary.LittleEndian.PutUint16(out[0:], c.Result)
	binary.LittleEndian.PutUint16(out[2:], c.Channel)
	binary.LittleEndian.PutUint16(out[4:], c.Port)
	binary.LittleEndian.PutUint16(out[6:], c.Version)
	return out
}

func DecodeConnResp(b []byte) (ConnResp, error) {
	var c ConnResp
	if len(b) < 8 {
		return c, fmt.Errorf("proto: conn resp too short: %d", len(b))
	}
	c.Result = binary.LittleEndian.Uint16(b[0:])
	c.Channel = binary.LittleEndian.Uint16(b[2:])
	c.Port = binary.LittleEndian.Uint16(b[4:])
	c.Version = binary.LittleEndian.Uint16(b[6:])
	return c, nil
}
