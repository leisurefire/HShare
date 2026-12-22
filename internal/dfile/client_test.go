package dfile

import (
	"bytes"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"honshare/internal/proto"
)

// TestClientServerRoundTrip runs the DFile client against the DFile server
// over loopback UDP and verifies multi-file delivery including empty, 1B,
// boundary-size, and 181KB files.
func TestClientServerRoundTrip(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	uc := pc.(*net.UDPConn)
	srv := NewServer(uc)
	var mu sync.Mutex
	got := map[string][]byte{}
	go func() {
		_ = srv.Serve(func(name string, data []byte) error {
			mu.Lock()
			got[name] = append([]byte(nil), data...)
			mu.Unlock()
			return nil
		})
	}()
	addr := uc.LocalAddr().String()
	cli, err := NewClient(addr, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	sizes := []int{0, 1, 1458, 1459, 181791}
	var files []proto.DFileFileInfo
	var data [][]byte
	for i, sz := range sizes {
		d := make([]byte, sz)
		_, _ = rand.Read(d)
		name := "file" + string(rune('a'+i)) + ".bin"
		files = append(files, proto.DFileFileInfo{FileID: uint16(i + 1), Size: uint64(sz), Name: name})
		data = append(data, d)
	}
	if err := cli.SendFiles(files, data); err != nil {
		t.Fatalf("send: %v", err)
	}
	for i := 0; i < 200; i++ {
		srv.mu.Lock()
		n := len(srv.sessions)
		srv.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, f := range files {
		b, ok := got[f.Name]
		if !ok {
			t.Fatalf("missing %s; got %v", f.Name, keys(got))
		}
		if !bytes.Equal(b, data[i]) {
			t.Fatalf("content mismatch for %s (len %d vs %d)", f.Name, len(b), len(data[i]))
		}
	}
}

// TestServerOutOfOrderAndDuplicate verifies out-of-order delivery, duplicate blocks,
// and missing-block type-5 ACK recovery.
func TestServerOutOfOrderAndDuplicate(t *testing.T) {
	ca, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer ca.Close()
	cb, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer cb.Close()

	srv := NewServer(cb)
	doneCh := make(chan []byte, 1)
	go srv.Serve(func(name string, data []byte) error {
		doneCh <- append([]byte(nil), data...)
		return nil
	})

	want := make([]byte, proto.DFileMaxData*3+100)
	_, _ = rand.Read(want)
	info := proto.DFileFileInfo{FileID: 1, Size: uint64(len(want)), Name: "ooo.bin"}
	dst := cb.LocalAddr().(*net.UDPAddr)

	// Send FILE_HEADER.
	_, _ = ca.WriteToUDP((&proto.DFileFrame{Type: proto.DFileTypeList, Session: 1, Payload: proto.EncodeDFileList(1, info)}).Encode(), dst)
	buf := make([]byte, 2048)
	_ = ca.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err := ca.ReadFrom(buf)
	if err != nil {
		t.Fatalf("expected type-2 ack: %v", err)
	}

	// Send seq 2, 0, 3 (with END flag 0x03), deliberately dropping seq 1! Also send duplicate seq 0.
	sendBlk := func(seq uint32, flags byte) {
		start := int(seq) * proto.DFileMaxData
		end := start + proto.DFileMaxData
		if end > len(want) {
			end = len(want)
		}
		f := &proto.DFileFrame{Type: proto.DFileTypeData, Flags: flags, Session: 1, Payload: proto.EncodeDFileData(1, seq, want[start:end])}
		_, _ = ca.WriteToUDP(f.Encode(), dst)
	}
	sendBlk(2, proto.DFileDataFlagMid)
	sendBlk(0, proto.DFileDataFlagFirst)
	sendBlk(0, proto.DFileDataFlagFirst) // duplicate
	sendBlk(3, proto.DFileDataFlagLast)  // missing seq 1!

	// Expect type-5 requesting seq=1!
	_ = ca.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := ca.ReadFrom(buf)
	if err != nil {
		t.Fatalf("expected type-5 missing ack: %v", err)
	}
	f5, err := proto.DecodeDFileFrame(buf[:n])
	if err != nil || f5.Type != proto.DFileTypeFlow5 {
		t.Fatalf("expected Flow5, got %+v err=%v", f5, err)
	}
	missing := proto.DecodeDFileDataAckMissing(f5.Payload)
	if len(missing) != 1 || missing[0].FileID != 1 || missing[0].Seq != 1 {
		t.Fatalf("expected missing seq=1, got %+v", missing)
	}

	// Retransmit seq=1 -> expect file delivered + type-5 OK + type-6 DONE!
	sendBlk(1, proto.DFileDataFlagMid)
	select {
	case got := <-doneCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("reassembled mismatch: len %d vs %d", len(got), len(want))
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for reassembled file")
	}
}

// TestServerSavesCapturedFile verifies SaveFile writes into the target dir.
func TestServerSavesCapturedFile(t *testing.T) {
	dir := t.TempDir()
	if err := SaveFile(dir)("x.txt", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "x.txt"))
	if err != nil || string(b) != "hi" {
		t.Fatalf("%v %q", err, b)
	}
}

func TestBlockWindowAndRetransmission(t *testing.T) {
	data := make([]byte, 600*proto.DFileMaxData+7)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	st := sendFileState{info: proto.DFileFileInfo{Size: uint64(len(data))}, source: Source{Path: path}}
	var r blockReader
	defer r.close()
	for _, i := range []int{0, 255, 256, 599, 600, 2, 257, 600} {
		b, err := r.block(st, i)
		off := i * proto.DFileMaxData
		if err != nil || !bytes.Equal(b, data[off:min(off+proto.DFileMaxData, len(data))]) {
			t.Fatalf("block %d: %v", i, err)
		}
	}
	if cap(r.window) > 256*proto.DFileMaxData {
		t.Fatal("unbounded read window")
	}
}
