package proto

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// DTCP text command channel over Wi-Fi Direct TCP.
//
// On the wire it is a stream of newline-terminated ASCII lines:
//
//	Huawei.DTCP.Version:700\n
//	-1408717062\n
//	previewOK\n
//	confirm\n
//	dfileCreateSocketServerReq\n
//	DfileStartServerOk\n
//	DfileFinishOk\n
const dtcpMaxLine = 1024

// DTCPTextConn is a line-oriented DTCP command channel.
type DTCPTextConn struct {
	rw      io.ReadWriter
	br      *bufio.Reader
	wmu     sync.Mutex
	Version int    // negotiated peer version (700 or 900)
	Session string // session id line (without leading '-')
}

// NewDTCPTextConn wraps rw.
func NewDTCPTextConn(rw io.ReadWriter) *DTCPTextConn {
	return &DTCPTextConn{rw: rw, br: bufio.NewReaderSize(rw, 4096)}
}

// SendLine writes one command line (adds '\n').
func (c *DTCPTextConn) SendLine(name, arg string) error {
	line := EncodeDTCPLine(name, arg)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.rw.Write(line)
	return err
}

// SendCommand writes a command from a parsed DTCPCommand.
func (c *DTCPTextConn) SendCommand(cmd DTCPCommand) error {
	switch cmd.Name {
	case "session":
		return c.SendLine("-"+cmd.Arg, "")
	case "DfilePercent":
		return c.SendLine("DfilePercent", cmd.Arg)
	case DTCPVersionCmd:
		return c.SendLine(DTCPVersionCmd, cmd.Arg)
	default:
		return c.SendLine(cmd.Name, cmd.Arg)
	}
}

// ReadCommand reads one newline-terminated command line.
func (c *DTCPTextConn) ReadCommand(timeout time.Duration) (DTCPCommand, error) {
	if timeout > 0 {
		if dc, ok := c.rw.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = dc.SetReadDeadline(time.Now().Add(timeout))
			defer dc.SetReadDeadline(time.Time{})
		}
	}
	line, err := c.br.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && line == "" {
			return DTCPCommand{}, io.EOF
		}
		if len(line) == 0 {
			return DTCPCommand{}, err
		}
	}
	if len(line) > dtcpMaxLine {
		return DTCPCommand{}, errors.New("dtcp: line too long")
	}
	return ParseDTCPLine(line), nil
}

// ReadVersion performs the initial Huawei.DTCP.Version exchange: it reads the
// peer's version line and replies with ours. It returns the peer's version.
func (c *DTCPTextConn) ReadVersion(ourVersion int) (peerVersion int, err error) {
	cmd, err := c.ReadCommand(10 * time.Second)
	if err != nil {
		return 0, err
	}
	if cmd.Name != DTCPVersionCmd {
		return 0, errors.New("dtcp: expected version line, got " + cmd.Raw)
	}
	v, err := parseVersion(cmd.Arg)
	if err != nil {
		return 0, err
	}
	c.Version = v
	if err := c.SendLine(DTCPVersionCmd, DTCPProtocolVersion(ourVersion)); err != nil {
		return 0, err
	}
	return v, nil
}

// ReadSession reads the "-<id>" session line.
func (c *DTCPTextConn) ReadSession(timeout time.Duration) (string, error) {
	cmd, err := c.ReadCommand(timeout)
	if err != nil {
		return "", err
	}
	if cmd.Name != "session" {
		return "", errors.New("dtcp: expected session id, got " + cmd.Raw)
	}
	c.Session = cmd.Arg
	return cmd.Arg, nil
}

// IsCommand reports whether a decoded command is one of the named commands.
func (c *DTCPTextConn) IsCommand(cmd DTCPCommand, name string) bool {
	return cmd.Name == name
}

// EqualLine compares a raw command line with an expected exact string.
func EqualLine(cmd DTCPCommand, want string) bool {
	return bytes.Equal([]byte(cmd.Raw), []byte(want))
}

// DTCPState is the progress of a DTCP text session.
type DTCPState struct {
	PeerVersion  int
	Session      string
	PreviewOK    bool
	Confirmed    bool
	DFileReq     bool
	DFileOK      bool
	DftpUsed     bool
	NegotiateArg string
	Finished     bool
	Canceled     bool
	Rejected     bool
}

