package proto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Session holds the per-connection keys derived from the X25519 LAN handshake
// (AES-256-CFB + HMAC-SHA256 session key derivation).
type Session struct {
	SessionKey [32]byte
	BaseIV     [16]byte
	LocalPub   [32]byte
	RemotePub  [32]byte
	Hello      AuthHello
	sendSeq    uint32
	recvSeq    uint32
}

// NewEphemeralKey generates a fresh X25519 key pair.
func NewEphemeralKey() (*ecdh.PrivateKey, error) {
	return ecdh.X25519().GenerateKey(rand.Reader)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic(err)
	}
	return b
}

// NewInitiator creates the hello payload and returns a pending Session.
func NewInitiator() (*Session, *ecdh.PrivateKey, error) {
	priv, err := NewEphemeralKey()
	if err != nil {
		return nil, nil, err
	}
	s := &Session{}
	copy(s.LocalPub[:], priv.PublicKey().Bytes())
	s.Hello.Pub = s.LocalPub
	copy(s.Hello.IV[:], randBytes(16))
	copy(s.Hello.Salt[:], randBytes(32))
	return s, priv, nil
}

// Derive computes the root key and session key from the shared ECDH secret.
//
//	root    = HMAC-SHA256(sharedSecret, "honshare-root" || saltA || saltB)
//	session = HMAC-SHA256(root, "honshare-session")
//	baseIV  = HMAC-SHA256(root, "honshare-iv")[:16]
func (s *Session) Derive(priv *ecdh.PrivateKey, peerPub []byte, saltA, saltB []byte) error {
	pub, err := ecdh.X25519().NewPublicKey(peerPub)
	if err != nil {
		return fmt.Errorf("proto: bad peer public key: %w", err)
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return fmt.Errorf("proto: ecdh: %w", err)
	}
	copy(s.RemotePub[:], peerPub)
	mac := hmac.New(sha256.New, shared)
	mac.Write([]byte("honshare-root"))
	mac.Write(saltA)
	mac.Write(saltB)
	root := mac.Sum(nil)

	mac = hmac.New(sha256.New, root)
	mac.Write([]byte("honshare-session"))
	copy(s.SessionKey[:], mac.Sum(nil))

	mac = hmac.New(sha256.New, root)
	mac.Write([]byte("honshare-iv"))
	copy(s.BaseIV[:], mac.Sum(nil)[:16])
	return nil
}

// MakeTag computes the hello-binding tag for an ack (HMAC over salt||peerPub).
func MakeTag(rootOrKey, data []byte) []byte {
	mac := hmac.New(sha256.New, rootOrKey)
	mac.Write(data)
	return mac.Sum(nil)
}

// CheckValue is the fixed confirm string hashed into AuthAck.Check.
const CheckValue = "honshare"

func (s *Session) nonce(seq uint32, dir byte) [16]byte {
	var iv [16]byte
	copy(iv[:], s.BaseIV[:])
	binary.BigEndian.PutUint32(iv[12:16], binary.BigEndian.Uint32(iv[12:16])^seq)
	iv[11] ^= dir // domain separation: 1 = initiator->responder, 2 = reverse
	return iv
}

func (s *Session) cfb(seq uint32, dir byte, encrypt bool) cipher.Stream {
	block, err := aes.NewCipher(s.SessionKey[:])
	if err != nil {
		panic(err)
	}
	iv := s.nonce(seq, dir)
	if encrypt {
		return cipher.NewCFBEncrypter(block, iv[:])
	}
	return cipher.NewCFBDecrypter(block, iv[:])
}

// Encrypt seals one record: AES-256-CFB(plaintext) || HMAC-SHA256(seq||ct).
// dir is 1 when called by the initiator, 2 by the responder.
func (s *Session) Encrypt(plain []byte, dir byte) (seq uint32, sealed []byte) {
	seq = s.sendSeq
	s.sendSeq++
	ct := make([]byte, len(plain))
	s.cfb(seq, dir, true).XORKeyStream(ct, plain)
	mac := hmac.New(sha256.New, s.SessionKey[:])
	var sb [8]byte
	binary.BigEndian.PutUint32(sb[0:4], seq)
	sb[4] = dir
	mac.Write(sb[:5])
	mac.Write(ct)
	tag := mac.Sum(nil)
	out := make([]byte, 0, len(ct)+len(tag))
	out = append(out, ct...)
	out = append(out, tag...)
	return seq, out
}

// Decrypt verifies and opens one record. The dir argument must be the
// *sender's* direction byte.
func (s *Session) Decrypt(seq uint32, sealed []byte, dir byte) ([]byte, error) {
	if len(sealed) < sha256.Size {
		return nil, errors.New("proto: sealed record too short")
	}
	ct := sealed[:len(sealed)-sha256.Size]
	tag := sealed[len(sealed)-sha256.Size:]
	mac := hmac.New(sha256.New, s.SessionKey[:])
	var sb [8]byte
	binary.BigEndian.PutUint32(sb[0:4], seq)
	sb[4] = dir
	mac.Write(sb[:5])
	mac.Write(ct)
	if !hmac.Equal(tag, mac.Sum(nil)) {
		return nil, errors.New("proto: record authentication failed")
	}
	pt := make([]byte, len(ct))
	s.cfb(seq, dir, false).XORKeyStream(pt, ct)
	return pt, nil
}

// NextRecvSeq returns the expected sequence number for the next inbound record.
func (s *Session) NextRecvSeq() uint32 { return s.recvSeq }

// CommitRecvSeq advances the expected inbound sequence number.
func (s *Session) CommitRecvSeq() { s.recvSeq++ }
