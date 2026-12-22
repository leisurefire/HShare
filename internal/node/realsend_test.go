package node

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"honshare/internal/proto"
)

// TestRealStackSendReceive runs two nodes: A sends a file to B over the real
// HONOR stack (DTCP text session + DFile UDP) because B advertises real-stack
// ports, and checks B stores the file intact.
func TestRealStackSendReceive(t *testing.T) {
	dfA, dtA := freeUDPPort(t), freeTCPPort(t)
	dfB, dtB := freeUDPPort(t), freeTCPPort(t)
	recvB := t.TempDir()
	a, err := New(Config{Nickname: "RealA", TCPPort: -1, UDPPort: -1, ReceiveDir: t.TempDir(), DFilePort: dfA, DTCPPort: dtA, CoAP: false})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{Nickname: "RealB", TCPPort: -1, UDPPort: -1, ReceiveDir: recvB, DFilePort: dfB, DTCPPort: dtB, CoAP: false})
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

	// Advertise B with its real-stack ports (as CoAP discovery would).
	a.AddPeer(proto.DeviceInfo{
		Summary: "BBBBBBBBBBBBBBBB", Nickname: "RealB", Port: b.Info().Port,
		IP: "127.0.0.1", UDPPort: b.Info().UDPPort,
		ShareProto: proto.ShareProto, ProtoVersion: proto.ProtoVersion,
		DTCPPort: dtB, DFilePort: dfB,
	})
	// Make sure B's listeners are accepting before sending.
	time.Sleep(80 * time.Millisecond)

	data := make([]byte, 150000)
	_, _ = rand.Read(data)
	src := filepath.Join(t.TempDir(), "real-send.bin")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := a.SendFiles("RealB", []string{src})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if st := stateOf(a, id); st != "done:" {
		t.Fatalf("send task state %s", st)
	}
	want := filepath.Join(recvB, "real-send.bin")
	deadline := time.Now().Add(3 * time.Second)
	for {
		got, err := os.ReadFile(want)
		if err == nil {
			if !bytes.Equal(got, data) {
				t.Fatalf("content mismatch (%d vs %d)", len(got), len(data))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file not received at %s: %v", want, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
