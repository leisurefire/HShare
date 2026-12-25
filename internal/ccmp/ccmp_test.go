package ccmp

import (
	"bytes"
	"encoding/hex"
	"net"
	"testing"
)

func TestEAVarintAndCRC(t *testing.T) {
	cases := []struct {
		v   uint32
		hex string
	}{
		{0, "80"},
		{1, "81"},
		{4, "84"},
		{33, "a1"},
		{158, "1e81"},
		{256, "0082"},
		{294, "2682"},
		{5220, "64a8"},
	}
	for _, tc := range cases {
		got := EncodeEA(tc.v)
		if hex.EncodeToString(got) != tc.hex {
			t.Fatalf("EncodeEA(%d) = %x, want %s", tc.v, got, tc.hex)
		}
		v, n, err := DecodeEA(got)
		if err != nil || n != len(got) || v != tc.v {
			t.Fatalf("DecodeEA(%x) = (%d,%d,%v), want %d", got, v, n, err, tc.v)
		}
	}
}

func TestOAEPSHA256MGF1SHA1RoundTrip(t *testing.T) {
	priv, pubDER, err := GenerateRSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if len(pubDER) != 294 {
		t.Fatalf("unexpected RSA-2048 SPKI DER len %d (want 294)", len(pubDER))
	}
	pub, err := ParseRSAPublicKeyDER(pubDER)
	if err != nil {
		t.Fatal(err)
	}
	msg := make([]byte, 48)
	for i := range msg {
		msg[i] = byte(i * 7)
	}
	ct, err := EncryptOAEPSHA256MGF1SHA1(pub, msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(ct) != 256 {
		t.Fatalf("ciphertext len=%d, want 256", len(ct))
	}
	pt, err := DecryptOAEPSHA256MGF1SHA1(priv, ct)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pt, msg) {
		t.Fatalf("roundtrip mismatch")
	}
}

func TestCFBandSessionCryptoRoundTrip(t *testing.T) {
	pt := []byte("hello real honor share ccmp")
	hdr, ct, err := EncryptCFB(pt)
	if err != nil {
		t.Fatal(err)
	}
	f := PackFrame(ModControl, hdr, ct)
	rf, n, err := UnpackFrame(f)
	if err != nil || n != len(f) {
		t.Fatalf("UnpackFrame: %v (%d/%d)", err, n, len(f))
	}
	got, err := DecryptCFB(rf.EncMeta, rf.Payload)
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("DecryptCFB: %v %q", err, got)
	}

	key32 := bytes.Repeat([]byte{0x42}, 32)
	hdr2, ct2, err := EncryptSession(key32, pt)
	if err != nil {
		t.Fatal(err)
	}
	f2 := PackFrame(ModWifiP2p, hdr2, ct2)
	rf2, _, err := UnpackFrame(f2)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := DecryptSession(key32, rf2.EncMeta, rf2.Payload)
	if err != nil || !bytes.Equal(got2, pt) {
		t.Fatalf("DecryptSession: %v %q", err, got2)
	}
}

func TestSessionLoopbackAndCommands(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accCh := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accCh <- c
	}()

	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2 := <-accCh
	if c2 == nil {
		t.Fatal("accept failed")
	}
	defer c2.Close()

	initSess, err := NewSession(c1, SessionConfig{
		LocalSummary: "7E91A9A914DD",
		LocalBtMac:   "02:00:00:00:00:01",
	})
	if err != nil {
		t.Fatal(err)
	}
	respSess, err := NewSession(c2, SessionConfig{
		LocalSummary: "1122334455AA",
		LocalBtMac:   "02:00:00:00:00:02",
	})
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := respSess.HandshakeResponder(); err != nil {
			errCh <- err
			return
		}
		// Receive SocketCreateReq from initiator and reply with port 57849.
		mod, pt, err := respSess.Recv()
		if err != nil {
			errCh <- err
			return
		}
		if mod != ModResource {
			errCh <- err
			return
		}
		cmd, val, err := ParseResourceCmd(pt)
		if err != nil || cmd != ResCmdSocketCreateReq {
			errCh <- err
			return
		}
		req, err := ParseSocketCreateReq(val)
		if err != nil || req.Tag != "DTCP:Cmd" {
			errCh <- err
			return
		}
		errCh <- respSess.Send(ModResource, EncodeSocketCreateResp(SocketCreateResp{
			Result: 0, Port: 57849, BusinessID: req.BusinessID, BusinessType: req.BusinessType, Tag: req.Tag, ChannelID: req.ChannelID,
		}))
	}()

	if err := initSess.HandshakeInitiator(); err != nil {
		t.Fatalf("HandshakeInitiator: %v", err)
	}
	if initSess.PeerSummary != "1122334455AA" {
		t.Fatalf("PeerSummary=%q", initSess.PeerSummary)
	}

	// Send SocketCreateReq for DTCP:Cmd.
	if err := initSess.Send(ModResource, EncodeSocketCreateReq(SocketCreateReq{Tag: "DTCP:Cmd"})); err != nil {
		t.Fatal(err)
	}
	mod, pt, err := initSess.Recv()
	if err != nil {
		t.Fatalf("Recv resp: %v", err)
	}
	if mod != ModResource {
		t.Fatalf("expected ModResource, got %d", mod)
	}
	cmd, val, err := ParseResourceCmd(pt)
	if err != nil || cmd != ResCmdSocketCreateResp {
		t.Fatalf("ParseResourceCmd: cmd=%d err=%v", cmd, err)
	}
	rsp, err := ParseSocketCreateResp(val)
	if err != nil || rsp.Port != 57849 || rsp.Tag != "DTCP:Cmd" {
		t.Fatalf("unexpected SocketCreateResp: %+v err=%v", rsp, err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("responder err: %v", err)
	}
	if !bytes.Equal(initSess.AESKey(), respSess.AESKey()) {
		t.Fatal("derived session AES keys do not match")
	}
}

