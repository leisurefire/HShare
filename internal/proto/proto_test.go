package proto

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	f := Frame{Version: 2, Type: MsgConnect, Payload: []byte("hello")}
	b := f.Encode()
	g, n, err := DecodeFrame(append(b, 0xAA))
	if err != nil || n != len(b) {
		t.Fatalf("decode: %v n=%d", err, n)
	}
	if g.Type != MsgConnect || !bytes.Equal(g.Payload, []byte("hello")) {
		t.Fatalf("mismatch %+v", g)
	}
	if _, _, err := DecodeFrame([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected bad magic error")
	}
}

func TestCryptoHandshake(t *testing.T) {
	c1, c2 := tcpPair(t)
	defer c1.Close()
	defer c2.Close()
	errc := make(chan error, 1)
	var srv *ControlConn
	go func() {
		var err error
		srv, err = HandshakeResponder(c2, 0)
		if err == nil {
			typ, body, e := srv.Receive(0)
			if e != nil || typ != MsgConnect || string(body) != `{"x":1}` {
				errc <- io.ErrUnexpectedEOF
				return
			}
			err = srv.Send(MsgAccept, map[string]int{"result": 0})
		}
		errc <- err
	}()
	cli, err := HandshakeInitiator(c1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Send(MsgConnect, map[string]int{"x": 1}); err != nil {
		t.Fatal(err)
	}
	typ, body, err := cli.Receive(0)
	if err != nil || typ != MsgAccept {
		t.Fatalf("recv: %v %v", typ, err)
	}
	var m map[string]int
	_ = json.Unmarshal(body, &m)
	if m["result"] != 0 {
		t.Fatalf("body %s", body)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestCryptoBadTag(t *testing.T) {
	s, _, _ := NewInitiator()
	// Derive both sides manually is unnecessary; just verify tag check fails on tamper.
	c1, c2 := tcpPair(t)
	defer c1.Close()
	defer c2.Close()
	go HandshakeResponder(c2, 0)
	cli, err := HandshakeInitiator(c1, 0)
	if err != nil {
		t.Fatal(err)
	}
	seq, sealed := s.Encrypt([]byte("abc"), 1)
	sealed[len(sealed)-1] ^= 1
	if _, err := cli.sec.Decrypt(seq, sealed, 1); err == nil {
		t.Fatal("tampered record accepted")
	}
	if _, err := s.Decrypt(seq, sealed, 2); err == nil {
		t.Fatal("wrong direction accepted")
	}
}

func TestDTCPTransfer(t *testing.T) {
	c1, c2 := tcpPair(t)
	defer c1.Close()
	defer c2.Close()
	dir := t.TempDir()
	src := map[string][]byte{}
	var metas []FileMeta
	for _, name := range []string{"a.txt", "b.bin", "weird:name?.txt"} {
		data := make([]byte, 300*1024+len(name))
		_, _ = rand.Read(data)
		src[name] = data
		metas = append(metas, FileMeta{TaskID: "t1", FileName: name, Size: int64(len(data))})
	}
	recvDone := make(chan error, 1)
	gotCh := make(chan MetaFrame, 1)
	go func() {
		r := &Receiver{R: c2, W: c2, DestDir: dir, Accept: func(m MetaFrame) bool { gotCh <- m; return true }}
		_, err := r.Receive()
		recvDone <- err
	}()
	s := &Sender{W: c1, R: c1}
	meta := MetaFrame{Version: ProtoVersion, Kind: "file", Summary: "s1", Files: metas}
	err := s.SendFiles(meta, func(i int) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(src[metas[i].FileName])), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-recvDone; err != nil {
		t.Fatal(err)
	}
	if m := <-gotCh; len(m.Files) != len(metas) {
		t.Fatalf("got %d files in meta", len(m.Files))
	}
	for _, m := range metas {
		// sanitized name replaces ':' and '?' with '_'
		want := sanitizeName(m.FileName)
		b, err := os.ReadFile(filepath.Join(dir, want))
		if err != nil {
			t.Fatalf("read received %q: %v", want, err)
		}
		if !bytes.Equal(b, src[m.FileName]) {
			t.Fatalf("content mismatch for %s", m.FileName)
		}
	}
}

func TestBeacon(t *testing.T) {
	d := DeviceInfo{Summary: SummaryFromID("x"), Nickname: "n", BtName: "b", DeviceType: DevicePC, Port: 1234}
	b := EncodeBeacon(d)
	g, err := DecodeBeacon(b)
	if err != nil || g.Summary != d.Summary || g.Nickname != "n" || g.ProtoVersion != ProtoVersion {
		t.Fatalf("%v %+v", err, g)
	}
	if _, err := DecodeBeacon([]byte(`{"magic":"OTHER"}`)); err == nil {
		t.Fatal("expected error")
	}
}

// tcpPair creates a connected loopback TCP pair (real stream sockets with
// OS buffers, unlike net.Pipe which is unbuffered and deadlocks when both
// sides write at the same time).
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ch := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		ch <- c
	}()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c2 := <-ch
	return c1, c2
}
