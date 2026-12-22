package ccmp

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
)

// RootKey is the 16-byte CCMP CFB root key for control-channel encryption.
var RootKey = []byte{
	0xd0, 0xbd, 0xf0, 0x01, 0xcd, 0xf8, 0x36, 0x39,
	0x4b, 0x18, 0x21, 0x60, 0x6c, 0x58, 0xe3, 0xb8,
}

// PlainEncHeader is the 2-byte EncHeader for flag=0 (unencrypted).
var PlainEncHeader = []byte{0x80, 0x80}

// EncryptCFB encrypts plaintext under CCMP flag=1 (CFB_ENCRYPTION_FLAG):
//   - random 8-byte salt
//   - EncHeader = 81 8a 81 88 <8B salt>
//   - H = HMAC-SHA256(key=RootKey, data=salt)
//   - AES-128-CFB128 with key=H[0:16], iv=H[16:32]
func EncryptCFB(plaintext []byte) (encHdr []byte, ciphertext []byte, err error) {
	var salt [8]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return nil, nil, err
	}
	return encryptCFBWithSalt(plaintext, salt[:])
}

func encryptCFBWithSalt(plaintext, salt []byte) ([]byte, []byte, error) {
	if len(salt) != 8 {
		return nil, nil, errors.New("ccmp: cfb salt must be 8 bytes")
	}
	mac := hmac.New(sha256.New, RootKey)
	mac.Write(salt)
	h := mac.Sum(nil)

	blk, err := aes.NewCipher(h[:16])
	if err != nil {
		return nil, nil, err
	}
	ct := make([]byte, len(plaintext))
	cipher.NewCFBEncrypter(blk, h[16:32]).XORKeyStream(ct, plaintext)

	inner := EncodeEATLV(1, salt)
	encHdr := EncodeEATLV(EncCFB, inner)
	return encHdr, ct, nil
}

// DecryptCFB decrypts a CCMP flag=1 payload using its EncMeta (inner bytes of EncHeader TLV).
func DecryptCFB(encMeta, ciphertext []byte) ([]byte, error) {
	salt, err := extractEncInnerBytes(encMeta, 8)
	if err != nil {
		return nil, fmt.Errorf("ccmp: cfb meta: %w", err)
	}
	mac := hmac.New(sha256.New, RootKey)
	mac.Write(salt)
	h := mac.Sum(nil)

	blk, err := aes.NewCipher(h[:16])
	if err != nil {
		return nil, err
	}
	pt := make([]byte, len(ciphertext))
	cipher.NewCFBDecrypter(blk, h[16:32]).XORKeyStream(pt, ciphertext)
	return pt, nil
}

// EncryptSession encrypts plaintext under CCMP flag=2 (session AES-256-CFB128):
//   - random 16-byte IV
//   - EncHeader = 82 92 81 90 <16B IV>
//   - derivedKey = HMAC-SHA256(key=IV[0:8], data=aesKey32)
//   - AES-256-CFB128 with key=derivedKey, iv=IV
func EncryptSession(aesKey32, plaintext []byte) (encHdr []byte, ciphertext []byte, err error) {
	var iv [16]byte
	if _, err := rand.Read(iv[:]); err != nil {
		return nil, nil, err
	}
	return encryptSessionWithIV(aesKey32, plaintext, iv[:])
}

func encryptSessionWithIV(aesKey32, plaintext, iv []byte) ([]byte, []byte, error) {
	if len(aesKey32) != 32 {
		return nil, nil, fmt.Errorf("ccmp: session key must be 32 bytes, got %d", len(aesKey32))
	}
	if len(iv) != 16 {
		return nil, nil, errors.New("ccmp: session iv must be 16 bytes")
	}
	mac := hmac.New(sha256.New, iv[:8])
	mac.Write(aesKey32)
	derivedKey := mac.Sum(nil)

	blk, err := aes.NewCipher(derivedKey)
	if err != nil {
		return nil, nil, err
	}
	ct := make([]byte, len(plaintext))
	cipher.NewCFBEncrypter(blk, iv).XORKeyStream(ct, plaintext)

	inner := EncodeEATLV(1, iv)
	encHdr := EncodeEATLV(EncSession, inner)
	return encHdr, ct, nil
}

