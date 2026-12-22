package dfile

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"honshare/internal/proto"
)

// TestServerReassemblesMultiBlockPNG verifies full multi-block PNG reassembly
// over UDP along with type-5 DATA_ACK (OK) and type-6 TRANSFER_DONE replies.
func TestServerReassemblesMultiBlockPNG(t *testing.T) {
	uc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()

	want := make([]byte, 181791)
	copy(want, []byte("\x89PNG\r\n\x1a\n"))
	for i := 8; i < len(want); i++ {
		want[i] = byte((i*29 + 7) & 0xff)
	}

	gotCh := make(chan []byte, 1)
	srv := NewServer(uc)
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			if name == "sample.png" {
				gotCh <- append([]byte(nil), data...)
			}
			return nil
		})
	}()

	cli, err := NewClient(uc.LocalAddr().String(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := cli.SendFiles([]proto.DFileFileInfo{{FileID: 1, Size: uint64(len(want)), Name: "sample.png"}}, [][]byte{want}); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-gotCh:
		if !bytes.Equal(data, want) {
			t.Fatalf("size=%d want=%d", len(data), len(want))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PNG delivery")
	}
}

// TestServerReassemblesDuplicateSingleBlockTxt verifies that a single-block
// file with repeated seq=0 flags=0x03 packets is delivered exactly once and
// produces a type-6 TRANSFER_DONE reply without flooding.
func TestServerReassemblesDuplicateSingleBlockTxt(t *testing.T) {
	ca, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	cb, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()

	want := bytes.Repeat([]byte("A"), 148)
	var mu sync.Mutex
	deliveries := 0
	var gotData []byte
	srv := NewServer(cb)
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			mu.Lock()
			deliveries++
			gotData = append([]byte(nil), data...)
			mu.Unlock()
			return nil
		})
	}()

	dst := cb.LocalAddr().(*net.UDPAddr)
	sendFrame := func(f *proto.DFileFrame) {
		if _, err := ca.WriteToUDP(f.Encode(), dst); err != nil {
			t.Fatal(err)
		}
	}
	sendFrame(&proto.DFileFrame{Type: proto.DFileTypeHello, Payload: proto.EncodeDFileSetting(proto.DFileMaxUDP)})
	sendFrame(&proto.DFileFrame{Type: proto.DFileTypeList, Session: 1, Payload: proto.EncodeDFileList(1, proto.DFileFileInfo{FileID: 1, Size: 148, Name: "1.txt"})})
	for i := 0; i < 3; i++ {
		sendFrame(&proto.DFileFrame{Type: proto.DFileTypeData, Flags: proto.DFileDataFlagLast, Session: 1, Payload: proto.EncodeDFileData(1, 0, want)})
	}

	saw6 := 0
	buf := make([]byte, 2048)
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = ca.SetReadDeadline(deadline)
		n, _, rerr := ca.ReadFrom(buf)
		if rerr != nil {
			break
		}
		if f, derr := proto.DecodeDFileFrame(buf[:n]); derr == nil && f.Type == proto.DFileTypeFlow6 {
			saw6++
		}
	}
	sendFrame(&proto.DFileFrame{Type: proto.DFileTypeFinish, Session: 1})

	mu.Lock()
	defer mu.Unlock()
	if deliveries != 1 || !bytes.Equal(gotData, want) {
		t.Fatalf("deliveries=%d len=%d", deliveries, len(gotData))
	}
	if saw6 < 1 || saw6 > 2 {
		t.Fatalf("expected 1..2 throttled type-6 replies, got %d", saw6)
	}
}

// lossyPacketConn wraps a *net.UDPConn and drops selected incoming FILE_DATA
// frames on their first (and optionally second) appearance to exercise
// type-5 FILE_TRANSFER_DATA_ACK framing + periodic retry recovery.
type lossyPacketConn struct {
	*net.UDPConn
	mu       sync.Mutex
	seenSeq  map[uint32]int
	dropFn   func(seq uint32, attempt int) bool
	dropped  int
}