// RunDTCPReceiver drives the file-receiver side of the DTCP text handshake
// without waiting for DTCP:Data (used for direct LAN/replay tests).
func (c *DTCPTextConn) RunDTCPReceiver(version int, sessionID string) (DTCPState, error) {
	return c.RunDTCPReceiverInteractive(version, sessionID, DTCPReceiverHooks{})
}

// RunDTCPSender drives the file-sender side of the DTCP text handshake
// without sending DTCP:Data (used for direct LAN/replay tests).
func (c *DTCPTextConn) RunDTCPSender(version int, onData func() error) (DTCPState, error) {
	var st DTCPState
	if err := c.SendLine(DTCPVersionCmd, DTCPProtocolVersion(version)); err != nil {
		return st, err
	}
	for {
		cmd, err := c.ReadCommand(10 * time.Second)
		if err != nil {
			return st, err
		}
		if cmd.Name == DTCPVersionCmd {
			v, err := parseVersion(cmd.Arg)
			if err != nil {
				return st, err
			}
			st.PeerVersion = v
			break
		}
	}
	sess, err := c.ReadSession(10 * time.Second)
	if err != nil {
		return st, err
	}
	st.Session = sess
	for i := 0; i < 2; i++ {
		cmd, err := c.ReadCommand(10 * time.Second)
		if err != nil {
			return st, err
		}
		switch cmd.Name {
		case DTCPPreviewOK:
			st.PreviewOK = true
		case DTCPConfirm:
			st.Confirmed = true
		}
	}
	if err := c.SendLine(DTCPDfileStartServer, ""); err != nil {
		return st, err
	}
	st.DFileReq = true
	for {
		cmd, err := c.ReadCommand(30 * time.Second)
		if err != nil {
			return st, err
		}
		switch cmd.Name {
		case DTCPDfileStartOK:
			st.DFileOK = true
			if onData != nil {
				if err := onData(); err != nil {
					return st, err
				}
			}
			if err := c.SendLine(DTCPDfileFinishOK, ""); err != nil {
				return st, err
			}
			st.Finished = true
			return st, nil
		case DTCPKeepAlive:
			_ = c.SendLine(DTCPKeepAliveACK, "")
		case DTCPCancel, DTCPCancelACK:
			return st, nil
		}
	}
}

// DTCPReceiverHooks coordinates DTCP:Cmd with DTCP:Data preview receipt,
// interactive user confirmation, and DFile UDP server readiness.
type DTCPReceiverHooks struct {
	OnSession          func(sessionID string) // exact wire session string with leading "-"
	WaitPreview        func() error           // blocks until DTCP:Data preview is received
	WaitDecision       func() (accept bool, err error)
	OnPeerCancel       func()       // optional: invoked if peer sends cancel/disconnect while WaitDecision is active
	OnStartDFileServer func() error // called on dfileCreateSocketServerReq/PortReq before replying DfileStartServerOk
	OnSendPreviewRest  func()
	OnNegotiate        func(arg string)
	OnPercent          func(pct string)
	// OnDftpNativeRequest is invoked when a 2026+ peer requests a DFTP native TCP socket.
	// If nil or returning (false, nil), receiver immediately replies dftpCreateNativeSocketResponseNone
	// so the peer falls back to DFile without waiting for a native-socket timeout.
	OnDftpNativeRequest func(arg string) (ok bool, err error)
	OnTrace             func(dir, line string)
	// MinPreviewOKDelay optionally pauses briefly after WaitPreview returns so
	// the peer finishes reading our DTCP:Data header image before previewOK arrives.
	MinPreviewOKDelay time.Duration
	// MinConfirmDelay enforces a minimum gap between sending "previewOK" and
	// "confirm" so auto-accept does not coalesce both lines into a single TCP
	// read before HarmonyOS/Huawei SendSession transitions to WAIT_FOR_CONFIRM.
	MinConfirmDelay time.Duration
}

// DTCPSenderHooks coordinates DTCP:Cmd with DTCP:Data preview transmission
// and DFile UDP sending.
type DTCPSenderHooks struct {
	OnSession         func(sessionID string) error // called right after reading "-<session>"; opens & sends DTCP:Data
	OnPreviewOK       func()
	OnConfirm         func()
	OnSendPreviewRest func()
	OnNegotiate       func(arg string)
	OnSendDFile       func() error // called on DfileStartServerOk to push files over DFile UDP
	OnPercent         func(pct string)
}

