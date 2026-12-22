package node

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"honshare/internal/proto"
)

// startPair creates two loopback-only nodes with distinct ephemeral ports and
// wires them together as if discovery had found each other.
func startPair(t *testing.T, autoAcceptB bool) (*Node, *Node) {
	t.Helper()
	a, err := New(Config{Nickname: "Node-A", BtName: "A", DeviceType: proto.DevicePC, TCPPort: -1, UDPPort: -1, ReceiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{Nickname: "Node-B", BtName: "B", DeviceType: proto.DevicePC, TCPPort: -1, UDPPort: -1, ReceiveDir: t.TempDir(), AutoAccept: autoAcceptB})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	// Loopback was unusually problematic for broadcast beacons in tests, so
	// inject each peer into the other's table directly.
	inject := func(dst, src *Node) {
		si := src.Info()
		dst.AddPeer(proto.DeviceInfo{
			Summary: si.Summary, Nickname: si.Nickname, BtName: si.BtName,
			DeviceType: si.DeviceType, Port: si.Port, UDPPort: si.UDPPort,
			IP: "127.0.0.1", ShareProto: proto.ShareProto, ProtoVersion: proto.ProtoVersion,
		})
	}
	inject(a, b)
	inject(b, a)
	t.Cleanup(func() { a.Stop(); b.Stop() })
	return a, b
}

func TestSendReceiveFiles(t *testing.T) {
	a, b := startPair(t, true)
	go func() {
		for range b.Events() {
		}
	}()
	dir := t.TempDir()
	var names []string
	want := map[string][]byte{}
	for i, name := range []string{"alpha.txt", "beta.bin", "报告 2026.docx"} {
		data := make([]byte, 70000*(i+1))
		_, _ = rand.Read(data)
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, p)
		want[name] = data
	}
	a.Tasks()
	go func() {
		for range a.Events() {
		}
	}()
	id, err := a.SendFiles(b.Info().Summary, names)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := ""
		for _, tk := range a.Tasks() {
			if tk.ID == id {
				st = tk.State
				if st == "error" {
					t.Fatalf("task error: %s", tk.Error)
				}
			}
		}
		if st == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout, state=%q", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for name, data := range want {
		// Received file names are sanitized (same as original here except none need it).
		got, err := os.ReadFile(filepath.Join(b.Config().ReceiveDir, name))
		if err != nil {
			t.Fatalf("read received %s: %v", name, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("content mismatch for %s", name)
		}
	}
}