// DecryptSession decrypts a CCMP flag=2 payload using aesKey32 and EncMeta.
func DecryptSession(aesKey32, encMeta, ciphertext []byte) ([]byte, error) {
	if len(aesKey32) != 32 {
		return nil, fmt.Errorf("ccmp: session key must be 32 bytes, got %d", len(aesKey32))
	}
	iv, err := extractEncInnerBytes(encMeta, 16)
	if err != nil {
		return nil, fmt.Errorf("ccmp: session meta: %w", err)
	}
	mac := hmac.New(sha256.New, iv[:8])
	mac.Write(aesKey32)
	derivedKey := mac.Sum(nil)

	blk, err := aes.NewCipher(derivedKey)
	if err != nil {
		return nil, err
	}
	pt := make([]byte, len(ciphertext))
	cipher.NewCFBDecrypter(blk, iv).XORKeyStream(pt, ciphertext)
	return pt, nil
}

func extractEncInnerBytes(encMeta []byte, wantLen int) ([]byte, error) {
	tlvs, err := DecodeEATLVs(encMeta)
	if err != nil {
		return nil, err
	}
	for _, t := range tlvs {
		if t.Tag == 1 && len(t.Value) == wantLen {
			return t.Value, nil
		}
	}
	return nil, fmt.Errorf("expected inner tag=1 len=%d", wantLen)
}

// GenerateRSAKeyPair generates a 2048-bit RSA keypair and its 294-byte DER SPKI public key.
func GenerateRSAKeyPair() (*rsa.PrivateKey, []byte, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, nil, err
	}
	return priv, pubDER, nil
}

// ParseRSAPublicKeyDER parses a DER SubjectPublicKeyInfo RSA public key (294 bytes for RSA-2048).
func ParseRSAPublicKeyDER(der []byte) (*rsa.PublicKey, error) {
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	rk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("ccmp: key is not RSA")
	}
	return rk, nil
}

// EncryptOAEPSHA256MGF1SHA1 implements RFC 8017 RSAES-OAEP-ENCRYPT with
// SHA-256 as the OAEP digest hash and MGF1-SHA-1 as the mask generation
// function (used by the CCMP RSA handshake).
func EncryptOAEPSHA256MGF1SHA1(pub *rsa.PublicKey, msg []byte) ([]byte, error) {
	k := pub.Size()
	const hLen = sha256.Size // 32
	if len(msg) > k-2*hLen-2 {
		return nil, errors.New("ccmp: message too long for RSA-OAEP")
	}

	em := make([]byte, k)
	seed := em[1 : 1+hLen]
	db := em[1+hLen:]

	lHash := sha256.Sum256(nil)
	copy(db[0:hLen], lHash[:])
	db[len(db)-len(msg)-1] = 0x01
	copy(db[len(db)-len(msg):], msg)

	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}

	mgf1SHA1XOR(db, seed)
	mgf1SHA1XOR(seed, db)

	m := new(big.Int).SetBytes(em)
	e := big.NewInt(int64(pub.E))
	c := new(big.Int).Exp(m, e, pub.N)

	out := make([]byte, k)
	c.FillBytes(out)
	return out, nil
}

// DecryptOAEPSHA256MGF1SHA1 decrypts RSA-OAEP(SHA-256, MGF1-SHA-1).
func DecryptOAEPSHA256MGF1SHA1(priv *rsa.PrivateKey, ct []byte) ([]byte, error) {
	return priv.Decrypt(rand.Reader, ct, &rsa.OAEPOptions{
		Hash:    crypto.SHA256,
		MGFHash: crypto.SHA1,
	})
}

func mgf1SHA1XOR(out, seed []byte) {
	var counter [4]byte
	var c uint32
	done := 0
	h := sha1.New()
	var digest [sha1.Size]byte
	for done < len(out) {
		binary.BigEndian.PutUint32(counter[:], c)
		h.Reset()
		h.Write(seed)
		h.Write(counter[:])
		sum := h.Sum(digest[:0])
		for i := 0; i < len(sum) && done < len(out); i++ {
			out[done] ^= sum[i]
			done++
		}
		c++
	}
}

// ConstantTimeEqual compares two byte slices in constant time.
func ConstantTimeEqual(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}