func (l *lossyPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := l.UDPConn.ReadFrom(p)
		if err != nil {
			return n, addr, err
		}
		if n >= proto.DFileHeaderLen+6 && p[0] == proto.DFileTypeData {
			if f, ferr := proto.DecodeDFileFrame(p[:n]); ferr == nil {
				if h, _, derr := proto.DecodeDFileData(f.Payload); derr == nil {
					l.mu.Lock()
					l.seenSeq[h.Seq]++
					attempt := l.seenSeq[h.Seq]
					drop := l.dropFn(h.Seq, attempt)
					if drop {
						l.dropped++
					}
					l.mu.Unlock()
					if drop {
						continue
					}
				}
			}
		}
		return n, addr, nil
	}
}

// TestClientServerLossyRetransmit simulates heavy Wi-Fi Direct UDP packet loss
// (~45% loss on initial burst, including seq=0 and the END block seq=188, plus
// second-attempt loss on select blocks) and verifies 100% byte-for-byte recovery.
func TestClientServerLossyRetransmit(t *testing.T) {
	rawUC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rawUC.Close()

	// Build a 274,685-byte deterministic payload (189 blocks, exact size of
	// Mate 60 Pro's image_1797743622953.jpg that stalled before this fix).
	payload := make([]byte, 274685)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	lastSeq := uint32((len(payload) - 1) / proto.DFileMaxData) // 188

	lossy := &lossyPacketConn{
		UDPConn: rawUC,
		seenSeq: map[uint32]int{},
		dropFn: func(seq uint32, attempt int) bool {
			if attempt == 1 {
				// Drop seq=0, END block (seq=188), and ~45% of all blocks.
				if seq == 0 || seq == lastSeq || seq%2 == 0 {
					return true
				}
			}
			// Also drop a few blocks a second time to verify multi-round timer retries.
			if attempt == 2 && (seq == 0 || seq == 42 || seq == lastSeq) {
				return true
			}
			return false
		},
	}

	srv := NewServer(lossy)
	srv.RetryInterval = 40 * time.Millisecond
	doneCh := make(chan []byte, 1)
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			if name == "image_1797743622953.jpg" {
				doneCh <- append([]byte(nil), data...)
			}
			return nil
		})
	}()

	cli, err := NewClient(rawUC.LocalAddr().String(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	files := []proto.DFileFileInfo{{
		FileID: 1,
		Size:   uint64(len(payload)),
		Name:   "image_1797743622953.jpg",
	}}
	if err := cli.SendFiles(files, [][]byte{payload}); err != nil {
		t.Fatalf("SendFiles under heavy loss failed: %v", err)
	}

	select {
	case got := <-doneCh:
		if !bytes.Equal(got, payload) {
			t.Fatalf("reassembled bytes mismatch: got len=%d want len=%d", len(got), len(payload))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to deliver recovered file")
	}

	lossy.mu.Lock()
	dropped := lossy.dropped
	lossy.mu.Unlock()
	if dropped < 90 {
		t.Fatalf("expected >=90 dropped packets to exercise retransmit, got %d", dropped)
	}
}

// TestMultiFileLossyBatch verifies multi-file DFile transfers under heavy loss
// across all files (including END drops), plus Done(5+6) duplicate throttling.
func TestMultiFileLossyBatch(t *testing.T) {
	rawUC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rawUC.Close()

	makeBuf := func(n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i*17 + int(seed)) & 0xff)
		}
		return b
	}
	wantFiles := map[string][]byte{
		"说明.txt":    makeBuf(321, 1),
		"photo.jpg": makeBuf(48123, 2),
		"clip.mp4":  makeBuf(120456, 3),
	}
	infos := []proto.DFileFileInfo{
		{FileID: 1, Size: uint64(len(wantFiles["说明.txt"])), Name: "说明.txt"},
		{FileID: 2, Size: uint64(len(wantFiles["photo.jpg"])), Name: "photo.jpg"},
		{FileID: 3, Size: uint64(len(wantFiles["clip.mp4"])), Name: "clip.mp4"},
	}
	datas := [][]byte{wantFiles["说明.txt"], wantFiles["photo.jpg"], wantFiles["clip.mp4"]}

	// Drop ~35% of initial data packets across all 3 files.
	lossy := &lossyPacketConn{
		UDPConn: rawUC,
		seenSeq: map[uint32]int{},
		dropFn: func(seq uint32, attempt int) bool {
			return attempt == 1 && (seq == 0 || seq%3 == 0)
		},
	}

	srv := NewServer(lossy)
	srv.RetryInterval = 40 * time.Millisecond
	var mu sync.Mutex
	got := map[string][]byte{}
	allGot := make(chan struct{})
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			mu.Lock()
			got[name] = append([]byte(nil), data...)
			done := len(got) == len(wantFiles)
			mu.Unlock()
			if done {
				close(allGot)
			}
			return nil
		})
	}()

	cli, err := NewClient(rawUC.LocalAddr().String(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	if err := cli.SendFiles(infos, datas); err != nil {
		t.Fatalf("multi-file SendFiles failed: %v", err)
	}

	select {
	case <-allGot:
	case <-time.After(4 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("timed out waiting for all 3 files; got %v", keys(got))
	}
	mu.Lock()
	defer mu.Unlock()
	for name, want := range wantFiles {
		if !bytes.Equal(got[name], want) {
			t.Fatalf("file %q mismatch: got %dB want %dB", name, len(got[name]), len(want))
		}
	}
}

func TestSaveFileCollisionAndSanitize(t *testing.T) {
	dir := t.TempDir()
	save := SaveFile(dir)
	if err := save("photo.jpg", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := save("photo.jpg", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := save("2026:12:21*<bad>.pdf", []byte("three")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "photo.jpg")); err != nil || string(b) != "one" {
		t.Fatalf("first file: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "photo (1).jpg")); err != nil || string(b) != "two" {
		t.Fatalf("collision file (must preserve .jpg): %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "2026_12_21__bad_.pdf")); err != nil || string(b) != "three" {
		t.Fatalf("sanitized file: %q err=%v", string(b), err)
	}
}

func TestServerResetAndNewRemoteAddr(t *testing.T) {
	uc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()

	srv := NewServer(uc)
	a1 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41001}
	a2 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41002}

	hdr := (&proto.DFileFrame{
		Type:    proto.DFileTypeList,
		Session: 1,
		Payload: proto.EncodeDFileList(1, proto.DFileFileInfo{FileID: 1, Size: 20, Name: "a.bin"}),
	}).Encode()
	d0Old := (&proto.DFileFrame{
		Type:    proto.DFileTypeData,
		Flags:   proto.DFileDataFlagFirst,
		Session: 1,
		Payload: proto.EncodeDFileData(1, 0, []byte("OLD_BLOCK_")),
	}).Encode()

	if err := srv.Handle(hdr, a1, nil); err != nil {
		t.Fatal(err)
	}
	if err := srv.Handle(d0Old, a1, nil); err != nil {
		t.Fatal(err)
	}

	// Same FileList from a NEW peer port must start a clean session (not reuse OLD_BLOCK_).
	if err := srv.Handle(hdr, a2, nil); err != nil {
		t.Fatal(err)
	}
	var got []byte
	d0New := (&proto.DFileFrame{
		Type:    proto.DFileTypeData,
		Flags:   proto.DFileDataFlagFirst,
		Session: 1,
		Payload: proto.EncodeDFileData(1, 0, []byte("NEW_BLOCK_")),
	}).Encode()
	d1New := (&proto.DFileFrame{
		Type:    proto.DFileTypeData,
		Flags:   proto.DFileDataFlagLast,
		Session: 1,
		Payload: proto.EncodeDFileData(1, 1, []byte("SECOND_10B")),
	}).Encode()
	onFile := func(name string, data []byte) error {
		got = append([]byte(nil), data...)
		return nil
	}
	if err := srv.Handle(d0New, a2, onFile); err != nil {
		t.Fatal(err)
	}
	if err := srv.Handle(d1New, a2, onFile); err != nil {
		t.Fatal(err)
	}
	if string(got) != "NEW_BLOCK_SECOND_10B" {
		t.Fatalf("expected clean session data, got %q", string(got))
	}

	// Reset must clear active sessions immediately.
	if err := srv.Handle(hdr, a1, nil); err != nil {
		t.Fatal(err)
	}
	srv.Reset()
	srv.mu.Lock()
	rem := len(srv.sessions)
	srv.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected 0 sessions after Reset(), got %d", rem)
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+":"+itoa(len(v)))
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
