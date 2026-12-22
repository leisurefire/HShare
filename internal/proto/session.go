package proto

import (
	"crypto/ecdh"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Control channel framing.
//
// After the hello/ack handshake (AuthHello / AuthAck) every message travels as:
//
//	[4-byte BE length][4-byte BE seq][sealed payload]
//
// where sealed payload = AES-256-CFB ciphertext || HMAC-SHA256 tag, and the
// plaintext is [2-byte BE message type][JSON body] (see crypto.go).
//
// Control message types (see frame.go for the Msg* constants):
//
//	MsgConnect  initiator -> responder  ConnReq JSON
//	MsgAccept   responder -> initiator  ConnResp JSON
//	MsgResult   initiator -> responder  (empty) negotiation complete
//	MsgReady    both                   (empty) control channel ready
//	MsgData     initiator -> responder  data channel request (empty body)
//	MsgDataOK   responder -> initiator  data socket accepted
//	MsgClose    either                 abort
//	MsgKeepAl   either                 keep-alive
//
// Once MsgDataOK is received the initiator dials the data port announced in
// ConnReq.Port and DTCP frames (dtcp.go) flow over that plain TCP connection.
const (
	ctrlHeaderLen = 8
	ctrlMaxLen    = 16 * 1024 * 1024
)

// ControlConn is one side of an established or in-progress control channel.
type ControlConn struct {
	conn net.Conn
	sec  *Session
	dir  byte // 1 = initiator, 2 = responder
	wmu  sync.Mutex

	// PeerAddr is the responder's remote address (set on the acceptor side).
	PeerAddr *net.TCPAddr
}

func NewControlConn(conn net.Conn, sec *Session, initiator bool) *ControlConn {
	dir := byte(2)
	if initiator {
		dir = 1
	}
	return &ControlConn{conn: conn, sec: sec, dir: dir}
}

// HandshakeInitiator performs the initiator side of the encrypted handshake.
func HandshakeInitiator(conn net.Conn, timeout time.Duration) (*ControlConn, error) {
	sec, priv, err := NewInitiator()
	if err != nil {
		return nil, err
	}
	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	hello := sec.Hello.Encode()
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(len(hello)))
	if _, err := conn.Write(append(lb[:], hello...)); err != nil {
		return nil, err
	}
	var al [4]byte
	if _, err := io.ReadFull(conn, al[:]); err != nil {
		return nil, fmt.Errorf("handshake: read ack length: %w", err)
	}
	n := binary.BigEndian.Uint32(al[:])
	if n == 0 || n > 1024 {
		return nil, fmt.Errorf("handshake: bad ack length %d", n)
	}
	ab := make([]byte, n)
	if _, err := io.ReadFull(conn, ab); err != nil {
		return nil, fmt.Errorf("handshake: read ack: %w", err)
	}
	ack, err := DecodeAuthAck(ab)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	if err := sec.Derive(priv, ack.Pub[:], sec.Hello.Salt[:], ack.Pub[:]); err != nil {
		return nil, err
	}
	// Verify the responder's confirm value and hello binding tag.
	if !macEqual(MakeTag(sec.SessionKey[:], []byte(CheckValue)), ack.Check[:]) {
		return nil, errors.New("handshake: responder confirm mismatch")
	}
	want := MakeTag(sec.SessionKey[:], append(append([]byte(nil), sec.Hello.Salt[:]...), ack.Pub[:]...))
	if !macEqual(want, ack.Tag[:]) {
		return nil, errors.New("handshake: responder binding tag mismatch")
	}
	return &ControlConn{conn: conn, sec: sec, dir: 1}, nil
}

