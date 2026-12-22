package ccmp

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Handshake TLV tags inside CCMP module 0 (ChannelManagerProtocol).
const (
	TagVersionReq          uint32 = 1
	TagVersionResp         uint32 = 2
	TagSummaryReq          uint32 = 3
	TagSummaryResp         uint32 = 4
	TagEncryptFlagReq      uint32 = 5
	TagEncryptFlagResp     uint32 = 6
	TagBtMacReq            uint32 = 7
	TagBtMacResp           uint32 = 8
	TagRsaPubKeyReq        uint32 = 9
	TagRsaPubKeyResp       uint32 = 10
	TagSupportedVerReq     uint32 = 11
	TagSupportedVerResp    uint32 = 12
	TagNonceChallengeReq   uint32 = 13
	TagSessionKeyChallenge uint32 = 14
)

// SessionConfig configures a CCMP Session.
type SessionConfig struct {
	LocalSummary string          // 12 uppercase hex chars
	LocalBtMac   string          // e.g. "E8:BF:B8:F6:5C:E7"
	RSAKey       *rsa.PrivateKey // optional; generated if nil
	RSAPubDER    []byte          // DER SPKI for RSAKey
}

// Session is an encrypted CCMP control channel over any byte stream (BLE GATT or P2P TCP).
type Session struct {
	rw  io.ReadWriteCloser
	fr  *FrameReader
	cfg SessionConfig

	wmu     sync.Mutex
	encFlag uint32
	aesKey  []byte // 32-byte session key active when encFlag == EncSession

	PeerVersion int
	PeerSummary string
	PeerBtMac   string
	PeerPubDER  []byte
}

// NewSession creates a CCMP Session over rw.
func NewSession(rw io.ReadWriteCloser, cfg SessionConfig) (*Session, error) {
	if cfg.RSAKey == nil || len(cfg.RSAPubDER) == 0 {
		priv, pubDER, err := GenerateRSAKeyPair()
		if err != nil {
			return nil, err
		}
		cfg.RSAKey = priv
		cfg.RSAPubDER = pubDER
	}
	if cfg.LocalBtMac == "" {
		cfg.LocalBtMac = "00:00:00:00:00:00"
	}
	return &Session{
		rw:  rw,
		fr:  NewFrameReader(rw),
		cfg: cfg,
	}, nil
}

// Close closes the underlying transport.
func (s *Session) Close() error {
	return s.rw.Close()
}

// AESKey returns the negotiated 32-byte session key (nil before handshake completes).
func (s *Session) AESKey() []byte {
	return append([]byte(nil), s.aesKey...)
}

func (s *Session) sendWithFlag(mod uint32, flag uint32, plaintext []byte) error {
	var encHdr, body []byte
	var err error
	switch flag {
	case EncPlain:
		encHdr = PlainEncHeader
		body = plaintext
	case EncCFB:
		encHdr, body, err = EncryptCFB(plaintext)
	case EncSession:
		encHdr, body, err = EncryptSession(s.aesKey, plaintext)
	default:
		return fmt.Errorf("ccmp: unsupported enc flag %d", flag)
	}
	if err != nil {
		return err
	}
	frame := PackFrame(mod, encHdr, body)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err = s.rw.Write(frame)
	return err
}

func (s *Session) readDecrypted() (uint32, []byte, error) {
	rf, err := s.fr.ReadFrame()
	if err != nil {
		return 0, nil, err
	}
	var pt []byte
	switch rf.EncFlag {
	case EncPlain:
		pt = rf.Payload
	case EncCFB:
		pt, err = DecryptCFB(rf.EncMeta, rf.Payload)
	case EncSession:
		pt, err = DecryptSession(s.aesKey, rf.EncMeta, rf.Payload)
	default:
		return 0, nil, fmt.Errorf("ccmp: unknown enc flag %d", rf.EncFlag)
	}
	if err != nil {
		return 0, nil, err
	}
	return rf.Module, pt, nil
}

// Send encrypts and sends an application-layer CCMP frame (e.g. ModResource or ModWifiP2p).
func (s *Session) Send(mod uint32, payload []byte) error {
	return s.sendWithFlag(mod, s.encFlag, payload)
}