func TestSendReceiveDirectory(t *testing.T) {
	a, b := startPair(t, true)
	dir := filepath.Join(t.TempDir(), "资料")
	if err := os.MkdirAll(filepath.Join(dir, "一"), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "一", "说明.txt")
	if err := os.WriteFile(file, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SendFiles(b.Info().Summary, []string{dir, file}); err != nil {
		t.Fatal(err)
	}
	out := b.Config().ReceiveDir
	z, err := zip.OpenReader(filepath.Join(out, "资料.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if data, err := fs.ReadFile(&z.Reader, "资料/一/说明.txt"); err != nil || string(data) != "hello" {
		t.Fatal("bad archive", err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "说明.txt")); err != nil || string(data) != "hello" {
		t.Fatal("missing loose file", err)
	}
}

func TestSendReceiveText(t *testing.T) {
	a, b := startPair(t, true)
	gotText := make(chan string, 1)
	go func() {
		for range a.Events() {
		}
	}()
	// Watch b's events for the received text.
	go func() {
		for ev := range b.Events() {
			if ev.Kind == "text" {
				gotText <- ev.Message
			}
		}
	}()
	id, err := a.SendText(b.Info().Summary, "hello 荣耀分享")
	if err != nil {
		t.Fatalf("send text: %v", err)
	}
	select {
	case txt := <-gotText:
		if txt != "hello 荣耀分享" {
			t.Fatalf("text mismatch %q", txt)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("timeout waiting for text (task %s state=%v)", id, stateOf(a, id))
	}
}

func stateOf(n *Node, id string) string {
	for _, tk := range n.Tasks() {
		if tk.ID == id {
			return tk.State + ":" + tk.Error
		}
	}
	return "?"
}

func TestManualAcceptAndReject(t *testing.T) {
	a, b := startPair(t, false)
	go func() {
		for range a.Events() {
		}
	}()
	// Watch b for the incoming request and reject it.
	go func() {
		for ev := range b.Events() {
			if ev.Kind == "incoming" {
				inc, _ := ev.Data.(*Incoming)
				_ = b.Decide(inc.ID, false)
			}
		}
	}()
	src := filepath.Join(t.TempDir(), "x.txt")
	_ = os.WriteFile(src, []byte("hi"), 0o644)
	_, err := a.SendFiles(b.Info().Summary, []string{src})
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("expected rejection, got %v", err)
	}
	if _, e := os.Stat(filepath.Join(b.Config().ReceiveDir, "x.txt")); !os.IsNotExist(e) {
		t.Fatalf("rejected file should not exist: %v", e)
	}
}

func TestManualAccept(t *testing.T) {
	a, b := startPair(t, false)
	go func() {
		for range a.Events() {
		}
	}()
	go func() {
		for ev := range b.Events() {
			if ev.Kind == "incoming" {
				inc, _ := ev.Data.(*Incoming)
				_ = b.Decide(inc.ID, true)
			}
		}
	}()
	dir := t.TempDir()
	src := filepath.Join(dir, "y.bin")
	data := make([]byte, 123456)
	_, _ = rand.Read(data)
	_ = os.WriteFile(src, data, 0o644)
	id, err := a.SendFiles(b.Info().Summary, []string{src})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if stateOf(a, id) == "done:" {
			got, err := os.ReadFile(filepath.Join(b.Config().ReceiveDir, "y.bin"))
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("read back: %v len=%d", err, len(got))
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout state=%s", stateOf(a, id))
}

func TestWrongTargetRejected(t *testing.T) {
	a, b := startPair(t, true)
	go func() {
		for range a.Events() {
		}
	}()
	go func() {
		for range b.Events() {
		}
	}()
	src := filepath.Join(t.TempDir(), "z.txt")
	_ = os.WriteFile(src, []byte("hi"), 0o644)
	// Pretend the peer's summary is different.
	// Directly call send with a spoofed target through Resolve: add a fake device
	// pointing at b with a different summary.
	a.AddPeer(proto.DeviceInfo{Summary: "00112233445566778899aabbccddeeff", Nickname: "Fake", Port: b.Info().Port, IP: "127.0.0.1", UDPPort: 0})
	_, err := a.SendFiles("Fake", []string{src})
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("expected wrong-target rejection, got %v", err)
	}
}

func TestDiscoveryBeaconUDP(t *testing.T) {
	// Two nodes with the same UDP port would collide on bind; instead point
	// node A's beacon destination at node B's UDP port by giving them distinct
	// ports and manually sending a beacon. Here we just verify beacon encoding
	// round-trips through the discovery loop by using the same port on both nodes
	// which is impossible, so verify UDP loop with one listener and one sender.
	recv, err := New(Config{Nickname: "R", TCPPort: -1, UDPPort: -1, ReceiveDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := recv.Start(); err != nil {
		t.Fatal(err)
	}
	defer recv.Stop()
	// Send a crafted beacon to recv's UDP port.
	sender, _ := New(Config{Nickname: "S", TCPPort: -1, UDPPort: recv.Info().UDPPort, ReceiveDir: t.TempDir()})
	if err := sender.Start(); err != nil {
		t.Fatal(err)
	}
	defer sender.Stop()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		for _, d := range recv.Devices() {
			if d.Summary == sender.Info().Summary {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("beacon not received; devices=%v", recv.Devices())
}
