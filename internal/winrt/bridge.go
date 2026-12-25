// Package winrt drives the standalone honshare-winrt.exe WinRT helper process
// over stdin/stdout JSON-lines for Windows BLE advertising, active scanning,
// GATT Server & Client (0xFE35 / 2A00 / 2A01), and Wi-Fi Direct Legacy AP GO.
package winrt

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// AdapterInfo is returned by Bridge.Info().
type AdapterInfo struct {
	RadioName              string `json:"radio_name"`
	RadioVendor            string `json:"radio_vendor"`
	RadioDriver            string `json:"radio_driver"`
	RadioHardware          string `json:"radio_hardware"`
	BtMac                  string `json:"bt_mac"`
	ExtAdvSupported        bool   `json:"ext_adv_supported"`
	PeripheralSupported    bool   `json:"peripheral_supported"`
	WifiChannel            int    `json:"wifi_channel"`
	WifiFreq               int    `json:"wifi_freq"`
	P2pMac                 string `json:"p2p_mac"`
	P2pIP                  string `json:"p2p_ip"`
	Hostname               string `json:"hostname"`
	IntelIoctlAvailable    bool   `json:"intel_ioctl_available"`
	IntelIoctlVendor       string `json:"intel_ioctl_vendor"`
	IntelApiVer            int    `json:"intel_api_ver"`
	RealtekIoctlAvailable  bool   `json:"realtek_ioctl_available"`
	RealtekDllAvailable    bool   `json:"realtek_dll_available"`
	RealtekDllPath         string `json:"realtek_dll_path"`
	QualcommHciAvailable   bool   `json:"qualcomm_hci_available"`
	MediaTekIoctlAvailable bool   `json:"mediatek_ioctl_available"`
	IntelPieAvailable      bool   `json:"intel_pie_available"`
	IntelPiePath           string `json:"intel_pie_path"`
}

// Publisher is a supplemental, non-connectable WinRT advertisement.
// Alternatives with the same group are attempted in preference order.
type Publisher struct {
	Group        string `json:"group"`
	Extended     bool   `json:"extended"`
	Manufacturer []byte `json:"manufacturer,omitempty"`
	Service      []byte `json:"service,omitempty"`
}

// AdvSlot defines one coordinated BLE ADV_IND + SCAN_RSP pair for OEM multi-adv
// backends (native drivers or external components).
type AdvSlot struct {
	MfgCompany   int
	MfgData      []byte
	SvcUUID      int
	SvcData      []byte
	RawAdv       []byte
	RawScanRsp   []byte
	RandomMac    []byte
	IncludeFlags *bool
}

// AdvStartReq configures BLE advertising + GATT server startup.
type AdvStartReq struct {
	Compatibility []Publisher
	// Backend selects the BLE advertising backend:
	//   - "winrt" (safe default): pure Windows WinRT APIs
	//   - "intel-ioctl" (opt-in): direct Win32 IOCTL to Intel OEM BT multi-adv driver (HONOR/Huawei GUIDs)
	//   - "realtek-ioctl" (opt-in): direct Win32 IOCTL to Realtek \\.\BtFilter driver (no DLL)
	//   - "realtek-dll" (opt-in): decoupled dynamic loader for external RealtekBTHuawei.dll
	//   - "qualcomm-hci" (opt-in): direct Windows BT radio IOCTL_BTH_HCI_VENDOR_COMMAND (0xFD54)
	//   - "mediatek-ioctl" (opt-in): direct Win32 IOCTL to MediaTek \\.\mtkbtfilter driver (no DLL)
	//   - "auto-oem" (opt-in): tries intel-ioctl -> realtek-ioctl -> qualcomm-hci -> mediatek-ioctl -> realtek-dll -> winrt fallback
	Backend          string
	RealtekDll       string
	DriversDir       string
	GattDiscoverable *bool
	IncludeFlags     *bool
	IntervalUnits    int
	Slots            []AdvSlot

	MfgCompany      int
	MfgData         []byte
	ExtMfgData      []byte
	SvcUUID         int
	SvcData         []byte
	SingleSvcData   []byte
	GattServiceData []byte
	SecMfgData      []byte
	SecSvcData      []byte
	UseExtended     bool
	SingleLegacy    bool
	DualLegacy      bool
	MfgLegacy       *bool
	SvcLegacy       *bool
	GattServer      bool
}