// Recv reads the next non-control (mod != 0) CCMP frame, automatically answering
// any trailing mod=0 BT MAC frames or mod=4 KeepAlive frames.
func (s *Session) Recv() (uint32, []byte, error) {
	for {
		mod, pt, err := s.readDecrypted()
		if err != nil {
			return 0, nil, err
		}
		if mod == ModControl {
			tlvs, err := DecodeEATLVs(pt)
			if err == nil {
				for _, t := range tlvs {
					switch t.Tag {
					case TagBtMacReq:
						s.PeerBtMac = string(t.Value)
						_ = s.sendWithFlag(ModControl, EncSession, EncodeEATLV(TagBtMacResp, []byte(s.cfg.LocalBtMac)))
					case TagBtMacResp:
						s.PeerBtMac = string(t.Value)
					}
				}
			}
			continue
		}
		if mod == ModResource {
			cmd, _, err := ParseResourceCmd(pt)
			if err == nil && cmd == ResCmdKeepAlive {
				// Reply KeepAlive cleanly.
				_ = s.Send(ModResource, EncodeResourceCmd(ResCmdKeepAlive, nil))
				continue
			}
		}
		return mod, pt, nil
	}
}

// HandshakeResponder runs the CCMP server/responder handshake (used when Phone connects
// to PC's BLE GATT server or when Phone initiates P2P TCP CCMP in Phone->PC transfers).
//
// Supports BOTH:
//   - Combined multi-TLV frames (HONOR / HarmonyOS initiator: [tag=1,3,5] -> [tag=2,4,6])
//   - Sequential single-TLV frames (Huawei Share legacy initiator: tag=1 -> tag=2, tag=3 -> tag=4, tag=5 -> tag=6)
//   - Modern CCMP v>=4 (RSA-2048 OAEP + 32B AES-256-CFB session key) AND legacy CCMP v<4 (static CFB)
func (s *Session) HandshakeResponder() error {
	var (
		peerPub     *rsa.PublicKey
		sawEncFlag  bool
		encFlagSent bool
		peerEncByte byte = 0x02
	)

	for step := 0; step < 24; step++ {
		rf, err := s.fr.ReadFrame()
		if err != nil {
			return fmt.Errorf("ccmp responder step %d: %w", step+1, err)
		}
		var pt []byte
		switch rf.EncFlag {
		case EncPlain:
			pt = rf.Payload
		case EncCFB:
			pt, err = DecryptCFB(rf.EncMeta, rf.Payload)
		case EncSession:
			pt, err = DecryptSession(s.aesKey, rf.EncMeta, rf.Payload)
		default:
			return fmt.Errorf("ccmp responder step %d: unknown enc flag %d", step+1, rf.EncFlag)
		}
		if err != nil {
			return fmt.Errorf("ccmp responder step %d decrypt: %w", step+1, err)
		}
		if rf.Module != ModControl {
			return fmt.Errorf("ccmp responder step %d: expected mod 0, got %d", step+1, rf.Module)
		}
		tlvs, err := DecodeEATLVs(pt)
		if err != nil {
			return fmt.Errorf("ccmp responder step %d tlvs: %w", step+1, err)
		}

		var resp []byte
		replyEnc := EncCFB
		if rf.EncFlag == EncPlain && len(tlvs) == 1 && tlvs[0].Tag != TagEncryptFlagReq {
			// Sequential single-TLV Huawei peer sends tag=1 / tag=3 in plaintext before tag=5;
			// reply in EncPlain when replying to single pre-encryption tags, or EncCFB once
			// combined [1,3,5] or tag=5 arrives.
			replyEnc = EncPlain
		}

		for _, t := range tlvs {
			switch t.Tag {
			case TagVersionReq:
				if len(t.Value) > 0 {
					s.PeerVersion = int(t.Value[0])
				}
				resp = append(resp, EncodeEATLV(TagVersionResp, []byte{0x04})...)
			case TagSummaryReq:
				s.PeerSummary = strings.TrimSpace(strings.TrimRight(string(t.Value), "\x00"))
				resp = append(resp, EncodeEATLV(TagSummaryResp, []byte(s.cfg.LocalSummary))...)
			case TagEncryptFlagReq:
				sawEncFlag = true
				if len(t.Value) > 0 {
					peerEncByte = t.Value[0]
				}
				resp = append(resp, EncodeEATLV(TagEncryptFlagResp, []byte{peerEncByte})...)
				encFlagSent = true
				replyEnc = EncCFB
			case TagSupportedVerReq:
				resp = append(resp, EncodeEATLV(TagSupportedVerResp, []byte{0x01, 0x02, 0x03, 0x04})...)
				replyEnc = EncCFB
			case TagRsaPubKeyReq:
				s.PeerPubDER = append([]byte(nil), t.Value...)
				peerPub, err = ParseRSAPublicKeyDER(t.Value)
				if err != nil {
					return fmt.Errorf("ccmp responder peer pubkey: %w", err)
				}
				resp = append(resp, EncodeEATLV(TagRsaPubKeyResp, s.cfg.RSAPubDER)...)
				replyEnc = EncCFB
			case TagNonceChallengeReq:
				if peerPub == nil {
					return errors.New("ccmp responder: received tag=13 nonce before tag=9 rsa pubkey")
				}
				nonceR, err := DecryptOAEPSHA256MGF1SHA1(s.cfg.RSAKey, t.Value)
				if err != nil {
					return fmt.Errorf("ccmp responder decrypt nonce: %w", err)
				}
				if len(nonceR) != 16 {
					return fmt.Errorf("ccmp responder unexpected nonce len %d", len(nonceR))
				}
				aesKey := make([]byte, 32)
				if _, err := rand.Read(aesKey); err != nil {
					return err
				}
				plain48 := make([]byte, 48)
				copy(plain48[:32], aesKey)
				copy(plain48[32:], nonceR)
				enc48, err := EncryptOAEPSHA256MGF1SHA1(peerPub, plain48)
				if err != nil {
					return fmt.Errorf("ccmp responder encrypt session key: %w", err)
				}
				if err := s.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagSessionKeyChallenge, enc48)); err != nil {
					return fmt.Errorf("ccmp responder send session key: %w", err)
				}
				s.aesKey = aesKey
				s.encFlag = EncSession
				if err := s.sendWithFlag(ModControl, EncSession, EncodeEATLV(TagBtMacReq, []byte(s.cfg.LocalBtMac))); err != nil {
					return fmt.Errorf("ccmp responder send btmac: %w", err)
				}
				return nil
			case TagBtMacReq:
				s.PeerBtMac = string(t.Value)
				resp = append(resp, EncodeEATLV(TagBtMacResp, []byte(s.cfg.LocalBtMac))...)
			case TagBtMacResp:
				s.PeerBtMac = string(t.Value)
			}
		}

		if len(resp) > 0 {
			if err := s.sendWithFlag(ModControl, replyEnc, resp); err != nil {
				return fmt.Errorf("ccmp responder step %d send: %w", step+1, err)
			}
		}

		// Legacy CCMP v<4 completes directly in EncCFB after tag=5/6 (no RSA-OAEP session key).
		if sawEncFlag && encFlagSent && s.PeerVersion > 0 && s.PeerVersion < 4 {
			s.encFlag = EncCFB
			return nil
		}
	}
	return errors.New("ccmp responder: handshake did not complete within 24 frames")
}

