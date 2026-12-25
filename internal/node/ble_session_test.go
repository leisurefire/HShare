package node

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"honshare/internal/ccmp"
	"honshare/internal/dfile"
	"honshare/internal/proto"
	"honshare/internal/winrt"
)

type stubP2P struct {
	goIP string
}

func (s stubP2P) StartP2P(ssid, pass string) (*winrt.P2pInfo, error) {
	return &winrt.P2pInfo{
		SSID:       "DIRECT-hS-Test",
		Passphrase: "testpass12",
		GoIP:       s.goIP,
		P2pMac:     "02:00:00:00:00:03",
		Channel:    44,
		Freq:       5220,
		Status:     "Started(Success)",
	}, nil
}

func (s stubP2P) StopP2P() error { return nil }

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ch := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		ch <- c
	}()
	c1, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c2 := <-ch
	if c2 == nil {
		t.Fatal("accept failed")
	}
	return c1, c2
}

// buildHuaweiNegoReq builds a realistic Mate 60 Pro mod=4 cmd=1 payload (PeerIsHuawei=true).
func buildHuaweiNegoReq() []byte {
	ability := make([]byte, 0, 32)
	ability = append(ability, ccmp.EncodeEA(15)...)
	ability = append(ability, ccmp.EncodeEA(1)...)
	ability = append(ability, ccmp.EncodeEA(1)...)
	ability = append(ability, ccmp.EncodeEA(1)...)
	ability = append(ability, ccmp.EncodeEA(2)...)
	ability = append(ability, ccmp.EncodeEA(1)...)
	ability = append(ability, ccmp.EncodeEA(7)...)
	ability = append(ability, ccmp.EncodeEA(5220)...)
	ability = append(ability, ccmp.EncodeEA(12)...)
	ability = append(ability, ccmp.EncodeEA(8191)...)

	val := make([]byte, 0, 48)
	val = append(val, ccmp.EncodeEA(ccmp.ChannelIDP2P)...)
	val = append(val, ccmp.EncodeEATLV(ccmp.ChannelIDP2P, ability)...)
	return ccmp.EncodeResourceCmd(ccmp.ResCmdNegoReq, val)
}

func parseGcInfoPort(t *testing.T, gcInfo string) (string, int) {
	t.Helper()
	parts := strings.Split(gcInfo, "##")
	if len(parts) < 4 {
		t.Fatalf("bad gcInfo format: %q", gcInfo)
	}
	port, err := strconv.Atoi(parts[3])
	if err != nil || port <= 0 {
		t.Fatalf("bad gcInfo port in %q: %v", gcInfo, err)
	}
	return parts[0], port
}