// RunDTCPReceiverInteractive drives the file-receiver side of DTCP:Cmd with
// real-device preview & confirmation hooks.
func (c *DTCPTextConn) RunDTCPReceiverInteractive(version int, sessionID string, hooks DTCPReceiverHooks) (DTCPState, error) {
	trace := func(dir, line string) {
		if hooks.OnTrace != nil {
			hooks.OnTrace(dir, line)
		}
	}
	var st DTCPState
	verLine := DTCPProtocolVersion(version)
	trace("TX", DTCPVersionCmd+":"+verLine)
	if err := c.SendLine(DTCPVersionCmd, verLine); err != nil {
		return st, err
	}
	for {
		cmd, err := c.ReadCommand(15 * time.Second)
		if err != nil {
			return st, err
		}
		trace("RX", cmd.Raw)
		if cmd.Name == DTCPVersionCmd {
			v, err := parseVersion(cmd.Arg)
			if err != nil {
				return st, err
			}
			st.PeerVersion = v
			c.Version = v
			break
		}
	}
	if sessionID == "" {
		sessionID = "0"
	}
	wireSess := sessionID
	if wireSess[0] != '-' {
		wireSess = "-" + wireSess
	}
	st.Session = wireSess[1:]
	c.Session = st.Session
	if hooks.OnSession != nil {
		hooks.OnSession(wireSess)
	}
	trace("TX", wireSess)
	if err := c.SendLine(wireSess, ""); err != nil {
		return st, err
	}

	if hooks.WaitPreview != nil {
		if err := hooks.WaitPreview(); err != nil {
			return st, err
		}
	}
	if hooks.MinPreviewOKDelay > 0 {
		time.Sleep(hooks.MinPreviewOKDelay)
	}
	trace("TX", DTCPPreviewOK)
	if err := c.SendLine(DTCPPreviewOK, ""); err != nil {
		return st, err
	}
	previewSentAt := time.Now()
	st.PreviewOK = true

	type cmdRes struct {
		cmd DTCPCommand
		err error
	}
	var cmdCh chan cmdRes
	nextCmd := func(timeout time.Duration) (DTCPCommand, error) {
		if cmdCh == nil {
			return c.ReadCommand(timeout)
		}
		t := time.NewTimer(timeout)
		defer t.Stop()
		select {
		case r, ok := <-cmdCh:
			if !ok {
				return DTCPCommand{}, io.EOF
			}
			return r.cmd, r.err
		case <-t.C:
			return DTCPCommand{}, errors.New("dtcp: command read timeout")
		}
	}

	accept := true
	if hooks.WaitDecision != nil {
		// Pump DTCP:Cmd concurrently while waiting for user acceptance so
		// keepAlive receives keepAliveACK and peer cancel aborts promptly.
		cmdCh = make(chan cmdRes, 8)
		go func() {
			defer close(cmdCh)
			for {
				cmd, rerr := c.ReadCommand(0)
				cmdCh <- cmdRes{cmd: cmd, err: rerr}
				if rerr != nil {
					return
				}
			}
		}()

		type decRes struct {
			accept bool
			err    error
		}
		decCh := make(chan decRes, 1)
		go func() {
			a, derr := hooks.WaitDecision()
			decCh <- decRes{accept: a, err: derr}
		}()

		decided := false
		for !decided {
			select {
			case dr := <-decCh:
				if dr.err != nil {
					return st, dr.err
				}
				accept = dr.accept
				decided = true
			case cr, ok := <-cmdCh:
				if !ok || cr.err != nil {
					if hooks.OnPeerCancel != nil {
						hooks.OnPeerCancel()
					}
					if !ok || errors.Is(cr.err, io.EOF) {
						trace("RX", "<EOF>")
						st.Canceled = true
						return st, nil
					}
					return st, cr.err
				}
				trace("RX", cr.cmd.Raw)
				switch cr.cmd.Name {
				case DTCPKeepAlive:
					trace("TX", DTCPKeepAliveACK)
					_ = c.SendLine(DTCPKeepAliveACK, "")
				case DTCPSendPreviewRest:
					if hooks.OnSendPreviewRest != nil {
						hooks.OnSendPreviewRest()
					}
				case DTCPNegotiate:
					st.NegotiateArg = cr.cmd.Arg
					if hooks.OnNegotiate != nil {
						hooks.OnNegotiate(cr.cmd.Arg)
					}
				case DTCPCancel:
					trace("TX", DTCPCancelACK)
					_ = c.SendLine(DTCPCancelACK, "")
					st.Canceled = true
					if hooks.OnPeerCancel != nil {
						hooks.OnPeerCancel()
					}
					return st, nil
				case DTCPCancelACK, DTCPCancelOK, DTCPReject, DTCPRejectOK:
					st.Canceled = true
					if hooks.OnPeerCancel != nil {
						hooks.OnPeerCancel()
					}
					return st, nil
				}
			}
		}
	}
	if !accept {
		st.Rejected = true
		trace("TX", DTCPReject)
		_ = c.SendLine(DTCPReject, "")
		return st, errors.New("dtcp: transfer rejected by user")
	}
	if hooks.MinConfirmDelay > 0 {
		if rem := hooks.MinConfirmDelay - time.Since(previewSentAt); rem > 0 {
			time.Sleep(rem)
		}
	}
	trace("TX", DTCPConfirm)
	if err := c.SendLine(DTCPConfirm, ""); err != nil {
		return st, err
	}
	st.Confirmed = true

	for {
		cmd, err := nextCmd(180 * time.Second)
		if err != nil {
			if errors.Is(err, io.EOF) {
				trace("RX", "<EOF>")
				return st, nil
			}
			return st, err
		}
		trace("RX", cmd.Raw)
		switch cmd.Name {
		case DTCPDfileStartServer, DTCPDfileStartServerPort:
			st.DFileReq = true
			if hooks.OnStartDFileServer != nil {
				if err := hooks.OnStartDFileServer(); err != nil {
					return st, err
				}
			}
			trace("TX", DTCPDfileStartOK)
			if err := c.SendLine(DTCPDfileStartOK, ""); err != nil {
				return st, err
			}
			st.DFileOK = true
		case DTCPDftpCreateNativeReq, DTCPDftpCreateNativeServer, DTCPDftpCreateNativeClient:
			handled := false
			if hooks.OnDftpNativeRequest != nil {
				ok, derr := hooks.OnDftpNativeRequest(cmd.Arg)
				if derr != nil {
					return st, derr
				}
				handled = ok
			}
			if handled {
				st.DftpUsed = true
				trace("TX", DTCPDftpCreateNativeRespOk)
				if err := c.SendLine(DTCPDftpCreateNativeRespOk, ""); err != nil {
					return st, err
				}
			} else {
				trace("TX", DTCPDftpCreateNativeRespNone)
				if err := c.SendLine(DTCPDftpCreateNativeRespNone, ""); err != nil {
					return st, err
				}
			}
		case DTCPDfileFinishOK, DTCPDfileBatchOK, DTCPFinish, DTCPFinishOK, DTCPDftpSendOver, DTCPDftpsendOK:
			st.Finished = true
			return st, nil
		case DTCPSendPreviewRest:
			if hooks.OnSendPreviewRest != nil {
				hooks.OnSendPreviewRest()
			}
		case DTCPNegotiate:
			st.NegotiateArg = cmd.Arg
			if hooks.OnNegotiate != nil {
				hooks.OnNegotiate(cmd.Arg)
			}
		case "DfilePercent", DTCPDftpTransPcs:
			if hooks.OnPercent != nil {
				hooks.OnPercent(cmd.Arg)
			}
		case DTCPKeepAlive:
			trace("TX", DTCPKeepAliveACK)
			_ = c.SendLine(DTCPKeepAliveACK, "")
		case DTCPCancel:
			trace("TX", DTCPCancelACK)
			_ = c.SendLine(DTCPCancelACK, "")
			st.Canceled = true
			return st, nil
		case DTCPCancelACK, DTCPCancelOK:
			st.Canceled = true
			return st, nil
		case DTCPReject, DTCPRejectOK:
			st.Rejected = true
			return st, nil
		}
	}
}