// P2pInfo is returned by Bridge.P2pStart().
type P2pInfo struct {
	SSID       string `json:"ssid"`
	Passphrase string `json:"passphrase"`
	GoIP       string `json:"go_ip"`
	P2pMac     string `json:"p2p_mac"`
	Channel    int    `json:"channel"`
	Freq       int    `json:"freq"`
	Status     string `json:"status"`
	Transport  string `json:"transport"` // "wfd" or "hotspot"
}

// P2pGCInfo is returned by Bridge.P2pConnectGC().
type P2pGCInfo struct {
	LocalIP   string `json:"local_ip"`
	SSID      string `json:"ssid"`
	Profile   string `json:"profile"`
	Connected bool   `json:"connected"`
}

// BLEAdvMfg is one Manufacturer Specific Data section from a scanned BLE adv.
type BLEAdvMfg struct {
	Company uint16
	Data    []byte
}

// BLEAdvSection is one raw AD section (e.g. 0x16 Service Data) from a scanned BLE adv.
type BLEAdvSection struct {
	Type byte
	Data []byte
}

// BLEAdvEvent is emitted for each scanned HONOR/HUAWEI BLE advertisement.
type BLEAdvEvent struct {
	Addr      string
	AddrType  string
	AdvType   string
	RSSI      int
	LocalName string
	Mfg       []BLEAdvMfg
	Sections  []BLEAdvSection
}

// GattStream exposes a BLE GATT Server or Client connection as an io.ReadWriteCloser
// carrying raw CCMP bytes (no extra framing), with optional SetReadDeadline support.
type GattStream struct {
	bridge   *Bridge
	isServer bool
	id       string // device_id for server, conn_id for client
	charUUID string // "2A01" or "2A03" for server notify
	addr     string
	mtu      int

	inCh     chan []byte
	rem      []byte
	dlMu     sync.Mutex
	deadline time.Time
	dlBump   chan struct{}
	closeMu  sync.Mutex
	closed   bool
	doneCh   chan struct{}
}

func newGattStream(b *Bridge, isServer bool, id, charUUID, addr string, mtu int) *GattStream {
	if mtu <= 0 {
		mtu = 23
	}
	return &GattStream{
		bridge:   b,
		isServer: isServer,
		id:       id,
		charUUID: charUUID,
		addr:     addr,
		mtu:      mtu,
		inCh:     make(chan []byte, 256),
		dlBump:   make(chan struct{}, 1),
		doneCh:   make(chan struct{}),
	}
}

// SetReadDeadline sets the read deadline for subsequent or in-progress Read calls.
// A zero time disables the deadline.
func (g *GattStream) SetReadDeadline(t time.Time) error {
	g.dlMu.Lock()
	g.deadline = t
	g.dlMu.Unlock()
	select {
	case g.dlBump <- struct{}{}:
	default:
	}
	return nil
}

// ID returns device_id (server) or conn_id (client).
func (g *GattStream) ID() string { return g.id }

// Addr returns the peer Bluetooth address (populated for client streams).
func (g *GattStream) Addr() string { return g.addr }

// MTU returns the negotiated ATT MTU.
func (g *GattStream) MTU() int { return g.mtu }

// IsServer reports whether this stream was accepted on the local GATT server.
func (g *GattStream) IsServer() bool { return g.isServer }

func (g *GattStream) push(data []byte) {
	if len(data) == 0 {
		return
	}
	cp := append([]byte(nil), data...)
	select {
	case <-g.doneCh:
		return
	case g.inCh <- cp:
	default:
		// Channel full; drop oldest to keep stdout reader unblocked.
		select {
		case <-g.inCh:
		default:
		}
		select {
		case g.inCh <- cp:
		default:
		}
	}
}

func (g *GattStream) closeLocal() {
	g.closeMu.Lock()
	if !g.closed {
		g.closed = true
		close(g.doneCh)
	}
	g.closeMu.Unlock()
}

