package node

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"honshare/internal/proto"
)

// TestCoAPDiscoveryAndRealSend starts two nodes that rely solely on the
// discovery layer (real HONOR CoAP beacons for identity + the honshare LAN
// companion beacon for the real-stack DTCP/DFile port hints, since the CoAP
// payload itself must stay byte-compatible with real HONOR devices), lets
// them find each other, then sends a file from A to B over the real stack
// (DTCP text session + DFile UDP) and checks B keeps it.
func TestCoAPDiscoveryAndRealSend(t *testing.T) {
	dfA, dtA := freeUDPPort(t), freeTCPPort(t)
	dfB, dtB := freeUDPPort(t), freeTCPPort(t)
	disco := freeUDPPort(t) // shared LAN discovery port (SO_REUSEADDR)
	recvB := t.TempDir()
	a, err := New(Config{Nickname: "CoAP-A", TCPPort: -1, UDPPort: disco, ReceiveDir: t.TempDir(), DFilePort: dfA, DTCPPort: dtA, CoAP: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{Nickname: "CoAP-B", TCPPort: -1, UDPPort: disco, ReceiveDir: recvB, DFilePort: dfB, DTCPPort: dtB, CoAP: true})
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

	// Wait until A has discovered B with the advertised real-stack ports.
	deadline := time.Now().Add(8 * time.Second)
	var peer proto.DeviceInfo
	for {
		for _, d := range a.Devices() {
			if d.UDID == b.Info().UDID && d.Nickname == "CoAP-B" && d.DTCPPort == dtB && d.DFilePort == dfB {
				peer = d
			}
		}
		if peer.Nickname != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A did not discover B via CoAP; devices=%+v", a.Devices())
		}
		time.Sleep(100 * time.Millisecond)
	}
	data := []byte("coap discovery then real stack transfer 荣耀分享")
	src := filepath.Join(t.TempDir(), "via-coap.txt")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// LAN, device_discover and share_discover can replace the summary
	// between selection and send. Use the stable UDID key like the desktop.
	id, err := a.SendFiles(peer.TableKey(), []string{src})
	if err != nil {
		t.Fatalf("send: %v; selected=%+v devices=%+v", err, peer, a.Devices())
	}
	if st := stateOf(a, id); st != "done:" {
		t.Fatalf("send state %s", st)
	}
	want := filepath.Join(recvB, "via-coap.txt")
	deadline = time.Now().Add(3 * time.Second)
	for {
		got, err := os.ReadFile(want)
		if err == nil {
			if !bytes.Equal(got, data) {
				t.Fatalf("content mismatch %q", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file not received at %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