// RunDTCPSenderInteractive drives the file-sender side of DTCP:Cmd with
// real-device DTCP:Data preview and 75s user-acceptance timeout.
func (c *DTCPTextConn) RunDTCPSenderInteractive(version int, hooks DTCPSenderHooks) (DTCPState, error) {
	var st DTCPState
	if err := c.SendLine(DTCPVersionCmd, DTCPProtocolVersion(version)); err != nil {
		return st, err
	}
	for {
		cmd, err := c.ReadCommand(15 * time.Second)
		if err != nil {
			return st, err
		}
		if cmd.Name == DTCPVersionCmd {
			v, err := parseVersion(cmd.Arg)
			if err != nil {
				return st, err
			}
			st.PeerVersion = v
			c.Version = v
			break
		}
	}

	sess, err := c.ReadSession(15 * time.Second)
	if err != nil {
		return st, err
	}
	st.Session = sess
	wireSess := "-" + sess
	if hooks.OnSession != nil {
		if err := hooks.OnSession(wireSess); err != nil {
			return st, err
		}
	}

	// Wait for previewOK and confirm (user may take up to ~60s to tap Accept on phone).
	for !st.Confirmed {
		cmd, err := c.ReadCommand(75 * time.Second)
		if err != nil {
			return st, fmt.Errorf("dtcp wait confirm: %w", err)
		}
		switch cmd.Name {
		case DTCPPreviewOK:
			st.PreviewOK = true
			if hooks.OnPreviewOK != nil {
				hooks.OnPreviewOK()
			}
		case DTCPConfirm:
			st.Confirmed = true
			if hooks.OnConfirm != nil {
				hooks.OnConfirm()
			}
		case DTCPSpaceOK:
			// Peer confirmed sufficient storage space before sending confirm.
		case DTCPSendPreviewRest:
			if hooks.OnSendPreviewRest != nil {
				hooks.OnSendPreviewRest()
			}
		case DTCPNegotiate:
			st.NegotiateArg = cmd.Arg
			if hooks.OnNegotiate != nil {
				hooks.OnNegotiate(cmd.Arg)
			}
		case DTCPReject, DTCPRejectOK:
			st.Rejected = true
			return st, fmt.Errorf("dtcp: receiver rejected transfer (%s, previewOK=%t, version=%d)", cmd.Name, st.PreviewOK, st.PeerVersion)
		case DTCPCancel, DTCPCancelACK, DTCPCancelOK:
			st.Canceled = true
			return st, errors.New("dtcp: receiver canceled transfer")
		case DTCPNotEnoughSpace:
			return st, errors.New("dtcp: receiver has insufficient storage space")
		case DTCPKeepAlive:
			_ = c.SendLine(DTCPKeepAliveACK, "")
		}
	}

	if err := c.SendLine(DTCPDfileStartServer, ""); err != nil {
		return st, err
	}
	st.DFileReq = true

	for {
		cmd, err := c.ReadCommand(30 * time.Second)
		if err != nil {
			return st, fmt.Errorf("dtcp wait DfileStartServerOk: %w", err)
		}
		switch cmd.Name {
		case DTCPDfileStartOK:
			st.DFileOK = true
			if hooks.OnSendDFile != nil {
				if err := hooks.OnSendDFile(); err != nil {
					_ = c.SendLine(DTCPCancel, "")
					return st, err
				}
			}
			if err := c.SendLine(DTCPDfileFinishOK, ""); err != nil {
				return st, err
			}
			st.Finished = true
			// Drain optional DfilePercent#100 / EOF briefly so the phone closes cleanly.
			for i := 0; i < 4; i++ {
				tail, terr := c.ReadCommand(1500 * time.Millisecond)
				if terr != nil {
					break
				}
				if tail.Name == "DfilePercent" {
					if hooks.OnPercent != nil {
						hooks.OnPercent(tail.Arg)
					}
					if tail.Arg == "100" {
						break
					}
				} else if tail.Name == DTCPFinishOK || tail.Name == DTCPFinish || tail.Name == DTCPDfileFinishOK {
					break
				}
			}
			return st, nil
		case DTCPKeepAlive:
			_ = c.SendLine(DTCPKeepAliveACK, "")
		case DTCPCancel, DTCPCancelACK, DTCPCancelOK, DTCPReject, DTCPRejectOK:
			st.Canceled = cmd.Name == DTCPCancel || cmd.Name == DTCPCancelACK || cmd.Name == DTCPCancelOK
			st.Rejected = cmd.Name == DTCPReject || cmd.Name == DTCPRejectOK
			return st, errors.New("dtcp: receiver aborted before DFile (" + cmd.Name + ")")
		}
	}
}

func parseVersion(s string) (int, error) {
	if s == "" {
		return 0, errors.New("dtcp: empty version")
	}
	v := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 0, errors.New("dtcp: bad version " + s)
		}
		v = v*10 + int(ch-'0')
	}
	return v, nil
}