// TestHandshakeResponderSequentialHuawei verifies that HandshakeResponder accepts
// sequential single-TLV handshake frames (tag=1, tag=3, tag=5 in separate
// frames, followed by v>=4 RSA-OAEP exchange) as well as legacy v<4 CFB completion.
func TestHandshakeResponderSequentialHuawei(t *testing.T) {
	t.Run("sequential_v4", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		respSess, err := NewSession(c2, SessionConfig{
			LocalSummary: "7E91A9A914DD",
			LocalBtMac:   "02:00:00:00:00:01",
		})
		if err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- respSess.HandshakeResponder()
		}()

		priv, pubDER, err := GenerateRSAKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		clientSess, err := NewSession(c1, SessionConfig{
			LocalSummary: "1122334455AA",
			LocalBtMac:   "02:00:00:00:00:02",
			RSAKey:       priv,
			RSAPubDER:    pubDER,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Send tag=1, tag=3, tag=5 as three separate frames (sequential Huawei Share style).
		if err := clientSess.sendWithFlag(ModControl, EncPlain, EncodeEATLV(TagVersionReq, []byte{0x04})); err != nil {
			t.Fatal(err)
		}
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read tag=2: %v", err)
		}
		if err := clientSess.sendWithFlag(ModControl, EncPlain, EncodeEATLV(TagSummaryReq, []byte("1122334455AA"))); err != nil {
			t.Fatal(err)
		}
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read tag=4: %v", err)
		}
		if err := clientSess.sendWithFlag(ModControl, EncPlain, EncodeEATLV(TagEncryptFlagReq, []byte{0x02})); err != nil {
			t.Fatal(err)
		}
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read tag=6: %v", err)
		}
		// Modern v4 continues with tag=11, tag=9, tag=13.
		if err := clientSess.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagSupportedVerReq, []byte{0x04})); err != nil {
			t.Fatal(err)
		}
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read tag=12: %v", err)
		}
		if err := clientSess.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagRsaPubKeyReq, pubDER)); err != nil {
			t.Fatal(err)
		}
		_, pt10, err := clientSess.readDecrypted()
		if err != nil {
			t.Fatalf("read tag=10: %v", err)
		}
		tlvs10, _ := DecodeEATLVs(pt10)
		peerPub, err := ParseRSAPublicKeyDER(tlvs10[0].Value)
		if err != nil {
			t.Fatalf("parse peer pub: %v", err)
		}
		nonce := bytes.Repeat([]byte{0xAB}, 16)
		encNonce, err := EncryptOAEPSHA256MGF1SHA1(peerPub, nonce)
		if err != nil {
			t.Fatal(err)
		}
		if err := clientSess.sendWithFlag(ModControl, EncCFB, EncodeEATLV(TagNonceChallengeReq, encNonce)); err != nil {
			t.Fatal(err)
		}
		_, pt14, err := clientSess.readDecrypted()
		if err != nil {
			t.Fatalf("read tag=14: %v", err)
		}
		tlvs14, _ := DecodeEATLVs(pt14)
		plain48, err := DecryptOAEPSHA256MGF1SHA1(priv, tlvs14[0].Value)
		if err != nil || len(plain48) != 48 || !bytes.Equal(plain48[32:], nonce) {
			t.Fatalf("decrypt tag=14 failed: err=%v len=%d", err, len(plain48))
		}
		clientSess.aesKey = plain48[:32]
		clientSess.encFlag = EncSession
		// Drain responder's trailing TagBtMacReq.
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read btmac: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("responder err: %v", err)
		}
		if !bytes.Equal(clientSess.AESKey(), respSess.AESKey()) {
			t.Fatal("session keys mismatch")
		}
	})

	t.Run("legacy_v3", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		respSess, err := NewSession(c2, SessionConfig{
			LocalSummary: "7E91A9A914DD",
			LocalBtMac:   "02:00:00:00:00:01",
		})
		if err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- respSess.HandshakeResponder()
		}()

		clientSess, err := NewSession(c1, SessionConfig{LocalSummary: "1122334455AA"})
		if err != nil {
			t.Fatal(err)
		}
		req := append(EncodeEATLV(TagVersionReq, []byte{0x03}), EncodeEATLV(TagSummaryReq, []byte("1122334455AA"))...)
		req = append(req, EncodeEATLV(TagEncryptFlagReq, []byte{0x00})...)
		if err := clientSess.sendWithFlag(ModControl, EncPlain, req); err != nil {
			t.Fatal(err)
		}
		if _, _, err := clientSess.readDecrypted(); err != nil {
			t.Fatalf("read v3 resp: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("v3 responder err: %v", err)
		}
		if respSess.PeerVersion != 3 || respSess.encFlag != EncCFB {
			t.Fatalf("unexpected v3 state: ver=%d encFlag=%d", respSess.PeerVersion, respSess.encFlag)
		}
	})
}

