package node

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"honshare/internal/proto"
)

// TestRealStackBothDirections verifies that two honshare nodes can transfer
// in both directions over the real HONOR stack: each advertises DTCP + DFile
// ports, so A->B and B->A both use the DTCP text session + DFile UDP.
func TestRealStackBothDirections(t *testing.T) {
	dfA, dtA := freeUDPPort(t), freeTCPPort(t)
	dfB, dtB := freeUDPPort(t), freeTCPPort(t)
	recvA, recvB := t.TempDir(), t.TempDir()
	a, err := New(Config{Nickname: "BiA", TCPPort: -1, UDPPort: -1, ReceiveDir: recvA, DFilePort: dfA, DTCPPort: dtA, CoAP: false})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{Nickname: "BiB", TCPPort: -1, UDPPort: -1, ReceiveDir: recvB, DFilePort: dfB, DTCPPort: dtB, CoAP: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	go func() {
		for range a.Events() {
		}
	}()
	go func() {
		for range b.Events() {
		}
	}()
	a.AddPeer(proto.DeviceInfo{Summary: "BBBBBBBBBBBBBBBB", Nickname: "BiB", Port: b.Info().Port, IP: "127.0.0.1", ShareProto: proto.ShareProto, ProtoVersion: proto.ProtoVersion, DTCPPort: dtB, DFilePort: dfB})
	b.AddPeer(proto.DeviceInfo{Summary: "AAAAAAAAAAAAAAAA", Nickname: "BiA", Port: a.Info().Port, IP: "127.0.0.1", ShareProto: proto.ShareProto, ProtoVersion: proto.ProtoVersion, DTCPPort: dtA, DFilePort: dfA})
	time.Sleep(80 * time.Millisecond)

	// A -> B
	dataAB := make([]byte, 90000)
	for i := range dataAB {
		dataAB[i] = byte(i*7 + 1)
	}
	srcAB := filepath.Join(t.TempDir(), "ab.bin")
	if err := os.WriteFile(srcAB, dataAB, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SendFiles("BiB", []string{srcAB}); err != nil {
		t.Fatalf("A->B: %v", err)
	}
	waitFile(t, filepath.Join(recvB, "ab.bin"), dataAB)

	// B -> A
	dataBA := []byte("reverse direction 反向传输 荣耀分享")
	srcBA := filepath.Join(t.TempDir(), "ba.txt")
	if err := os.WriteFile(srcBA, dataBA, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SendFiles("BiA", []string{srcBA}); err != nil {
		t.Fatalf("B->A: %v", err)
	}
	waitFile(t, filepath.Join(recvA, "ba.txt"), dataBA)

	// Text from A -> B arrives as DFile "1.txt".
	if _, err := a.SendText("BiB", "hello-from-A"); err != nil {
		t.Fatalf("text A->B: %v", err)
	}
	waitFile(t, filepath.Join(recvB, "1.txt"), []byte("hello-from-A"))
}

func waitFile(t *testing.T, path string, want []byte) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got, err := os.ReadFile(path)
		if err == nil {
			if !bytes.Equal(got, want) {
				t.Fatalf("%s: content mismatch (%d vs %d bytes)", path, len(got), len(want))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file not received at %s: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