// HandshakeInitiator runs the CCMP client/initiator handshake (used when PC connects
// to Phone's BLE GATT server or when PC initiates P2P TCP CCMP in PC->Phone transfers).
func (s *Session) HandshakeInitiator() error {
	// Step 1: Send tag=1 (ver=4), tag=3 (localSummary), tag=5 (encFlag=2) in plaintext (flag=0).
	req1 := make([]byte, 0, 32)
	req1 = append(req1, EncodeEATLV(TagVersionReq, []byte{0x04})...)
	req1 = append(req1, EncodeEATLV(TagSummaryReq, []byte(s.cfg.LocalSummary))...)
	req1 = append(req1, EncodeEATLV(TagEncryptFlagReq, []byte{0x02})...)
	if err := s.sendWithFlag(ModControl, EncPlain, req1); err != nil {
		return fmt.Errorf("ccmp initiator step1: %w", err)
	}

	// Step 2: Receive tag=2, tag=4, tag=6 under flag=1.
	mod, pt, err := s.readDecrypted()
	if err != nil {
		return fmt.Errorf("ccmp initiator step2: %w", err)
	}
	if mod != ModControl {
		return fmt.Errorf("ccmp initiator step2: expected mod 0, got %d", mod)
	}
	tlvs, err := DecodeEATLVs(pt)
	if err != nil {
		return fmt.Errorf("ccmp initiator step2 tlvs: %w", err)
	}
	for _, t := range tlvs {
		switch t.Tag {
		case TagVersionResp:
			if len(t.Value) > 0 {
				s.PeerVersion = int(t.Value[0])
			}
		case TagSummaryResp:
			s.PeerSummary = strings.TrimSpace(strings.TrimRight(string(t.Value), "\x00"))
		}
	}

	// Step 3: Send tag=11 (supported versions: 01 02 03 04) under flag=1.
	if err := s.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagSupportedVerReq, []byte{0x01, 0x02, 0x03, 0x04})); err != nil {
		return fmt.Errorf("ccmp initiator step3: %w", err)
	}

	// Step 4: Receive tag=12 under flag=1.
	if _, _, err := s.readDecrypted(); err != nil {
		return fmt.Errorf("ccmp initiator step4: %w", err)
	}

	// Step 5: Send tag=9 (our 294B RSA-2048 DER pubkey) under flag=1.
	if err := s.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagRsaPubKeyReq, s.cfg.RSAPubDER)); err != nil {
		return fmt.Errorf("ccmp initiator step5: %w", err)
	}

	// Step 6: Receive tag=10 (peer 294B RSA-2048 DER pubkey) under flag=1.
	mod, pt, err = s.readDecrypted()
	if err != nil {
		return fmt.Errorf("ccmp initiator step6: %w", err)
	}
	tlvs, err = DecodeEATLVs(pt)
	if err != nil {
		return fmt.Errorf("ccmp initiator step6 tlvs: %w", err)
	}
	var peerPub *rsa.PublicKey
	for _, t := range tlvs {
		if t.Tag == TagRsaPubKeyResp {
			s.PeerPubDER = t.Value
			peerPub, err = ParseRSAPublicKeyDER(t.Value)
			if err != nil {
				return fmt.Errorf("ccmp initiator peer pubkey: %w", err)
			}
		}
	}
	if peerPub == nil {
		return errors.New("ccmp initiator step6: missing tag=10 rsa pubkey")
	}

	// Step 7: Generate 16-byte random nonce R, send tag=13 (RSA-OAEP of R) under flag=1.
	nonceR := make([]byte, 16)
	if _, err := rand.Read(nonceR); err != nil {
		return err
	}
	encNonce, err := EncryptOAEPSHA256MGF1SHA1(peerPub, nonceR)
	if err != nil {
		return fmt.Errorf("ccmp initiator encrypt nonce: %w", err)
	}
	if err := s.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagNonceChallengeReq, encNonce)); err != nil {
		return fmt.Errorf("ccmp initiator step7: %w", err)
	}

	// Step 8: Receive tag=14 (RSA-OAEP of aesKey[0:32] || R[0:16]) under flag=1.
	mod, pt, err = s.readDecrypted()
	if err != nil {
		return fmt.Errorf("ccmp initiator step8: %w", err)
	}
	tlvs, err = DecodeEATLVs(pt)
	if err != nil {
		return fmt.Errorf("ccmp initiator step8 tlvs: %w", err)
	}
	var enc48 []byte
	for _, t := range tlvs {
		if t.Tag == TagSessionKeyChallenge {
			enc48 = t.Value
		}
	}
	if len(enc48) == 0 {
		return errors.New("ccmp initiator step8: missing tag=14 session key")
	}
	plain48, err := DecryptOAEPSHA256MGF1SHA1(s.cfg.RSAKey, enc48)
	if err != nil {
		return fmt.Errorf("ccmp initiator decrypt session key: %w", err)
	}
	if len(plain48) != 48 {
		return fmt.Errorf("ccmp initiator unexpected key payload len %d", len(plain48))
	}
	if !ConstantTimeEqual(plain48[32:48], nonceR) {
		return errors.New("ccmp initiator nonce verification mismatch")
	}

	s.aesKey = append([]byte(nil), plain48[:32]...)
	s.encFlag = EncSession
	return nil
}