// HandshakeResponder performs the responder side.
func HandshakeResponder(conn net.Conn, timeout time.Duration) (*ControlConn, error) {
	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	var hl [4]byte
	if _, err := io.ReadFull(conn, hl[:]); err != nil {
		return nil, fmt.Errorf("handshake: read hello length: %w", err)
	}
	n := binary.BigEndian.Uint32(hl[:])
	if n == 0 || n > 1024 {
		return nil, fmt.Errorf("handshake: bad hello length %d", n)
	}
	hb := make([]byte, n)
	if _, err := io.ReadFull(conn, hb); err != nil {
		return nil, fmt.Errorf("handshake: read hello: %w", err)
	}
	hello, err := DecodeAuthHello(hb)
	if err != nil {
		return nil, err
	}
	priv, err := NewEphemeralKey()
	if err != nil {
		return nil, err
	}
	sec := &Session{}
	copy(sec.LocalPub[:], priv.PublicKey().Bytes())
	sec.Hello = hello
	if err := sec.Derive(priv, hello.Pub[:], hello.Salt[:], sec.LocalPub[:]); err != nil {
		return nil, err
	}
	var ack AuthAck
	copy(ack.Pub[:], sec.LocalPub[:])
	copy(ack.Tag[:], MakeTag(sec.SessionKey[:], append(append([]byte(nil), hello.Salt[:]...), sec.LocalPub[:]...)))
	copy(ack.Check[:], MakeTag(sec.SessionKey[:], []byte(CheckValue)))
	ab := ack.Encode()
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(len(ab)))
	if _, err := conn.Write(append(lb[:], ab...)); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	cc := &ControlConn{conn: conn, sec: sec, dir: 2}
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		cc.PeerAddr = tcp
	}
	return cc, nil
}

func macEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := range a {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// Send encrypts and writes one message. Body is JSON-encoded when non-nil.
func (c *ControlConn) Send(typ uint16, body any) error {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return err
		}
	}
	return c.SendBytes(typ, b)
}

// SendBytes encrypts and writes one message with a pre-encoded binary body.
func (c *ControlConn) SendBytes(typ uint16, body []byte) error {
	plain := make([]byte, 2+len(body))
	binary.BigEndian.PutUint16(plain[0:2], typ)
	copy(plain[2:], body)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	seq, sealed := c.sec.Encrypt(plain, c.dir)
	frame := make([]byte, ctrlHeaderLen+len(sealed))
	binary.BigEndian.PutUint32(frame[0:4], uint32(len(sealed)))
	binary.BigEndian.PutUint32(frame[4:8], seq)
	copy(frame[8:], sealed)
	_, err := c.conn.Write(frame)
	return err
}

// Receive reads and decrypts one message. It returns the message type and the
// raw JSON body.
func (c *ControlConn) Receive(timeout time.Duration) (uint16, []byte, error) {
	if timeout > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
		defer c.conn.SetReadDeadline(time.Time{})
	}
	var hdr [ctrlHeaderLen]byte
	if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[0:4])
	seq := binary.BigEndian.Uint32(hdr[4:8])
	if n == 0 || n > ctrlMaxLen {
		return 0, nil, fmt.Errorf("ctrl: bad frame length %d", n)
	}
	sealed := make([]byte, n)
	if _, err := io.ReadFull(c.conn, sealed); err != nil {
		return 0, nil, err
	}
	senderDir := byte(1)
	if c.dir == 1 {
		senderDir = 2
	}
	plain, err := c.sec.Decrypt(seq, sealed, senderDir)
	if err != nil {
		return 0, nil, err
	}
	if len(plain) < 2 {
		return 0, nil, errors.New("ctrl: empty payload")
	}
	return binary.BigEndian.Uint16(plain[0:2]), plain[2:], nil
}

// Close closes the underlying connection.
func (c *ControlConn) Close() error { return c.conn.Close() }

// Conn returns the underlying TCP connection, for data-channel setup.
func (c *ControlConn) Conn() net.Conn { return c.conn }

// SummaryFromBytes converts a 16-byte summary to its hex form.
func SummaryFromBytes(b [16]byte) string { return hex.EncodeToString(b[:]) }

// SummaryBytesFromHex is the inverse of SummaryFromBytes.
func SummaryBytesFromHex(s string) ([16]byte, error) {
	var out [16]byte
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return out, fmt.Errorf("bad summary %q", s)
	}
	copy(out[:], b)
	return out, nil
}

// Ensure the crypto/ecdh import stays referenced by handshake helpers.
var _ = ecdh.X25519