// Read reads incoming bytes (GATT writes on server, GATT notifications on client).
func (g *GattStream) Read(p []byte) (int, error) {
	if len(g.rem) > 0 {
		n := copy(p, g.rem)
		g.rem = g.rem[n:]
		return n, nil
	}
	for {
		g.dlMu.Lock()
		dl := g.deadline
		g.dlMu.Unlock()

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(rem)
			timerCh = timer.C
		}

		select {
		case chunk := <-g.inCh:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, chunk)
			if n < len(chunk) {
				g.rem = chunk[n:]
			}
			return n, nil
		case <-g.doneCh:
			if timer != nil {
				timer.Stop()
			}
			// Drain any buffered chunk before returning EOF.
			select {
			case chunk := <-g.inCh:
				n := copy(p, chunk)
				if n < len(chunk) {
					g.rem = chunk[n:]
				}
				return n, nil
			default:
				return 0, io.EOF
			}
		case <-timerCh:
			return 0, os.ErrDeadlineExceeded
		case <-g.dlBump:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

// Write sends bytes to the peer (server Notify on 2A01, client Write on 2A00).
func (g *GattStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	select {
	case <-g.doneCh:
		return 0, io.ErrClosedPipe
	default:
	}
	b64 := base64.StdEncoding.EncodeToString(p)
	if g.isServer {
		ch := g.charUUID
		if ch == "" {
			ch = "2A01"
		}
		_, err := g.bridge.call("gatt_server_notify", map[string]any{
			"device_id": g.id,
			"char":      ch,
			"data":      b64,
		}, 12*time.Second)
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	_, err := g.bridge.call("gatt_client_write", map[string]any{
		"conn_id": g.id,
		"data":    b64,
	}, 15*time.Second)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the stream (and disconnects the remote GATT client if client-side).
func (g *GattStream) Close() error {
	g.closeLocal()
	if g.isServer {
		g.bridge.removeServerStream(g.id, g)
		return nil
	}
	g.bridge.removeClientStream(g.id, g)
	_, err := g.bridge.call("gatt_client_disconnect", map[string]any{
		"conn_id": g.id,
	}, 5*time.Second)
	return err
}

// Bridge manages the honshare-winrt.exe subprocess.
type Bridge struct {
	binPath string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex

	nextReqID atomic.Uint64
	respMu    sync.Mutex
	pending   map[string]chan rpcResp

	streamMu      sync.Mutex
	serverStreams map[string]*GattStream // keyed by device_id
	clientStreams map[string]*GattStream // keyed by conn_id

	readyCh chan struct{}
	doneCh  chan struct{}
	closeMu sync.Mutex
	closed  bool

	// Event callbacks (invoked asynchronously so bridge I/O never blocks).
	OnAdvertising    func(tag, status, reason string)
	OnBLEAdv         func(ev BLEAdvEvent)
	OnGattServerConn func(stream *GattStream)
	OnLog            func(msg string)
}

type rpcResp struct {
	OK    bool
	Data  json.RawMessage
	Error string
}

type wireEnvelope struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	OK    bool            `json:"ok"`
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

// LocateBinary searches standard locations for honshare-winrt.exe.
func LocateBinary(explicit string) (string, error) {
	candidates := []string{}
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if env := os.Getenv("HONSHARE_WINRT_BIN"); env != "" {
		candidates = append(candidates, env)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "honshare-winrt.exe"))
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "honshare-winrt.exe"),
			filepath.Join(wd, "..", "honshare-winrt.exe"),
			filepath.Join(wd, "..", "..", "honshare-winrt.exe"),
		)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			if abs != "" {
				return abs, nil
			}
			return c, nil
		}
	}
	return "", errors.New("winrt: honshare-winrt.exe not found (run scripts/build.ps1 or set -winrt / HONSHARE_WINRT_BIN)")
}

// Start launches honshare-winrt.exe and waits for its ready event.
func Start(binPath string) (*Bridge, error) {
	return StartWithDrivers(binPath, "")
}

