package node

import (
	"bytes"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"honshare/internal/dfile"
	"honshare/internal/proto"
)

// freeUDPPort reserves an ephemeral UDP port and returns it.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	pc.Close()
	return port
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// TestRealStackReceive drives the real HONOR receive path end to end:
// DTCP text handshake on the TCP port then a DFile UDP file transfer, both
// using the captured protocol shapes.
func TestRealStackReceive(t *testing.T) {
	dfPort := freeUDPPort(t)
	dtPort := freeTCPPort(t)
	recvDir := t.TempDir()
	n, err := New(Config{
		Nickname: "RealRecv", TCPPort: -1, UDPPort: -1, ReceiveDir: recvDir,
		DFilePort: dfPort, DTCPPort: dtPort, CoAP: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer n.Stop()
	go func() {
		for range n.Events() {
		}
	}()

	// Wait for the listeners to be ready.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(dtPort)), 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dtcp listener not ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	data := make([]byte, 123457)
	_, _ = rand.Read(data)
	name := "realstack.bin"

	// Sender side: DTCP text handshake, then DFile UDP, then DfileFinishOk.
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(dtPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tc := proto.NewDTCPTextConn(conn)
	st, err := tc.RunDTCPSender(proto.DTCPVersionPH, func() error {
		cli, err := dfile.NewClient(net.JoinHostPort("127.0.0.1", itoa(dfPort)), 1)
		if err != nil {
			return err
		}
		defer cli.Close()
		return cli.SendFiles(
			[]proto.DFileFileInfo{{FileID: 1, Size: uint64(len(data)), Name: name}},
			[][]byte{data},
		)
	})
	if err != nil {
		t.Fatalf("dtcp sender: %v", err)
	}
	if !st.Finished || st.PeerVersion != proto.DTCPVersionPC {
		t.Fatalf("dtcp state: %+v", st)
	}

	// Wait for the file to appear.
	want := filepath.Join(recvDir, name)
	deadline = time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(want); err == nil {
			if !bytes.Equal(b, data) {
				t.Fatalf("content mismatch (%d vs %d)", len(b), len(data))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file not received at %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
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