// TestBLEIncomingPhoneToPC verifies the complete real-device Phone -> PC transfer flow:
// BLE GATT CCMP -> P2P GO info -> P2P TCP CCMP -> DTCP:Cmd + DTCP:Data -> DFile UDP -> Disconnect.
func TestBLEIncomingPhoneToPC(t *testing.T) {
	recvDir := t.TempDir()
	pcNode, err := New(Config{
		Nickname:            "TestPC",
		RequireDFileSession: true,
		TCPPort:             -1,
		UDPPort:             -1,
		DFilePort:           0, // will rebind to ephemeral below; let's bind ephemeral DFile!
		DTCPPort:            -1,
		ReceiveDir:          recvDir,
		AutoAccept:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Use ephemeral DFile port for isolated parallel test.
	pcDFile, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pcDFile.Close()
	pcNode.cfg.DFilePort = -1
	if err := pcNode.Start(); err != nil {
		t.Fatal(err)
	}
	defer pcNode.Stop()

	dfileUC := pcDFile.(*net.UDPConn)
	pcNode.dfileConn = dfileUC
	dfileSrv := dfile.NewServer(dfileUC)
	go func() { _ = dfileSrv.Serve(pcNode.onDFile) }()
	dfilePort := dfileUC.LocalAddr().(*net.UDPAddr).Port

	blePhone, blePC := tcpPair(t)
	defer blePhone.Close()
	defer blePC.Close()

	pcErrCh := make(chan error, 1)
	go func() {
		pcErrCh <- pcNode.runBLEIncomingSession(blePC, stubP2P{goIP: "127.0.0.1"})
	}()

	// --- Simulated Mate 60 Pro (Phone -> PC) ---
	phoneBLE, err := ccmp.NewSession(blePhone, ccmp.SessionConfig{
		LocalSummary: "1122334455AA",
		LocalBtMac:   "02:00:00:00:00:02",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := phoneBLE.HandshakeInitiator(); err != nil {
		t.Fatalf("phone ble handshake: %v", err)
	}
	if err := phoneBLE.Send(ccmp.ModResource, buildHuaweiNegoReq()); err != nil {
		t.Fatal(err)
	}
	mod, pt, err := phoneBLE.Recv()
	if err != nil || mod != ccmp.ModWifiP2p {
		t.Fatalf("phone expected ModWifiP2p gcInfo: mod=%d err=%v", mod, err)
	}
	cmd, gcInfo, err := ccmp.ParseP2pCmd(pt)
	if err != nil || cmd != ccmp.P2pCmdSendGcInfo {
		t.Fatalf("phone expected P2pCmdSendGcInfo: cmd=%d err=%v", cmd, err)
	}
	goIP, p2pPort := parseGcInfoPort(t, gcInfo)

	// Connect P2P TCP to PC.
	p2pConn, err := net.DialTimeout("tcp4", net.JoinHostPort(goIP, fmt.Sprint(p2pPort)), 5*time.Second)
	if err != nil {
		t.Fatalf("phone dial p2p tcp: %v", err)
	}
	defer p2pConn.Close()
	phoneP2P, err := ccmp.NewSession(p2pConn, ccmp.SessionConfig{
		LocalSummary: "1122334455AA",
		LocalBtMac:   "02:00:00:00:00:02",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := phoneP2P.HandshakeInitiator(); err != nil {
		t.Fatalf("phone p2p handshake: %v", err)
	}

	// Open DTCP:Cmd on PC.
	cmdPort, err := requestRemoteSocket(phoneP2P, nil, "DTCP:Cmd")
	if err != nil {
		t.Fatalf("phone request DTCP:Cmd: %v", err)
	}
	cmdConn, err := net.DialTimeout("tcp4", net.JoinHostPort(goIP, fmt.Sprint(cmdPort)), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cmdConn.Close()

	fileBytes := make([]byte, 65432)
	_, _ = rand.Read(fileBytes)
	fileName := "photo_test.png"

	tc := proto.NewDTCPTextConn(cmdConn)
	_, err = tc.RunDTCPSenderInteractive(proto.DTCPVersionPH, proto.DTCPSenderHooks{
		OnSession: func(wireSess string) error {
			dataPort, err := requestRemoteSocket(phoneP2P, nil, "DTCP:Data")
			if err != nil {
				return err
			}
			dc, err := net.DialTimeout("tcp4", net.JoinHostPort(goIP, fmt.Sprint(dataPort)), 5*time.Second)
			if err != nil {
				return err
			}
			defer dc.Close()
			prev := &proto.DTCPPreview{
				SessionID:     wireSess,
				TotalSize:     uint64(len(fileBytes)),
				ShareInfoType: proto.DTCPShareInfoTypeFile,
				PreviewType:   proto.DTCPPreviewTypeMedia,
				SenderName:    "Mate 60 Pro",
				Thumbnails:    [][]byte{{0xff, 0xd8, 0xff, 0xd9}},
				ImageNum:      1,
				Files:         []proto.DTCPPreviewFile{{FileName: fileName, DisplayName: fileName, Size: uint64(len(fileBytes)), MimeType: "image/*"}},
			}
			if err := proto.WriteDTCPPreview(dc, prev); err != nil {
				return err
			}
			_, err = proto.ReadDTCPHeaderImage(dc)
			return err
		},
		OnSendDFile: func() error {
			cli, err := dfile.NewClient(net.JoinHostPort(goIP, fmt.Sprint(dfilePort)), 1)
			if err != nil {
				return err
			}
			defer cli.Close()
			return cli.SendFiles(
				[]proto.DFileFileInfo{{FileID: 1, Size: uint64(len(fileBytes)), Name: fileName}},
				[][]byte{fileBytes},
			)
		},
	})
	if err != nil {
		t.Fatalf("phone DTCP sender: %v", err)
	}

	// Send P2P DisconnectReq and verify clean exit.
	_ = phoneP2P.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdDisconnectReq, ""))
	select {
	case err := <-pcErrCh:
		if err != nil {
			t.Fatalf("pc incoming session error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for pc incoming session to exit")
	}

	saved, err := os.ReadFile(filepath.Join(recvDir, fileName))
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	if !bytes.Equal(saved, fileBytes) {
		t.Fatalf("saved file mismatch: len %d vs %d", len(saved), len(fileBytes))
	}
}

// TestBLEOutgoingPCToPhone verifies the complete real-device PC -> Phone transfer flow:
// BLE GATT CCMP -> mod=33 cmd=9 -> mod=4 cmd=1 -> mod=33 cmd=3 -> P2P TCP CCMP ->
// DTCP:Cmd + DTCP:Data -> DFile UDP.
func TestBLEOutgoingPCToPhone(t *testing.T) {
	pcNode, err := New(Config{
		Nickname:  "TestPC",
		TCPPort:   -1,
		UDPPort:   -1,
		DFilePort: -1,
		DTCPPort:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pcNode.Start(); err != nil {
		t.Fatal(err)
	}
	defer pcNode.Stop()

	// Phone DFile UDP server on ephemeral loopback port.
	phoneDFilePC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer phoneDFilePC.Close()
	phoneDFilePort := phoneDFilePC.LocalAddr().(*net.UDPAddr).Port
	phoneGot := map[string][]byte{}
	phoneDFileDone := make(chan struct{}, 2)
	phoneSrv := dfile.NewServer(phoneDFilePC)
	go func() {
		_ = phoneSrv.Serve(func(name string, data []byte) error {
			phoneGot[name] = append([]byte(nil), data...)
			phoneDFileDone <- struct{}{}
			return nil
		})
	}()

	blePC, blePhone := tcpPair(t)
	defer blePC.Close()
	defer blePhone.Close()

	phoneErrCh := make(chan error, 1)
	var phonePreview *proto.DTCPPreview
	go func() {
		// --- Simulated Mate 60 Pro (PC -> Phone) ---
		phoneBLE, err := ccmp.NewSession(blePhone, ccmp.SessionConfig{
			LocalSummary: "1122334455AA",
			LocalBtMac:   "02:00:00:00:00:02",
		})
		if err != nil {
			phoneErrCh <- err
			return
		}
		if err := phoneBLE.HandshakeResponder(); err != nil {
			phoneErrCh <- fmt.Errorf("phone ble responder: %w", err)
			return
		}
		// Expect mod=33 cmd=9 (PC summary).
		mod, pt, err := phoneBLE.Recv()
		if err != nil || mod != ccmp.ModWifiP2p {
			phoneErrCh <- fmt.Errorf("phone expected cmd=9: mod=%d err=%v", mod, err)
			return
		}
		cmd, _, err := ccmp.ParseP2pCmd(pt)
		if err != nil || cmd != ccmp.P2pCmdSendPcSummary {
			phoneErrCh <- fmt.Errorf("phone expected P2pCmdSendPcSummary: cmd=%d err=%v", cmd, err)
			return
		}
		// Phone sends mod=4 cmd=1 (NegoReq).
		if err := phoneBLE.Send(ccmp.ModResource, buildHuaweiNegoReq()); err != nil {
			phoneErrCh <- err
			return
		}
		// Expect PC's mod=33 cmd=3 (GcInfo).
		mod, pt, err = phoneBLE.Recv()
		if err != nil || mod != ccmp.ModWifiP2p {
			phoneErrCh <- fmt.Errorf("phone expected GcInfo: mod=%d err=%v", mod, err)
			return
		}
		cmd, gcInfo, err := ccmp.ParseP2pCmd(pt)
		if err != nil || cmd != ccmp.P2pCmdSendGcInfo {
			phoneErrCh <- fmt.Errorf("phone expected SendGcInfo: cmd=%d err=%v", cmd, err)
			return
		}
		parts := strings.Split(gcInfo, "##")
		p2pPort, _ := strconv.Atoi(parts[3])

		// Dial PC's P2P TCP and act as P2P CCMP Responder!
		p2pConn, err := net.DialTimeout("tcp4", net.JoinHostPort(parts[0], fmt.Sprint(p2pPort)), 5*time.Second)
		if err != nil {
			phoneErrCh <- err
			return
		}
		defer p2pConn.Close()
		phoneP2P, err := ccmp.NewSession(p2pConn, ccmp.SessionConfig{
			LocalSummary: "1122334455AA",
			LocalBtMac:   "02:00:00:00:00:02",
		})
		if err != nil {
			phoneErrCh <- err
			return
		}
		if err := phoneP2P.HandshakeResponder(); err != nil {
			phoneErrCh <- fmt.Errorf("phone p2p responder: %w", err)
			return
		}

		// Handle SocketCreateReq("DTCP:Cmd") and SocketCreateReq("DTCP:Data").
		prevCh := make(chan *proto.DTCPPreview, 1)
		dtcpErr := make(chan error, 1)
		for {
			mod, pt, err := phoneP2P.Recv()
			if err != nil {
				break
			}
			if mod == ccmp.ModResource {
				cmd, val, err := ccmp.ParseResourceCmd(pt)
				if err != nil || cmd != ccmp.ResCmdSocketCreateReq {
					continue
				}
				req, err := ccmp.ParseSocketCreateReq(val)
				if err != nil {
					continue
				}
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					phoneErrCh <- err
					return
				}
				port := ln.Addr().(*net.TCPAddr).Port
				_ = phoneP2P.Send(ccmp.ModResource, ccmp.EncodeSocketCreateResp(ccmp.SocketCreateResp{
					Result: 0, Port: uint32(port), BusinessID: req.BusinessID, BusinessType: req.BusinessType, Tag: req.Tag, ChannelID: req.ChannelID,
				}))
				if req.Tag == "DTCP:Cmd" {
					go func(l net.Listener) {
						defer l.Close()
						c, err := l.Accept()
						if err != nil {
							dtcpErr <- err
							return
						}
						defer c.Close()
						tc := proto.NewDTCPTextConn(c)
						_, err = tc.RunDTCPReceiverInteractive(proto.DTCPVersionPH, "941712667", proto.DTCPReceiverHooks{
							WaitPreview: func() error {
								phonePreview = <-prevCh
								return nil
							},
						})
						dtcpErr <- err
					}(ln)
				} else if req.Tag == "DTCP:Data" {
					go func(l net.Listener) {
						defer l.Close()
						c, err := l.Accept()
						if err != nil {
							return
						}
						defer c.Close()
						p, err := proto.ReadDTCPPreview(c)
						if err == nil {
							_ = proto.WriteDTCPHeaderImage(c, []byte{0xff, 0xd8, 0xff, 0xd9})
							prevCh <- p
						}
					}(ln)
				}
			} else if mod == ccmp.ModWifiP2p {
				cmd, _, _ := ccmp.ParseP2pCmd(pt)
				if cmd == ccmp.P2pCmdDisconnectReq {
					_ = phoneP2P.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdDisconnectResp, ""))
					break
				}
			}
		}
		phoneErrCh <- <-dtcpErr
	}()

	txtBytes := []byte("Hello Mate 60 Pro from honshare!")
	binBytes := make([]byte, 32768)
	_, _ = rand.Read(binBytes)

	peer := proto.DeviceInfo{
		Summary:    "1122334455AA",
		BLESummary: "1122334455AA",
		Nickname:   "Mate 60 Pro",
		IsHuawei:   true,
		DFilePort:  phoneDFilePort,
	}
	previewFiles := []proto.DTCPPreviewFile{
		{FileName: "1.txt", DisplayName: "1.txt", Size: uint64(len(txtBytes)), MimeType: "notMedia"},
		{FileName: "blob.bin", DisplayName: "blob.bin", Size: uint64(len(binBytes)), MimeType: "notMedia"},
	}
	dfileInfos := []proto.DFileFileInfo{
		{FileID: 1, Size: uint64(len(txtBytes)), Name: "1.txt"},
		{FileID: 2, Size: uint64(len(binBytes)), Name: "blob.bin"},
	}
	pcNode.addTask(TaskInfo{ID: "s1", Dir: "send", Peer: peer.Summary, State: "pending"})

	if err := pcNode.runBLEOutgoingSession(
		peer, "s1", blePC, stubP2P{goIP: "127.0.0.1"},
		previewFiles, dfileInfos, []dfile.Source{{Data: txtBytes}, {Data: binBytes}}, int64(len(txtBytes)+len(binBytes)),
	); err != nil {
		t.Fatalf("runBLEOutgoingSession: %v", err)
	}
	if err := <-phoneErrCh; err != nil {
		t.Fatalf("simulated phone error: %v", err)
	}
	if phonePreview == nil || phonePreview.SessionID != "-941712667" || len(phonePreview.Files) != 2 {
		t.Fatalf("unexpected preview received by phone: %+v", phonePreview)
	}
	if !bytes.Equal(phoneGot["1.txt"], txtBytes) || !bytes.Equal(phoneGot["blob.bin"], binBytes) {
		t.Fatalf("received file mismatch: 1.txt=%d blob.bin=%d", len(phoneGot["1.txt"]), len(phoneGot["blob.bin"]))
	}
}

type stubP2PGCFallback struct {
	connectedSSID string
	disconnected  bool
}

func (s *stubP2PGCFallback) StartP2P(ssid, pass string) (*winrt.P2pInfo, error) {
	return nil, fmt.Errorf("hosted network unsupported on this adapter")
}

func (s *stubP2PGCFallback) StopP2P() error { return nil }

func (s *stubP2PGCFallback) ConnectGC(ssid, pass string, freq int) (*winrt.P2pGCInfo, error) {
	s.connectedSSID = ssid
	return &winrt.P2pGCInfo{SSID: ssid, LocalIP: "127.0.0.1"}, nil
}

func (s *stubP2PGCFallback) DisconnectGC() error {
	s.disconnected = true
	return nil
}

// TestBLEOutgoingPCAsGCFallback verifies that when StartP2P fails (both WFD GO and
// Mobile Hotspot unavailable), the PC falls back to PC-as-GC (role=2), receives
// the peer's GO credentials, joins via ConnectGC, and completes the transfer.
func TestBLEOutgoingPCAsGCFallback(t *testing.T) {
	pcNode, err := New(Config{
		Nickname:   "NoAPPC",
		TCPPort:    -1,
		UDPPort:    -1,
		DFilePort:  -1,
		DTCPPort:   -1,
		ReceiveDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pcNode.Start(); err != nil {
		t.Fatal(err)
	}
	defer pcNode.Stop()

	phoneGot := map[string][]byte{}
	phoneDFile, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer phoneDFile.Close()
	phoneDFilePort := phoneDFile.LocalAddr().(*net.UDPAddr).Port
	srv := dfile.NewServer(phoneDFile)
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			phoneGot[name] = append([]byte(nil), data...)
			return nil
		})
	}()

	// Phone acts as GO TCP listener.
	phoneGoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer phoneGoLn.Close()
	phoneGoPort := phoneGoLn.Addr().(*net.TCPAddr).Port

	blePC, blePhone := tcpPair(t)
	defer blePhone.Close()

	phoneErrCh := make(chan error, 1)
	go func() {
		phoneBLE, err := ccmp.NewSession(blePhone, ccmp.SessionConfig{
			LocalSummary: "AABBCCDDEEFF",
			LocalBtMac:   "02:00:00:00:00:09",
		})
		if err != nil {
			phoneErrCh <- err
			return
		}
		if err := phoneBLE.HandshakeResponder(); err != nil {
			phoneErrCh <- err
			return
		}
		// Read PC summary.
		if _, _, err := phoneBLE.Recv(); err != nil {
			phoneErrCh <- err
			return
		}
		// Phone sends NegoReq (CanBeGO=true, CanBeGC=true).
		if err := phoneBLE.Send(ccmp.ModResource, buildHuaweiNegoReq()); err != nil {
			phoneErrCh <- err
			return
		}
		// Expect PC's NegoResp with role=GC (2) because PC failed StartP2P.
		mod, pt, err := phoneBLE.Recv()
		if err != nil || mod != ccmp.ModResource {
			phoneErrCh <- fmt.Errorf("expected NegoResp(GC): mod=%d err=%v", mod, err)
			return
		}
		cmd, _, err := ccmp.ParseResourceCmd(pt)
		if err != nil || cmd != ccmp.ResCmdNegoResp {
			phoneErrCh <- fmt.Errorf("expected ResCmdNegoResp: cmd=%d err=%v", cmd, err)
			return
		}
		// Phone sends its own GO credentials so PC joins as GC.
		gcText := ccmp.FormatGcInfoHonor("127.0.0.1", "DIRECT-PhoneGO", "02:00:00:00:00:09", "phonepass99", 5180, phoneGoPort)
		if err := phoneBLE.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdSendGcInfo, gcText)); err != nil {
			phoneErrCh <- err
			return
		}

		// Accept PC's GC TCP connection on phone's GO listener.
		p2pConn, err := acceptWithTimeout(phoneGoLn, 5*time.Second)
		if err != nil {
			phoneErrCh <- fmt.Errorf("phone go accept: %w", err)
			return
		}
		defer p2pConn.Close()
		phoneP2P, err := ccmp.NewSession(p2pConn, ccmp.SessionConfig{
			LocalSummary: "AABBCCDDEEFF",
			LocalBtMac:   "02:00:00:00:00:09",
		})
		if err != nil {
			phoneErrCh <- err
			return
		}
		if err := phoneP2P.HandshakeResponder(); err != nil {
			phoneErrCh <- err
			return
		}

		prevCh := make(chan *proto.DTCPPreview, 1)
		dtcpErr := make(chan error, 1)
		for {
			mod, pt, err := phoneP2P.Recv()
			if err != nil {
				break
			}
			if mod == ccmp.ModResource {
				cmd, val, err := ccmp.ParseResourceCmd(pt)
				if err != nil || cmd != ccmp.ResCmdSocketCreateReq {
					continue
				}
				req, err := ccmp.ParseSocketCreateReq(val)
				if err != nil {
					continue
				}
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					phoneErrCh <- err
					return
				}
				port := ln.Addr().(*net.TCPAddr).Port
				_ = phoneP2P.Send(ccmp.ModResource, ccmp.EncodeSocketCreateResp(ccmp.SocketCreateResp{
					Result: 0, Port: uint32(port), BusinessID: req.BusinessID, BusinessType: req.BusinessType, Tag: req.Tag, ChannelID: req.ChannelID,
				}))
				if req.Tag == "DTCP:Cmd" {
					go func(l net.Listener) {
						defer l.Close()
						c, err := l.Accept()
						if err != nil {
							dtcpErr <- err
							return
						}
						defer c.Close()
						tc := proto.NewDTCPTextConn(c)
						_, err = tc.RunDTCPReceiverInteractive(proto.DTCPVersionPH, "777888999", proto.DTCPReceiverHooks{
							WaitPreview: func() error {
								<-prevCh
								return nil
							},
						})
						dtcpErr <- err
					}(ln)
				} else if req.Tag == "DTCP:Data" {
					go func(l net.Listener) {
						defer l.Close()
						c, err := l.Accept()
						if err != nil {
							return
						}
						defer c.Close()
						p, err := proto.ReadDTCPPreview(c)
						if err == nil {
							_ = proto.WriteDTCPHeaderImage(c, []byte{0xff, 0xd8, 0xff, 0xd9})
							prevCh <- p
						}
					}(ln)
				}
			} else if mod == ccmp.ModWifiP2p {
				cmd, _, _ := ccmp.ParseP2pCmd(pt)
				if cmd == ccmp.P2pCmdDisconnectReq {
					_ = phoneP2P.Send(ccmp.ModWifiP2p, ccmp.EncodeP2pCmd(ccmp.P2pCmdDisconnectResp, ""))
					break
				}
			}
		}
		phoneErrCh <- <-dtcpErr
	}()

	payload := []byte("GC fallback payload works!")
	peer := proto.DeviceInfo{
		Summary:    "AABBCCDDEEFF",
		BLESummary: "AABBCCDDEEFF",
		Nickname:   "Honor Phone",
		DFilePort:  phoneDFilePort,
	}
	gcStub := &stubP2PGCFallback{}
	pcNode.addTask(TaskInfo{ID: "s-gc", Dir: "send", Peer: peer.Summary, State: "pending"})
	if err := pcNode.runBLEOutgoingSession(
		peer, "s-gc", blePC, gcStub,
		[]proto.DTCPPreviewFile{{FileName: "gc.txt", DisplayName: "gc.txt", Size: uint64(len(payload)), MimeType: "notMedia"}},
		[]proto.DFileFileInfo{{FileID: 1, Size: uint64(len(payload)), Name: "gc.txt"}},
		[]dfile.Source{{Data: payload}},
		int64(len(payload)),
	); err != nil {
		t.Fatalf("runBLEOutgoingSession GC fallback: %v", err)
	}
	if err := <-phoneErrCh; err != nil {
		t.Fatalf("simulated phone GO error: %v", err)
	}
	if gcStub.connectedSSID != "DIRECT-PhoneGO" || !gcStub.disconnected {
		t.Fatalf("expected GC connect+disconnect to DIRECT-PhoneGO, got ssid=%q disconnected=%v", gcStub.connectedSSID, gcStub.disconnected)
	}
	if !bytes.Equal(phoneGot["gc.txt"], payload) {
		t.Fatalf("GC fallback file mismatch: got %q", string(phoneGot["gc.txt"]))
	}
}

func TestFindSameLANPeer(t *testing.T) {
	n, err := New(Config{Nickname: "PC", TCPPort: -1, UDPPort: -1, DFilePort: -1, DTCPPort: -1, ReceiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	blePeer := proto.DeviceInfo{
		Summary:    "112233445566",
		BLESummary: "112233445566",
		Nickname:   "Magic7",
		BLEAddr:    "AA:BB:CC:DD:EE:FF",
	}
	if _, ok := n.findSameLANPeer(blePeer); ok {
		t.Fatal("expected no LAN match when table is empty")
	}
	// Add a LAN peer on an unreachable external subnet — must NOT match.
	n.table.Upsert(proto.DeviceInfo{
		Summary:   "112233445566",
		Nickname:  "Magic7",
		IP:        "198.51.100.42",
		DTCPPort:  57849,
		DFilePort: 63127,
	})
	if _, ok := n.findSameLANPeer(blePeer); ok {
		t.Fatal("expected non-local subnet IP not to match same-LAN fast-path")
	}
	// Replace with loopback LAN peer — MUST match.
	n.table.Upsert(proto.DeviceInfo{
		Summary:   "112233445566",
		Nickname:  "Magic7",
		IP:        "127.0.0.1",
		DTCPPort:  57849,
		DFilePort: 63127,
	})
	got, ok := n.findSameLANPeer(blePeer)
	if !ok || got.IP != "127.0.0.1" || got.DTCPPort != 57849 {
		t.Fatalf("expected loopback same-LAN match, got ok=%v peer=%+v", ok, got)
	}
}

func TestSameNameIsNotSameLANIdentity(t *testing.T) {
	n := &Node{table: proto.NewDeviceTable(time.Minute)}
	ble := proto.DeviceInfo{Summary: "ble", BLESummary: "ble", Nickname: "Phone", BLEAddr: "AA:BB:CC:DD:EE:FF"}
	lan := proto.DeviceInfo{Summary: "lan", Nickname: "Phone", IP: "127.0.0.1", DTCPPort: 1, DFilePort: 2}
	n.table.Upsert(ble)
	n.table.Upsert(lan)
	if len(n.table.List()) != 2 {
		t.Fatal("merged devices by name")
	}
	if _, ok := n.findSameLANPeer(ble); ok {
		t.Fatal("routed by name")
	}
	lan.Summary = ble.Summary
	ble.DeviceHash, lan.DeviceHash = "aa", "bb"
	if samePeerIdentity(ble, lan) {
		t.Fatal("ignored conflicting device hashes")
	}
	ble.DeviceHash = ""
	for _, id := range []string{"one", "two"} {
		lan.UDID = id
		lan.DeviceHash = id
		n.table.Upsert(lan)
	}
	if _, ok := n.findSameLANPeer(ble); ok {
		t.Fatal("routed to an ambiguous peer")
	}
}

func TestDriverEligibility(t *testing.T) {
	for _, vendor := range []string{"Intel", "Realtek", "Qualcomm", "MediaTek"} {
		n := &Node{radio: winrt.AdapterInfo{RadioVendor: vendor, IntelIoctlAvailable: true, RealtekIoctlAvailable: true, QualcommHciAvailable: true, MediaTekIoctlAvailable: true}}
		info := n.BLEInfo()
		for key, want := range map[string]string{"intel_ioctl_available": "Intel", "realtek_ioctl_available": "Realtek", "qualcomm_hci_available": "Qualcomm", "mediatek_ioctl_available": "MediaTek", "realtek_available": "DLL"} {
			if info[key] != (vendor == want) {
				t.Fatalf("%s %s = %v", vendor, key, info[key])
			}
		}
		n.radio.RealtekDllAvailable = true
		if n.BLEInfo()["realtek_available"] != (vendor == "Realtek") {
			t.Fatalf("DLL eligibility for %s", vendor)
		}
	}
}