// StartWithDrivers gives discovery and Wi-Fi Direct the same optional directory as advertising.
func StartWithDrivers(binPath, driversDir string) (*Bridge, error) {
	resolved, err := LocateBinary(binPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(resolved)
	if driversDir != "" {
		path, err := filepath.Abs(driversDir)
		if err != nil {
			return nil, err
		}
		cmd.Env = append(os.Environ(), "HSHARE_DRIVERS_DIR="+path)
	}
	hideConsole(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return nil, fmt.Errorf("winrt start %s: %w", resolved, err)
	}

	b := &Bridge{
		binPath:       resolved,
		cmd:           cmd,
		stdin:         stdin,
		pending:       make(map[string]chan rpcResp),
		serverStreams: make(map[string]*GattStream),
		clientStreams: make(map[string]*GattStream),
		readyCh:       make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go b.readLoop(stdout)

	select {
	case <-b.readyCh:
		return b, nil
	case <-b.doneCh:
		return nil, errors.New("winrt: helper exited before ready")
	case <-time.After(6 * time.Second):
		_ = b.Close()
		return nil, errors.New("winrt: timeout waiting for helper ready")
	}
}

func (b *Bridge) readLoop(r io.Reader) {
	defer func() {
		close(b.doneCh)
		b.failAllPending("winrt bridge exited")
		b.closeAllStreams()
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	readyOnce := sync.Once{}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var env wireEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		switch env.Type {
		case "resp":
			b.respMu.Lock()
			ch := b.pending[env.ID]
			delete(b.pending, env.ID)
			b.respMu.Unlock()
			if ch != nil {
				ch <- rpcResp{OK: env.OK, Data: env.Data, Error: env.Error}
			}
		case "event":
			if env.Event == "ready" {
				readyOnce.Do(func() { close(b.readyCh) })
				continue
			}
			b.handleEvent(env.Event, env.Data)
		}
	}
}

func (b *Bridge) handleEvent(name string, raw json.RawMessage) {
	switch name {
	case "adv_status", "gatt_adv_status", "scan_status":
		var wire struct{ Tag, Status, Error string }
		if b.OnAdvertising != nil && json.Unmarshal(raw, &wire) == nil {
			if name == "scan_status" {
				wire.Tag = "scan"
			}
			if name == "gatt_adv_status" {
				wire.Tag = "gatt"
			}
			b.OnAdvertising(wire.Tag, wire.Status, wire.Error)
		}
	case "ble_adv":
		if b.OnBLEAdv == nil {
			return
		}
		var wire struct {
			Addr      string `json:"addr"`
			AddrType  string `json:"addr_type"`
			AdvType   string `json:"adv_type"`
			RSSI      int    `json:"rssi"`
			LocalName string `json:"local_name"`
			Mfg       []struct {
				Company int    `json:"company"`
				Data    string `json:"data"`
			} `json:"mfg"`
			Sections []struct {
				Type int    `json:"type"`
				Data string `json:"data"`
			} `json:"sections"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return
		}
		ev := BLEAdvEvent{
			Addr:      wire.Addr,
			AddrType:  wire.AddrType,
			AdvType:   wire.AdvType,
			RSSI:      wire.RSSI,
			LocalName: wire.LocalName,
		}
		for _, m := range wire.Mfg {
			if db, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
				ev.Mfg = append(ev.Mfg, BLEAdvMfg{Company: uint16(m.Company), Data: db})
			}
		}
		for _, s := range wire.Sections {
			if db, err := base64.StdEncoding.DecodeString(s.Data); err == nil {
				ev.Sections = append(ev.Sections, BLEAdvSection{Type: byte(s.Type), Data: db})
			}
		}
		b.OnBLEAdv(ev)

	case "gatt_server_connect":
		var wire struct {
			DeviceID string `json:"device_id"`
			Char     string `json:"char"`
			MTU      int    `json:"mtu"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || wire.DeviceID == "" {
			return
		}
		// Only open stream for primary 2A01 (or if not yet tracked).
		notifyChar := wire.Char
		if notifyChar == "" {
			notifyChar = "2A01"
		}
		b.getOrCreateServerStream(wire.DeviceID, notifyChar, wire.MTU)

	case "gatt_server_write":
		var wire struct {
			DeviceID string `json:"device_id"`
			Char     string `json:"char"`
			MTU      int    `json:"mtu"`
			Data     string `json:"data"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return
		}
		db, err := base64.StdEncoding.DecodeString(wire.Data)
		if err != nil {
			return
		}
		devID := wire.DeviceID
		if devID == "" {
			devID = "default"
		}
		notifyChar := "2A01"
		if wire.Char == "2A02" {
			notifyChar = "2A03"
		}
		st := b.getOrCreateServerStream(devID, notifyChar, wire.MTU)
		st.push(db)

	case "gatt_server_disconnect":
		var wire struct {
			DeviceID string `json:"device_id"`
			Char     string `json:"char"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return
		}
		if wire.Char != "" && wire.Char != "2A01" {
			return
		}
		b.streamMu.Lock()
		st := b.serverStreams[wire.DeviceID]
		delete(b.serverStreams, wire.DeviceID)
		b.streamMu.Unlock()
		if st != nil {
			st.closeLocal()
		}

	case "gatt_client_notify":
		var wire struct {
			ConnID string `json:"conn_id"`
			Data   string `json:"data"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return
		}
		db, err := base64.StdEncoding.DecodeString(wire.Data)
		if err != nil {
			return
		}
		b.streamMu.Lock()
		st := b.clientStreams[wire.ConnID]
		b.streamMu.Unlock()
		if st != nil {
			st.push(db)
		}

	case "gatt_client_disconnect":
		var wire struct {
			ConnID string `json:"conn_id"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return
		}
		b.streamMu.Lock()
		st := b.clientStreams[wire.ConnID]
		delete(b.clientStreams, wire.ConnID)
		b.streamMu.Unlock()
		if st != nil {
			st.closeLocal()
		}

	case "log":
		if b.OnLog != nil {
			var wire struct {
				Msg string `json:"msg"`
			}
			if json.Unmarshal(raw, &wire) == nil && wire.Msg != "" {
				go b.OnLog(wire.Msg)
			}
		}
	}
}

func (b *Bridge) getOrCreateServerStream(devID, notifyChar string, mtu int) *GattStream {
	b.streamMu.Lock()
	st, ok := b.serverStreams[devID]
	if !ok {
		st = newGattStream(b, true, devID, notifyChar, "", mtu)
		b.serverStreams[devID] = st
	}
	cb := b.OnGattServerConn
	b.streamMu.Unlock()
	if !ok && cb != nil {
		go cb(st)
	}
	return st
}

func (b *Bridge) removeServerStream(devID string, st *GattStream) {
	b.streamMu.Lock()
	if b.serverStreams[devID] == st {
		delete(b.serverStreams, devID)
	}
	b.streamMu.Unlock()
}

func (b *Bridge) removeClientStream(connID string, st *GattStream) {
	b.streamMu.Lock()
	if b.clientStreams[connID] == st {
		delete(b.clientStreams, connID)
	}
	b.streamMu.Unlock()
}

func (b *Bridge) failAllPending(reason string) {
	b.respMu.Lock()
	for id, ch := range b.pending {
		ch <- rpcResp{OK: false, Error: reason}
		delete(b.pending, id)
	}
	b.respMu.Unlock()
}

func (b *Bridge) closeAllStreams() {
	b.streamMu.Lock()
	for k, s := range b.serverStreams {
		s.closeLocal()
		delete(b.serverStreams, k)
	}
	for k, s := range b.clientStreams {
		s.closeLocal()
		delete(b.clientStreams, k)
	}
	b.streamMu.Unlock()
}

func (b *Bridge) call(cmd string, args map[string]any, timeout time.Duration) (json.RawMessage, error) {
	select {
	case <-b.doneCh:
		return nil, errors.New("winrt: bridge is closed")
	default:
	}

	reqID := fmt.Sprintf("r%d", b.nextReqID.Add(1))
	payload := map[string]any{
		"id":  reqID,
		"cmd": cmd,
	}
	for k, v := range args {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')

	ch := make(chan rpcResp, 1)
	b.respMu.Lock()
	b.pending[reqID] = ch
	b.respMu.Unlock()

	b.wmu.Lock()
	_, werr := b.stdin.Write(raw)
	b.wmu.Unlock()
	if werr != nil {
		b.respMu.Lock()
		delete(b.pending, reqID)
		b.respMu.Unlock()
		return nil, fmt.Errorf("winrt write %s: %w", cmd, werr)
	}

	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	select {
	case resp := <-ch:
		if !resp.OK {
			return nil, fmt.Errorf("winrt %s: %s", cmd, resp.Error)
		}
		return resp.Data, nil
	case <-b.doneCh:
		return nil, fmt.Errorf("winrt %s: bridge exited", cmd)
	case <-time.After(timeout):
		b.respMu.Lock()
		delete(b.pending, reqID)
		b.respMu.Unlock()
		return nil, fmt.Errorf("winrt %s: timed out after %v", cmd, timeout)
	}
}

func (b *Bridge) Exited() bool {
	select {
	case <-b.doneCh:
		return true
	default:
		return false
	}
}

// Info queries local Bluetooth MAC, BLE capabilities, current Wi-Fi channel/freq, and P2P adapter info.
func (b *Bridge) Info() (*AdapterInfo, error) {
	raw, err := b.call("info", nil, 8*time.Second)
	if err != nil {
		return nil, err
	}
	var info AdapterInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// AdvStart starts BLE GATT server (0xFE35) and HONOR/HUAWEI BLE advertisements.
func (b *Bridge) AdvStart(req AdvStartReq) (map[string]any, error) {
	company := req.MfgCompany
	if company == 0 {
		company = 0x027D
	}
	svcUUID := req.SvcUUID
	if svcUUID == 0 {
		svcUUID = 0xFE35
	}
	backend := req.Backend
	if backend == "" {
		backend = "winrt"
	}
	args := map[string]any{
		"backend":       backend,
		"mfg_company":   company,
		"svc_uuid":      svcUUID,
		"use_extended":  req.UseExtended,
		"single_legacy": req.SingleLegacy,
		"dual_legacy":   req.DualLegacy,
		"gatt_server":   req.GattServer,
	}
	if req.RealtekDll != "" {
		args["realtek_dll"] = req.RealtekDll
	}
	if req.DriversDir != "" {
		args["drivers_dir"] = req.DriversDir
	}
	if req.GattDiscoverable != nil {
		args["gatt_discoverable"] = *req.GattDiscoverable
	}
	if req.IncludeFlags != nil {
		args["include_flags"] = *req.IncludeFlags
	}
	if req.IntervalUnits > 0 {
		args["interval_units"] = req.IntervalUnits
	}
	if len(req.Slots) > 0 {
		wireSlots := make([]map[string]any, 0, len(req.Slots))
		for _, s := range req.Slots {
			sc := s.MfgCompany
			if sc == 0 {
				sc = company
			}
			su := s.SvcUUID
			if su == 0 {
				su = svcUUID
			}
			m := map[string]any{
				"mfg_company": sc,
				"svc_uuid":    su,
			}
			if len(s.MfgData) > 0 {
				m["mfg_data"] = base64.StdEncoding.EncodeToString(s.MfgData)
			}
			if len(s.SvcData) > 0 {
				m["svc_data"] = base64.StdEncoding.EncodeToString(s.SvcData)
			}
			if len(s.RawAdv) > 0 {
				m["raw_adv"] = base64.StdEncoding.EncodeToString(s.RawAdv)
			}
			if len(s.RawScanRsp) > 0 {
				m["raw_scan_rsp"] = base64.StdEncoding.EncodeToString(s.RawScanRsp)
			}
			if len(s.RandomMac) > 0 {
				m["random_mac"] = base64.StdEncoding.EncodeToString(s.RandomMac)
			}
			if s.IncludeFlags != nil {
				m["include_flags"] = *s.IncludeFlags
			}
			wireSlots = append(wireSlots, m)
		}
		args["slots"] = wireSlots
	}
	if len(req.MfgData) > 0 {
		args["mfg_data"] = base64.StdEncoding.EncodeToString(req.MfgData)
	}
	if len(req.ExtMfgData) > 0 {
		args["ext_mfg_data"] = base64.StdEncoding.EncodeToString(req.ExtMfgData)
	}
	if len(req.SvcData) > 0 {
		args["svc_data"] = base64.StdEncoding.EncodeToString(req.SvcData)
	}
	if len(req.SingleSvcData) > 0 {
		args["single_svc_data"] = base64.StdEncoding.EncodeToString(req.SingleSvcData)
	}
	if len(req.GattServiceData) > 0 {
		args["gatt_service_data"] = base64.StdEncoding.EncodeToString(req.GattServiceData)
	}
	if req.MfgLegacy != nil {
		args["mfg_legacy"] = *req.MfgLegacy
	}
	if req.SvcLegacy != nil {
		args["svc_legacy"] = *req.SvcLegacy
	}
	if len(req.SecMfgData) > 0 {
		args["sec_mfg_data"] = base64.StdEncoding.EncodeToString(req.SecMfgData)
	}
	if len(req.SecSvcData) > 0 {
		args["sec_svc_data"] = base64.StdEncoding.EncodeToString(req.SecSvcData)
	}
	timeout := 12 * time.Second
	if len(req.Compatibility) > 0 {
		args["compatibility"] = req.Compatibility
		timeout += time.Duration(len(req.Compatibility)) * time.Second
	}
	raw, err := b.call("adv_start", args, timeout)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

// AdvStop stops BLE advertisements (and GATT advertising unless keepGatt is true).
func (b *Bridge) AdvStop(keepGatt bool) error {
	_, err := b.call("adv_stop", map[string]any{"keep_gatt": keepGatt}, 6*time.Second)
	return err
}

// AdvRearm re-enables active OEM multi-adv slots (e.g. after a BLE connection terminates
// a connectable ADV_IND handle on Intel controllers).
func (b *Bridge) AdvRearm() error {
	raw, err := b.call("adv_rearm", nil, 5*time.Second)
	if err != nil {
		return err
	}
	var res struct{ Rearmed bool }
	if json.Unmarshal(raw, &res) != nil || !res.Rearmed {
		return errors.New("driver advertising did not restart")
	}
	return nil
}

// ScanStart starts BLE advertisement scanning (active + extended).
func (b *Bridge) ScanStart(active, all bool) error {
	_, err := b.call("scan_start", map[string]any{"active": active, "all": all}, 6*time.Second)
	return err
}

// ScanStop stops BLE advertisement scanning.
func (b *Bridge) ScanStop() error {
	_, err := b.call("scan_stop", nil, 6*time.Second)
	return err
}

// GattClientConnect connects to a remote phone's 0xFE35 GATT server (2A00 write, 2A01 notify)
// and returns an io.ReadWriteCloser stream carrying raw CCMP frames.
func (b *Bridge) GattClientConnect(addr, addrType string, timeoutMs int) (*GattStream, error) {
	if addrType == "" {
		addrType = "random"
	}
	if timeoutMs <= 0 {
		timeoutMs = 15000
	}
	raw, err := b.call("gatt_client_connect", map[string]any{
		"addr":       addr,
		"addr_type":  addrType,
		"timeout_ms": timeoutMs,
	}, time.Duration(timeoutMs+5000)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	var resp struct {
		ConnID string `json:"conn_id"`
		MTU    int    `json:"mtu"`
		Addr   string `json:"addr"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	st := newGattStream(b, false, resp.ConnID, "", resp.Addr, resp.MTU)
	b.streamMu.Lock()
	b.clientStreams[resp.ConnID] = st
	b.streamMu.Unlock()
	return st, nil
}

// P2pStart starts a Windows Wi-Fi Direct Legacy AP Group Owner and returns its
// SSID, passphrase, GO IP (typically 192.168.137.1), P2P MAC, and Wi-Fi channel/freq.
func (b *Bridge) P2pStart(ssid, passphrase string) (*P2pInfo, error) {
	args := map[string]any{}
	if ssid != "" {
		args["ssid"] = ssid
	}
	if passphrase != "" {
		args["passphrase"] = passphrase
	}
	raw, err := b.call("p2p_start", args, 40*time.Second)
	if err != nil {
		return nil, err
	}
	var info P2pInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// P2pStop tears down the active Wi-Fi Direct Legacy AP Group Owner or fallback hotspot.
func (b *Bridge) P2pStop() error {
	_, err := b.call("p2p_stop", nil, 12*time.Second)
	return err
}

// P2pConnectGC joins a remote phone's Wi-Fi Direct Group Owner SSID as a
// temporary WLAN Group Client (GC) and waits for a DHCP IPv4 address.
func (b *Bridge) P2pConnectGC(ssid, passphrase string, timeoutMs int) (*P2pGCInfo, error) {
	if timeoutMs <= 0 {
		timeoutMs = 15000
	}
	raw, err := b.call("p2p_connect_gc", map[string]any{
		"ssid":       ssid,
		"passphrase": passphrase,
		"timeout_ms": timeoutMs,
	}, time.Duration(timeoutMs+5000)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	var info P2pGCInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// P2pDisconnectGC disconnects and removes the temporary WLAN GC profile.
func (b *Bridge) P2pDisconnectGC() error {
	_, err := b.call("p2p_disconnect_gc", nil, 8*time.Second)
	return err
}

// Close shuts down the helper cleanly.
func (b *Bridge) Close() error {
	b.closeMu.Lock()
	if b.closed {
		b.closeMu.Unlock()
		return nil
	}
	b.closed = true
	b.closeMu.Unlock()

	_, _ = b.call("quit", nil, 3*time.Second)
	_ = b.stdin.Close()

	select {
	case <-b.doneCh:
	case <-time.After(3 * time.Second):
		if b.cmd.Process != nil {
			_ = b.cmd.Process.Kill()
		}
	}
	_ = b.cmd.Wait()
	return nil
}
