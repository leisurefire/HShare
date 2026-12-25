package proto

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestRejectBeforeOrAfterPreview(t *testing.T) {
	for _, tc := range []struct{ reply, stage string }{
		{"reject\n", "previewOK=false"},
		{"previewOK\nrejectOK\n", "previewOK=true"},
	} {
		in := strings.NewReader("Huawei.DTCP.Version:900\n-123\n" + tc.reply)
		var sent bytes.Buffer
		c := NewDTCPTextConn(struct {
			io.Reader
			io.Writer
		}{in, &sent})
		state, err := c.RunDTCPSenderInteractive(700, DTCPSenderHooks{})
		if err == nil || !strings.Contains(err.Error(), tc.stage) || !state.Rejected || state.Confirmed || state.DFileReq || strings.Contains(sent.String(), DTCPDfileStartServer) {
			t.Fatal(state, err, sent.String())
		}
	}
}

// TestDTCPReceiverStreamReplay replays the captured PC receiver side against
// a fake phone sender that emits the captured stream-1 command sequence.
func TestDTCPReceiverStreamReplay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type res struct {
		st  DTCPState
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			ch <- res{err: err}
			return
		}
		defer c.Close()
		tc := NewDTCPTextConn(c)
		st, err := tc.RunDTCPReceiver(DTCPVersionPC, "1408717062")
		ch <- res{st, err}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Captured phone (sender) lines in order.
	senderLines := []string{
		"Huawei.DTCP.Version:900\n",
		"dfileCreateSocketServerReq\n",
		"DfileFinishOk\n",
	}
	// Receiver must first send its version, then session/previewOK/confirm.
	send := func(s string) { _, _ = c.Write([]byte(s)) }
	got := make([]string, 0, 8)
	rd := bufio.NewReader(c)
	readLine := func() string {
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		l, err := rd.ReadString('\n')
		if err != nil && l == "" {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n")
	}
	// Version exchange: both sides send first; then the receiver emits
	// session id, previewOK, confirm; the sender emits dfileCreateSocketServerReq;
	// the receiver answers DfileStartServerOk; the sender sends DfileFinishOk.
	// Interleaving: use a goroutine for the sender lines after version.
	send(senderLines[0])
	got = append(got, readLine()) // receiver's version
	if got[0] != "Huawei.DTCP.Version:700" {
		t.Fatalf("receiver version line %q", got[0])
	}
	send(senderLines[1])
	for i := 0; i < 4; i++ { // -session, previewOK, confirm, DfileStartServerOk
		got = append(got, readLine())
	}
	if got[1] != "-1408717062" || got[2] != "previewOK" || got[3] != "confirm" || got[4] != "DfileStartServerOk" {
		t.Fatalf("receiver lines: %q", got[1:])
	}
	send(senderLines[2])
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !r.st.PreviewOK || !r.st.Confirmed || !r.st.DFileReq || !r.st.DFileOK || !r.st.Finished {
		t.Fatalf("state: %+v", r.st)
	}
	if r.st.PeerVersion != 900 {
		t.Fatalf("peer version %d", r.st.PeerVersion)
	}
}