func TestParseNegoReqRealMate60Pro(t *testing.T) {
	// Anonymized Mate 60 Pro CCMP v5 CMD_DATA_CHANNEL_NEGOTIATION_REQ payload.
	raw, err := hex.DecodeString("e56d15868383b08e808f81818082808381848186818c7fbf857f838764a889808b808a80918192808d0d1122334455aa45423937393680")
	if err != nil {
		t.Fatal(err)
	}
	ab, err := ParseNegoReq(raw)
	if err != nil {
		t.Fatalf("ParseNegoReq failed: %v", err)
	}
	if ab.BusinessID != 101 || ab.BusinessType != 101101 || ab.ReqChannel != ChannelIDP2P {
		t.Fatalf("unexpected header: bizId=%d bizType=%d reqCh=%d", ab.BusinessID, ab.BusinessType, ab.ReqChannel)
	}
	if !ab.PeerIsHuawei || !ab.Supports5G || !ab.Supports5GP2 || !ab.SupportsRSDB {
		t.Fatalf("unexpected capabilities: %+v", ab)
	}
	if ab.APFreq != 5220 {
		t.Fatalf("APFreq=%d, want 5220", ab.APFreq)
	}
	if ab.PeerBLESummary != "1122334455AA" {
		t.Fatalf("PeerBLESummary=%q, want 1122334455AA", ab.PeerBLESummary)
	}
}

func TestParseGcInfoHuaweiAndHonor(t *testing.T) {
	hw := FormatGcInfoHuawei("192.168.49.1", "DIRECT-AB-Phone", "AA:BB:CC:DD:EE:FF", "pass1234", 5180, 57849)
	gotHw, err := ParseGcInfo(hw)
	if err != nil {
		t.Fatalf("ParseGcInfo(hw): %v", err)
	}
	if gotHw.GoIP != "192.168.49.1" || gotHw.SSID != "DIRECT-AB-Phone" || gotHw.P2pMac != "aa:bb:cc:dd:ee:ff" ||
		gotHw.Passphrase != "pass1234" || gotHw.Freq != 5180 || gotHw.TCPPort != 57849 || gotHw.HonorFormat {
		t.Fatalf("unexpected hw GcInfo: %+v", gotHw)
	}

	hn := FormatGcInfoHonor("192.168.49.1", "DIRECT-HN-Magic", "11:22:33:44:55:66", "honorpass", 5220, 49152)
	gotHn, err := ParseGcInfo(hn)
	if err != nil {
		t.Fatalf("ParseGcInfo(hn): %v", err)
	}
	if gotHn.GoIP != "192.168.49.1" || gotHn.SSID != "DIRECT-HN-Magic" || gotHn.P2pMac != "11:22:33:44:55:66" ||
		gotHn.Passphrase != "honorpass" || gotHn.Freq != 5220 || gotHn.TCPPort != 49152 || !gotHn.HonorFormat {
		t.Fatalf("unexpected honor GcInfo: %+v", gotHn)
	}
}