// TestDTCPSenderStreamReplay replays the captured PC sender side (stream 4)
// against a fake phone receiver emitting the captured receiver lines.
func TestDTCPSenderStreamReplay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type res struct {
		st  DTCPState
		err error
	}
	ch := make(chan res, 1)
	callbackDone := make(chan bool, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			ch <- res{err: err}
			return
		}
		defer c.Close()
		tc := NewDTCPTextConn(c)
		st, err := tc.RunDTCPSender(DTCPVersionPC, func() error {
			callbackDone <- true
			return nil
		})
		ch <- res{st, err}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rd := bufio.NewReader(c)
	readLine := func() string {
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		l, err := rd.ReadString('\n')
		if err != nil && l == "" {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n")
	}
	send := func(s string) { _, _ = c.Write([]byte(s)) }
	send("Huawei.DTCP.Version:900\n")
	got := []string{}
	got = append(got, readLine()) // sender version
	if got[0] != "Huawei.DTCP.Version:700" {
		t.Fatalf("sender version line: %q", got)
	}
	// Receiver emits session id, previewOK, confirm, then reads the sender's
	// dfileCreateSocketServerReq and answers DfileStartServerOk.
	for _, l := range []string{"-941712667\n", "previewOK\n", "confirm\n"} {
		send(l)
	}
	got = append(got, readLine()) // dfileCreateSocketServerReq
	if got[1] != "dfileCreateSocketServerReq" {
		t.Fatalf("expected dfileCreateSocketServerReq got %q", got[1])
	}
	send("DfileStartServerOk\n")
	got = append(got, readLine()) // DfileFinishOk
	if got[2] != "DfileFinishOk" {
		t.Fatalf("expected DfileFinishOk got %q", got[2])
	}
	select {
	case <-callbackDone:
	case <-time.After(2 * time.Second):
		t.Fatal("onData callback not invoked")
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !r.st.PreviewOK || !r.st.Confirmed || !r.st.DFileReq || !r.st.DFileOK || !r.st.Finished || r.st.PeerVersion != 900 {
		t.Fatalf("state: %+v", r.st)
	}
	_ = io.EOF
}

// TestDTCPReceiverMinConfirmDelay verifies that MinConfirmDelay separates
// previewOK and confirm so HarmonyOS/Huawei senders never coalesce or drop
// confirm before entering WAIT_FOR_CONFIRM.
func TestDTCPReceiverMinConfirmDelay(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	done := make(chan error, 1)
	go func() {
		tc := NewDTCPTextConn(c1)
		_, err := tc.RunDTCPReceiverInteractive(DTCPVersionPC, "1408717062", DTCPReceiverHooks{
			MinPreviewOKDelay: 20 * time.Millisecond,
			MinConfirmDelay:   120 * time.Millisecond,
		})
		done <- err
	}()

	rd := bufio.NewReader(c2)
	readLine := func() (string, time.Time) {
		l, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n"), time.Now()
	}

	l, _ := readLine()
	if l != "Huawei.DTCP.Version:700" {
		t.Fatalf("version=%q", l)
	}
	_, _ = c2.Write([]byte("Huawei.DTCP.Version:900\n"))
	l, _ = readLine()
	if l != "-1408717062" {
		t.Fatalf("session=%q", l)
	}
	l, tPrev := readLine()
	if l != "previewOK" {
		t.Fatalf("expected previewOK got %q", l)
	}
	l, tConf := readLine()
	if l != "confirm" {
		t.Fatalf("expected confirm got %q", l)
	}
	if gap := tConf.Sub(tPrev); gap < 100*time.Millisecond {
		t.Fatalf("previewOK->confirm gap too short: %v", gap)
	}
	_, _ = c2.Write([]byte("dfileCreateSocketServerReq\n"))
	l, _ = readLine()
	if l != "DfileStartServerOk" {
		t.Fatalf("expected DfileStartServerOk got %q", l)
	}
	_, _ = c2.Write([]byte("DfileFinishOk\n"))
	if err := <-done; err != nil {
		t.Fatalf("receiver err: %v", err)
	}
}

// TestDTCPReceiverCancelDuringWaitDecision verifies that while blocked waiting
// for user confirmation, keepAlive gets keepAliveACK and peer cancel gets
// cancelACK + triggers OnPeerCancel + marks DTCPState.Canceled=true.
func TestDTCPReceiverCancelDuringWaitDecision(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	peerCanceled := make(chan struct{})
	type res struct {
		st  DTCPState
		err error
	}
	done := make(chan res, 1)
	go func() {
		tc := NewDTCPTextConn(c1)
		st, err := tc.RunDTCPReceiverInteractive(DTCPVersionPC, "99887766", DTCPReceiverHooks{
			OnPeerCancel: func() { close(peerCanceled) },
			WaitDecision: func() (bool, error) {
				<-peerCanceled
				return false, nil
			},
		})
		done <- res{st, err}
	}()

	rd := bufio.NewReader(c2)
	readLine := func() string {
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		l, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n")
	}

	if l := readLine(); l != "Huawei.DTCP.Version:700" {
		t.Fatalf("version=%q", l)
	}
	_, _ = c2.Write([]byte("Huawei.DTCP.Version:900\n"))
	if l := readLine(); l != "-99887766" {
		t.Fatalf("session=%q", l)
	}
	if l := readLine(); l != "previewOK" {
		t.Fatalf("expected previewOK got %q", l)
	}
	// Send KeepAlive while receiver is waiting for user decision.
	_, _ = c2.Write([]byte("KeepAlive\n"))
	if l := readLine(); l != "KeepAliveACK" {
		t.Fatalf("expected KeepAliveACK got %q", l)
	}
	// Now sender cancels before user decides.
	_, _ = c2.Write([]byte("cancel\n"))
	if l := readLine(); l != "cancelACK" {
		t.Fatalf("expected cancelACK got %q", l)
	}

	select {
	case <-peerCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("OnPeerCancel was not called")
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("unexpected err: %v", r.err)
	}
	if !r.st.Canceled || r.st.Finished {
		t.Fatalf("expected Canceled=true Finished=false, got %+v", r.st)
	}
}

// TestDTCPReceiverDftpFallbackAnd2026Commands verifies that a 2026+ sender
// sending Negotiate#, SendPreviewRest, dftpCreateNativeSocketRequest, and then
// falling back to dfileCreateSocketServerPortReq + finishOK completes cleanly
// without timing out.
func TestDTCPReceiverDftpFallbackAnd2026Commands(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var previewRestCalled bool
	var negotiateArg string
	var pctGot string

	type res struct {
		st  DTCPState
		err error
	}
	done := make(chan res, 1)
	go func() {
		tc := NewDTCPTextConn(c1)
		st, err := tc.RunDTCPReceiverInteractive(DTCPVersionPC, "20260101", DTCPReceiverHooks{
			OnSendPreviewRest: func() { previewRestCalled = true },
			OnNegotiate:       func(arg string) { negotiateArg = arg },
			OnPercent:         func(pct string) { pctGot = pct },
		})
		done <- res{st, err}
	}()

	rd := bufio.NewReader(c2)
	readLine := func() string {
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		l, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n")
	}

	if l := readLine(); l != "Huawei.DTCP.Version:700" {
		t.Fatalf("version=%q", l)
	}
	_, _ = c2.Write([]byte("Huawei.DTCP.Version:900\n"))
	if l := readLine(); l != "-20260101" {
		t.Fatalf("session=%q", l)
	}
	if l := readLine(); l != "previewOK" {
		t.Fatalf("previewOK=%q", l)
	}
	if l := readLine(); l != "confirm" {
		t.Fatalf("confirm=%q", l)
	}
	_, _ = c2.Write([]byte("Negotiate#cap=1\n"))
	_, _ = c2.Write([]byte("SendPreviewRest\n"))
	_, _ = c2.Write([]byte("dftpCreateNativeSocketRequest\n"))
	if l := readLine(); l != DTCPDftpCreateNativeRespNone {
		t.Fatalf("expected %s, got %q", DTCPDftpCreateNativeRespNone, l)
	}
	_, _ = c2.Write([]byte("dfileCreateSocketServerPortReq\n"))
	if l := readLine(); l != DTCPDfileStartOK {
		t.Fatalf("expected %s, got %q", DTCPDfileStartOK, l)
	}
	_, _ = c2.Write([]byte("DfilePercent#100\n"))
	_, _ = c2.Write([]byte("finishOK\n"))

	r := <-done
	if r.err != nil {
		t.Fatalf("receiver err: %v", r.err)
	}
	if !r.st.DFileReq || !r.st.DFileOK || !r.st.Finished || r.st.DftpUsed {
		t.Fatalf("unexpected state: %+v", r.st)
	}
	if !previewRestCalled || negotiateArg != "cap=1" || pctGot != "100" {
		t.Fatalf("hooks mismatch: previewRest=%v negotiate=%q pct=%q", previewRestCalled, negotiateArg, pctGot)
	}
}

// TestDTCPReceiverDftpNativeOk verifies that when OnDftpNativeRequest returns
// true, receiver responds with dftpCreateNativeSocketResponseOk and marks DftpUsed.
func TestDTCPReceiverDftpNativeOk(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	type res struct {
		st  DTCPState
		err error
	}
	done := make(chan res, 1)
	go func() {
		tc := NewDTCPTextConn(c1)
		st, err := tc.RunDTCPReceiverInteractive(DTCPVersionPC, "20260102", DTCPReceiverHooks{
			OnDftpNativeRequest: func(arg string) (bool, error) { return true, nil },
		})
		done <- res{st, err}
	}()

	rd := bufio.NewReader(c2)
	readLine := func() string {
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		l, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimRight(l, "\r\n")
	}

	_ = readLine() // version
	_, _ = c2.Write([]byte("Huawei.DTCP.Version:900\n"))
	_ = readLine() // session
	_ = readLine() // previewOK
	_ = readLine() // confirm
	_, _ = c2.Write([]byte("dftpCreateNativeSocketRequest\n"))
	if l := readLine(); l != DTCPDftpCreateNativeRespOk {
		t.Fatalf("expected %s, got %q", DTCPDftpCreateNativeRespOk, l)
	}
	_, _ = c2.Write([]byte("DFTP_SEND_OVER\n"))

	r := <-done
	if r.err != nil {
		t.Fatalf("receiver err: %v", r.err)
	}
	if !r.st.DftpUsed || !r.st.Finished {
		t.Fatalf("expected DftpUsed=true Finished=true, got %+v", r.st)
	}
}
