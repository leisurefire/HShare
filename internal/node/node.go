// Package node wires the protocol pieces into a runnable HONOR Share peer:
// LAN discovery, encrypted control channel, DTCP file transfer, and an
// event stream that the CLI / web UI consume.
package node

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"honshare/internal/coap"
	"honshare/internal/dfile"
	"honshare/internal/outgoing"
	"honshare/internal/proto"
	"honshare/internal/ui"
	"honshare/internal/winrt"
)

// Event is a notification for the UI/CLI.
type Event struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"` // device_found, device_lost, incoming, accept, progress, file, done, error, text, log
	Summary string    `json:"summary,omitempty"`
	Message string    `json:"message,omitempty"`
	Data    any       `json:"data,omitempty"`
}

// Config configures a Node.
type Config struct {
	KeepBLEScanner      bool // Allow outgoing transfers even if GATT advertising fails.
	Nickname            string
	BtName              string
	DeviceType          int
	TCPPort             int // control channel listen port
	UDPPort             int // discovery beacon port
	ReceiveDir          string
	StartHidden         bool
	ShareDir            string // directory allowed for sending via UI (optional)
	AutoAccept          bool
	RequireDFileSession bool   // Only save DFile data for accepted BLE sessions.
	Summary             string // stable 32-hex device summary; generated if empty
	BeaconEvery         time.Duration
	// UDID is the 64-hex device identifier advertised in the real HONOR
	// CoAP device_discover payload. Generated if empty.
	UDID string
	// CoAP enables the real HONOR CoAP discovery layer (UDP 5684
	// device_discover + UDP 5700 share_discover).
	CoAP bool
	// DFilePort is the UDP port for the real DFile (nstackx_dfile) receiver.
	// 0 = the HONOR default 63127. -1 = disabled.
	DFilePort int
	// DTCPPort is the TCP port for the real DTCP text command channel
	// (receiver role, runs the captured Huawei.DTCP handshake and then hands
	// over to the DFile receiver). 0 = default 57849. -1 = disabled.
	DTCPPort int
	// AppActive advertises the PC beacon as "appActive:true,nScore:100" — the
	// state the real PC emits while its HONOR Share (OfficeCenter) UI is open.
	AppActive bool
	// BLE enables real-device HONOR/HUAWEI Share BLE discovery, GATT server/client,
	// CCMP crypto, and Wi-Fi Direct Legacy AP GO via honshare-winrt.exe.
	BLE bool
	// BLEBackend selects the BLE advertising driver backend:
	//   - "winrt" (safe default): pure Windows WinRT APIs only
	//   - "intel-ioctl" (opt-in): direct Win32 IOCTL to Intel OEM BT multi-adv driver
	//   - "realtek-ioctl" (opt-in): zero-DLL Win32 IOCTL to Realtek BtFilter multi-adv driver
	//   - "qualcomm-hci" (opt-in): zero-DLL BluetoothAPIs HCI vendor command (0xFD54)
	//   - "mediatek-ioctl" (opt-in): zero-DLL Win32 IOCTL to MediaTek mtkbtfilter driver
	//   - "realtek-dll" (opt-in): decoupled external loader for RealtekBTHuawei.dll
	//   - "auto-oem" (opt-in): tries intel-ioctl -> realtek-ioctl -> qualcomm-hci -> mediatek-ioctl -> realtek-dll -> winrt
	BLEBackend string
	// RealtekDLL optionally specifies an explicit path to RealtekBTHuawei.dll for realtek-dll backend.
	RealtekDLL string
	// DriversDir optionally specifies a decoupled external driver directory (overrides default drivers/ search).
	DriversDir string
	// ProtocolStack selects which discovery/interop stack profile to advertise:
	//   - "dual" (default): interoperates with both HONOR Share and Huawei Share (HarmonyOS)
	//   - "honor": HONOR Share profile (flags 0x5389, 0x0E/0x0F + 0x1F/0x2F)
	//   - "huawei": Huawei Share profile (flags 0x53F8, 3-slot 0x0E/0x0F + 0x1E + 0x1F/0x2F)
	ProtocolStack string
	// BLEAdvMode selects the Windows WinRT BLE advertising strategy (used when backend="winrt"):
	// "single-legacy" (default), "single-0e-name", "gatt-0e", "gatt-0e-pure", "gatt-svc", "ext", "ext-inline", "sec", "huawei", "all".
	BLEAdvMode string
	// DebugBLE emits raw hex logs for matched HONOR/HUAWEI BLE packets (throttled).
	DebugBLE bool
	// WinRTPath overrides the path to honshare-winrt.exe (optional).
	WinRTPath string
}

// Node is a HONOR Share peer.
type Node struct {
	cfg     Config
	info    proto.DeviceInfo
	table   *proto.DeviceTable
	events  chan Event
	tcpLn   net.Listener
	udpConn *net.UDPConn
	stop    chan struct{}
	wg      sync.WaitGroup

	// CoAP discovery state (real HONOR protocol).
	coapConn                    *net.UDPConn // bound to :5684 (SO_REUSEADDR)
	coapDone                    chan struct{}
	phonePaused                 atomic.Bool
	invisible, stopUnconfirmed  atomic.Bool
	beacons                     sync.RWMutex
	local                       atomic.Pointer[localProfile]
	bleScanStatus, bleScanError string
	shareConn                   *net.UDPConn // bound to :5700 (SO_REUSEADDR)
	coapMID                     atomic.Uint32
	coapRandom                  int
	shareToken                  [6]byte
	// appActive mirrors the real PC's "appActive"/"nScore:100" beacon state:
	// set through SetAppActive when the share UI is open.
	appActive atomic.Bool

	// DFile (real HONOR file transfer) receiver.
	dfileConn   *net.UDPConn
	dfileSrv    *dfile.Server
	dfileHookMu sync.Mutex
	dfileHook   func(name string, data []byte) (handled bool, err error)
	// DTCP text command channel (real HONOR control of a DFile transfer).
	dtcpLn net.Listener

	// Real-device BLE / GATT / Wi-Fi Direct state (via honshare-winrt.exe).
	bridge                                        *winrt.Bridge
	bleMu                                         sync.Mutex
	bleCache                                      map[string]*bleAdvCache
	bleDebugSeen                                  map[string]time.Time
	p2pMu                                         sync.Mutex
	p2pWaitMu                                     sync.Mutex
	p2pWaitLn                                     net.Listener
	bleSummary                                    string
	bleAdvMode                                    string
	bleBackend                                    string
	bleBackendUsed                                string
	protocolStack                                 string
	radio                                         winrt.AdapterInfo
	discoveryNote                                 string
	bleGattStatus, bleGattError, blePublishStatus string
	bleSlots                                      int
	bleSupplemental                               map[string]string
	btMac                                         string
	wifiFreq                                      int
	rsaPriv                                       *rsa.PrivateKey
	rsaPubDER                                     []byte

	mu      sync.Mutex
	pending map[string]*Incoming // keyed by transfer id
	tasks   []TaskInfo
	nextID  atomic.Uint64
	running bool
}

// Incoming describes a transfer waiting for the user's decision (or already
// being received).
type Incoming struct {
	ID       string           `json:"id"`
	Peer     proto.DeviceInfo `json:"peer"`
	Meta     proto.MetaFrame  `json:"meta"`
	Decision chan bool        `json:"-"`
	Received chan Result      `json:"-"`
	Decided  bool             `json:"decided"`
}

// Result is the outcome of a received transfer.
type Result struct {
	Paths []string `json:"paths"`
	Err   error    `json:"-"`
	ErrS  string   `json:"error,omitempty"`
	Text  string   `json:"text,omitempty"`
}

// TaskInfo is shown in the UI for outbound/inbound transfers.
type TaskInfo struct {
	SHA256       string    `json:"sha256,omitempty"`
	ContentMatch bool      `json:"contentMatch,omitempty"`
	ID           string    `json:"id"`
	Dir          string    `json:"direction"` // send | recv
	Peer         string    `json:"peer"`
	PeerName     string    `json:"peerName"`
	Kind         string    `json:"kind"` // file | text
	Files        []string  `json:"files"`
	Bytes        int64     `json:"bytes"`
	Done         int64     `json:"done"`
	State        string    `json:"state"` // pending, accepted, running, done, rejected, error
	Error        string    `json:"error,omitempty"`
	Started      time.Time `json:"started"`
}

// New creates a Node.
func New(cfg Config) (*Node, error) {
	if cfg.Nickname == "" {
		cfg.Nickname, _ = os.Hostname()
	}
	if cfg.BtName == "" {
		cfg.BtName = cfg.Nickname
	}
	if cfg.TCPPort == 0 {
		cfg.TCPPort = proto.DefaultTCPPort
	} else if cfg.TCPPort < 0 {
		cfg.TCPPort = 0 // ephemeral
	}
	if cfg.UDPPort == 0 {
		cfg.UDPPort = proto.DefaultUDPPort
	} else if cfg.UDPPort < 0 {
		cfg.UDPPort = 0 // ephemeral
	}
	if cfg.ReceiveDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		cfg.ReceiveDir = filepath.Join(home, "Downloads", "HONOR Share")
	}
	if cfg.Summary == "" {
		cfg.Summary = proto.SummaryFromID(cfg.Nickname + "|" + cfg.BtName)
	}
	if cfg.UDID == "" {
		cfg.UDID = proto.BuildUDID(cfg.Summary)
	}
	if cfg.BeaconEvery <= 0 {
		cfg.BeaconEvery = 1500 * time.Millisecond
	}
	seed := fnv32(cfg.Summary)
	n := &Node{
		cfg:        cfg,
		table:      proto.NewDeviceTable(20 * time.Second),
		events:     make(chan Event, 256),
		stop:       make(chan struct{}),
		pending:    map[string]*Incoming{},
		bleCache:   map[string]*bleAdvCache{},
		bleSummary: proto.Summary12Hex(cfg.Summary),
		coapRandom: int(seed % 60000),
	}
	n.invisible.Store(cfg.StartHidden)
	sum6 := proto.Summary6Bytes(n.bleSummary)
	copy(n.shareToken[:], sum6[:])
	n.info = proto.DeviceInfo{
		Summary:    cfg.Summary,
		BLESummary: n.bleSummary,
		Nickname:   cfg.Nickname,
		BtName:     cfg.BtName,
		DeviceType: cfg.DeviceType,
		Port:       cfg.TCPPort,
		UDPPort:    cfg.UDPPort,
		UDID:       cfg.UDID,
	}
	n.appActive.Store(cfg.AppActive)
	return n, nil
}

// SetAppActive toggles the "appActive"/"nScore" state advertised in the
// device_discover beacon (true = HONOR Share UI open / ready to receive).
func (n *Node) SetAppActive(v bool) { n.appActive.Store(v) }

func fnv32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// Events returns the event stream (buffered; drain it or it will be dropped
// after 256 events).
func (n *Node) Events() <-chan Event { return n.events }

func (n *Node) emit(kind, summary, msg string, data any) {
	ev := Event{Time: time.Now(), Kind: kind, Summary: summary, Message: msg, Data: data}
	select {
	case n.events <- ev:
	default:
	}
}

// Info returns this node's advertised device info.
func (n *Node) Info() proto.DeviceInfo {
	info := n.info
	if p := n.local.Load(); p != nil {
		info.Nickname, info.BtName = p.nickname, p.device
	}
	return info
}

// Config returns a copy of the node config.
func (n *Node) Config() Config {
	cfg := n.cfg
	if p := n.local.Load(); p != nil {
		cfg.Nickname, cfg.BtName, cfg.ReceiveDir = p.nickname, p.device, p.dir
	}
	return cfg
}

type localProfile struct{ nickname, device, dir string }

func (n *Node) SetLocalProfile(nickname, device, dir string, commit func() error) error {
	if !n.p2pMu.TryLock() {
		return errors.New(ui.Text("直连进行中，请稍后修改资料", "Wait for Wi-Fi Direct to finish before editing your profile."))
	}
	defer n.p2pMu.Unlock()
	if err := commit(); err != nil {
		return err
	}
	n.local.Store(&localProfile{nickname, device, dir})
	return nil
}

// Start begins listening and advertising. It returns once sockets are bound.
func (n *Node) Start() error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", n.cfg.TCPPort))
	if err != nil {
		return fmt.Errorf("listen tcp :%d: %w", n.cfg.TCPPort, err)
	}
	n.tcpLn = ln
	// If the configured port was 0 (ephemeral) reflect the real port.
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		n.info.Port = tcp.Port
		n.cfg.TCPPort = tcp.Port
	}
	uc, err := listenUDP(n.cfg.UDPPort)
	if err != nil {
		ln.Close()
		return fmt.Errorf("listen udp :%d: %w", n.cfg.UDPPort, err)
	}
	n.udpConn = uc
	if ua, ok := uc.LocalAddr().(*net.UDPAddr); ok {
		n.info.UDPPort = ua.Port
		n.cfg.UDPPort = ua.Port
	}
	n.running = true
	// Real-stack listeners first, so the ports are known before the first
	// discovery beacon advertises them.
	if n.cfg.DFilePort != -1 {
		if err := n.startDFile(); err != nil {
			n.emit("error", "", "dfile receiver disabled: "+err.Error(), nil)
		}
	}
	if n.cfg.DTCPPort != -1 {
		if err := n.startDTCP(); err != nil {
			n.emit("error", "", "dtcp listener disabled: "+err.Error(), nil)
		}
	}
	n.wg.Add(3)
	go func() { defer n.wg.Done(); n.beaconLoop() }()
	go func() { defer n.wg.Done(); n.udpLoop() }()
	go func() { defer n.wg.Done(); n.acceptLoop() }()
	if n.cfg.CoAP {
		if err := n.startCoAP(); err != nil {
			// CoAP discovery is additive: the LAN beacon protocol still works.
			n.emit("error", "", "coap discovery disabled: "+err.Error(), nil)
		}
	}
	if n.cfg.BLE {
		if err := n.startBLE(); err != nil {
			n.emit("error", "", "ble real-device stack disabled: "+err.Error(), nil)
		}
	}
	return nil
}

// DTCPDefaultPort is the default TCP port for the DTCP text command channel.
const DTCPDefaultPort = 57849

// startDTCP listens for a real HONOR peer's DTCP text session. In the
// capture the connecting side is the file sender; the accepting side (us)
// runs the receiver role: version exchange, session id, previewOK, confirm,
// DfileStartServerOk, then the files arrive on the DFile UDP port.
func (n *Node) startDTCP() error {
	port := n.cfg.DTCPPort
	if port == 0 {
		port = DTCPDefaultPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return fmt.Errorf("dtcp tcp/%d: %w", port, err)
	}
	n.dtcpLn = ln
	if tcp, ok := ln.Addr().(*net.TCPAddr); ok {
		n.info.DTCPPort = tcp.Port
		n.cfg.DTCPPort = tcp.Port
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				select {
				case <-n.stop:
					return
				default:
					if errors.Is(err, net.ErrClosed) {
						return
					}
					continue
				}
			}
			go n.handleDTCP(c)
		}
	}()
	return nil
}

func (n *Node) handleDTCP(c net.Conn) {
	defer c.Close()
	if n.invisible.Load() {
		return
	}
	tc := proto.NewDTCPTextConn(c)
	session := fmt.Sprintf("%d", time.Now().UnixNano()%1000000000)
	n.emit("dtcp", "", "DTCP text session from "+c.RemoteAddr().String(), nil)
	st, err := tc.RunDTCPReceiver(proto.DTCPVersionPC, session)
	if err != nil {
		n.emit("error", "", "dtcp session: "+err.Error(), nil)
		return
	}
	n.emit("dtcp_ready", "", fmt.Sprintf("DTCP session %s ready (peer v%d, dfile=%v)", st.Session, st.PeerVersion, st.DFileOK), nil)
}

// startDFile binds the real HONOR DFile UDP receiver (default 63127) and
// starts its serve loop.
func (n *Node) startDFile() error {
	port := n.cfg.DFilePort
	if port <= 0 {
		port = proto.DFileUDPPort
	}
	uc, err := listenUDP(port)
	if err != nil {
		return fmt.Errorf("dfile udp/%d: %w", port, err)
	}
	n.dfileConn = uc
	if ua, ok := uc.LocalAddr().(*net.UDPAddr); ok {
		if !n.cfg.RequireDFileSession {
			n.info.DFilePort = ua.Port
			n.cfg.DFilePort = ua.Port
		}
	}
	srv := dfile.NewServer(uc)
	srv.MaxFileSize = 4 << 30
	srv.OnLog = func(msg string) {
		n.emit("log", "", msg, nil)
	}
	n.dfileSrv = srv
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		_ = srv.Serve(func(name string, data []byte) error {
			return n.onDFile(name, data)
		})
	}()
	return nil
}

// onDFile stores a file received through the real DFile UDP protocol and
// publishes task events.
func (n *Node) onDFile(name string, data []byte) error {
	n.dfileHookMu.Lock()
	hook := n.dfileHook
	n.dfileHookMu.Unlock()
	if hook != nil {
		if handled, err := hook(name, data); handled {
			return err
		}
	}
	if n.cfg.RequireDFileSession {
		return errors.New("DFile transfer requires an accepted session")
	}
	id := fmt.Sprintf("d%d", n.nextID.Add(1))
	n.addTask(TaskInfo{ID: id, Dir: "recv", Peer: "dfile", PeerName: "DFile", Kind: "file",
		Files: []string{name}, Bytes: int64(len(data)), Done: int64(len(data)), State: "running", Started: time.Now()})
	if err := dfile.SaveFile(n.Config().ReceiveDir)(name, data); err != nil {
		n.updateTask(id, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return err
	}
	n.updateTask(id, func(t *TaskInfo) { t.State = "done" })
	n.emit("done", "dfile", "received "+name+" ("+fmt.Sprint(len(data))+" bytes)", map[string]any{"id": id, "name": name, "size": len(data)})
	return nil
}

// startCoAP binds the real HONOR discovery sockets and starts their loops.
func (n *Node) startCoAP() error {
	c4, err := listenUDP(proto.CoAPDeviceDiscoverPort)
	if err != nil {
		return fmt.Errorf("coap udp/%d: %w", proto.CoAPDeviceDiscoverPort, err)
	}
	c5, err := listenUDP(proto.CoAPShareDiscoverPort)
	if err != nil {
		c4.Close()
		return fmt.Errorf("coap udp/%d: %w", proto.CoAPShareDiscoverPort, err)
	}
	n.coapConn = c4
	n.shareConn = c5
	done := make(chan struct{})
	n.coapDone = done
	n.wg.Add(3)
	go func() { defer n.wg.Done(); n.coapBeaconLoop(done) }()
	go func() { defer n.wg.Done(); n.coapLoop(c4) }()
	go func() { defer n.wg.Done(); n.shareLoop(c5) }()
	return nil
}

// localIPv4 returns the primary non-loopback IPv4 address, or 127.0.0.1.
func localIPv4() string {
	ifs, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil {
					return ip4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

// coapBeaconLoop sends the two real HONOR discovery beacons every second:
// a CoAP NON POST device_discover to UDP 5684 and a CoAP NON GET
// share_discover to UDP 5700.
func (n *Node) coapBeaconLoop(done <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	n.sendCoAPBeacons()
	for {
		select {
		case <-done:
			return
		case <-n.stop:
			return
		case <-t.C:
			n.sendCoAPBeacons()
		}
	}
}

func (n *Node) pcDiscoverPayload(ip string) proto.DiscoverPayload {
	// Mirrors the real HONOR OfficeCenter beacon field-for-field: identical
	// keys and key order, serviceData ending with "coapRandom:NNNN," and no
	// honshare-only fields (the phone validates this payload strictly).
	payload := proto.NewPCPayload(n.Info().Nickname, n.cfg.UDID, ip, fmt.Sprintf("%d", n.info.Port), 0)
	payload.ServiceData = proto.PCServiceData(payload.DeviceHash, "BFDE17", ip, fmt.Sprintf("%d", n.info.Port), n.coapRandom, n.appActive.Load())
	n.bleMu.Lock()
	stack := n.protocolStack
	compat := n.bleBackendUsed == "winrt" && (n.bleAdvMode == "compat" || n.bleAdvMode == "compact" || n.bleAdvMode == "gatt-0e-pure")
	pubDER := n.rsaPubDER
	n.bleMu.Unlock()
	if (stack == proto.StackHuawei || compat) && len(pubDER) >= 16 {
		if dh := proto.BLEDeviceHash(pubDER); len(dh) == 20 {
			payload.ExtendServiceData = fmt.Sprintf("summary:%X,nbVer:9,OH:1,abl:31", dh)
		}
	}
	return payload
}

// sendCoAPBeacons emits the real HONOR discovery beacons from fresh ephemeral
// UDP sockets (the real PC uses ephemeral source ports like 52377/52478, not
// 5684 itself) to every subnet-directed broadcast address and to
// 255.255.255.255.
func (n *Node) sendCoAPBeacons() {
	n.beacons.RLock()
	defer n.beacons.RUnlock()
	if n.invisible.Load() {
		return
	}
	for _, route := range discoveryRoutes() {
		n.sendCoAPOn(route)
	}
}

func (n *Node) sendCoAPOn(route discoveryRoute) {
	ip := route.source.String()
	send := func(packet []byte, port int) {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: route.source})
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
		for _, target := range []net.IP{route.broadcast, net.IPv4bcast} {
			_, _ = conn.WriteToUDP(packet, &net.UDPAddr{IP: target, Port: port})
		}
	}

	// --- device_discover (UDP 5684) ---
	// The real PC emits two beacons ~6 ms apart from two different source
	// ports: the full JSON (541 bytes) and the compact JSON (298 bytes, whose
	// single Uri-Path option is the literal "coap://IP/device_discover").
	portStr := fmt.Sprintf("%d", n.info.Port)
	payload := n.pcDiscoverPayload(ip)
	if js, err := json.Marshal(payload); err == nil {
		// The real PC appends a NUL terminator after the JSON body.
		js = append(js, 0)
		mid := uint16(n.coapMID.Add(1))
		msg := coap.NewNON(coap.CodePOST, mid)
		msg.AddStringOption(coap.OptUriPath, proto.CoAPDeviceDiscoverPath)
		msg.Payload = js
		send(msg.Encode(), proto.CoAPDeviceDiscoverPort)
	}
	compact := proto.NewPCCompactPayload(n.Info().Nickname, n.cfg.UDID, ip, portStr)
	cmid := uint16(n.coapMID.Add(1))
	cmsg := coap.NewNON(coap.CodePOST, cmid)
	cmsg.AddStringOption(coap.OptUriPath, "coap://"+ip+"/"+proto.CoAPDeviceDiscoverPath)
	cmsg.Payload = compact.MarshalCompact()
	send(cmsg.Encode(), proto.CoAPDeviceDiscoverPort)

	// --- share_discover (UDP 5700) ---
	sd := proto.BuildShareDiscover(n.Info().Nickname)
	sd.Token = n.shareToken[:]
	mid := uint16(n.coapMID.Add(1))
	g := coap.NewNON(coap.CodeGET, mid)
	g.AddStringOption(coap.OptUriPath, proto.CoAPShareDiscoverPath)
	g.Payload = sd.EncodeWire()
	send(g.Encode(), proto.CoAPShareDiscoverPort)
}

// coapLoop receives device_discover messages (UDP 5684) and answers CoAP
// requests sent directly to us.
func (n *Node) coapLoop(conn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		sz, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-n.stop:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}
		msg, err := coap.Decode(buf[:sz])
		if err != nil {
			continue
		}
		paths := msg.UriPaths()
		if len(paths) == 0 {
			continue
		}
		// The PC's second beacon sends the full URI as Uri-Path.
		path := paths[len(paths)-1]
		if strings.HasPrefix(path, "coap://") {
			if i := strings.LastIndex(path, "/"); i >= 0 {
				path = path[i+1:]
			}
		}
		uri := strings.ToLower(path + " " + strings.Join(paths, "/"))
		if !strings.Contains(uri, proto.CoAPDeviceDiscoverPath) {
			continue
		}
		// The real PC only broadcasts device_discover; it never sends a
		// unicast reply to the phone's unicast probe. Just ingest the phone's
		// payload (a trailing NUL may follow the JSON).
		payloadJSON := trimNUL(msg.Payload)
		if len(payloadJSON) == 0 {
			continue
		}
		var p proto.DiscoverPayload
		if err := json.Unmarshal(payloadJSON, &p); err != nil || p.DeviceName == "" {
			continue
		}
		n.ingestDiscovered(&p, src.IP.String())
	}
}

// trimNUL strips leading/trailing NUL bytes from a CoAP payload. Real HONOR
// phones/receivers append a trailing 0x00 to the JSON device_discover body.
func trimNUL(b []byte) []byte {
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// shareLoop receives share_discover messages (UDP 5700) and registers the
// sender as a known device.
func (n *Node) shareLoop(conn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		sz, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-n.stop:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}
		msg, err := coap.Decode(buf[:sz])
		if err != nil {
			continue
		}
		uri := strings.ToLower(strings.Join(msg.UriPaths(), "/"))
		if !strings.Contains(uri, proto.CoAPShareDiscoverPath) || len(msg.Payload) == 0 {
			continue
		}
		sd, err := proto.ParseShareDiscover(msg.Payload)
		if err != nil {
			continue
		}
		if sd.Name == "" || sd.Name == n.Info().Nickname {
			continue
		}
		// share_discover carries no UDID/hash: match by a synthetic summary.
		// The trailing bytes after the name are our optional port hint
		// (":dtcp=NNNNN,dfile=NNNNN"); a real HONOR beacon has none.
		dtcp, dfile := parseSharePortHint(sd)
		d := proto.DeviceInfo{
			Magic: proto.UDPMagic, Summary: proto.BuildDeviceHash("share:" + sd.Name),
			Nickname: sd.Name, BtName: sd.Name, DeviceType: proto.DevicePC,
			Port: proto.DefaultTCPPort, ShareProto: proto.ShareProto, ProtoVersion: proto.ProtoVersion,
			IP: src.IP.String(), DTCPPort: dtcp, DFilePort: dfile,
		}
		if isNew := n.table.Upsert(d); isNew {
			n.emit("device_found", d.Summary, d.Nickname, d)
		}
	}
}

// parseSharePortHint reads optional ":dtcp=N,dfile=M" bytes that honshare
// appends to the share_discover name field.
func parseSharePortHint(sd *proto.ShareDiscover) (dtcp, dfile int) {
	i := strings.Index(sd.Name, ":dtcp=")
	if i < 0 {
		return 0, 0
	}
	rest := sd.Name[i+1:]
	sd.Name = sd.Name[:i]
	for _, part := range strings.Split(rest, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if k == "dtcp" {
			fmt.Sscanf(v, "%d", &dtcp)
		} else if k == "dfile" {
			fmt.Sscanf(v, "%d", &dfile)
		}
	}
	return dtcp, dfile
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ingestDiscovered turns a CoAP device_discover payload into a DeviceInfo and
// publishes device_found events.
func (n *Node) ingestDiscovered(p *proto.DiscoverPayload, ip string) {
	if p.DeviceName == "" {
		return
	}
	d := p.ToDeviceInfo(ip)
	if d.Summary == n.info.Summary || (d.UDID != "" && d.UDID == n.cfg.UDID) || (d.Nickname == n.Info().Nickname && isLocalIPv4(d.IP)) {
		return
	}
	if n.table.Upsert(d) {
		n.emit("device_found", d.Summary, d.Nickname, d)
	}
}

func isLocalIPv4(ip string) bool {
	if ip == "" {
		return false
	}
	if ip == "127.0.0.1" {
		return true
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return ip == localIPv4()
	}
	for _, ifc := range ifs {
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil && ip4.String() == ip {
					return true
				}
			}
		}
	}
	return false
}

func listenUDP(port int) (*net.UDPConn, error) {
	// SO_REUSEADDR + SO_BROADCAST so that several nodes on one host (or a
	// node alongside the official HONOR stack) can share the discovery port
	// and receive broadcast beacons. Broadcast datagrams are delivered to all
	// sockets bound to the port.
	lc := net.ListenConfig{Control: reuseBroadcastControl}
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

func reuseBroadcastControl(network, address string, c syscall.RawConn) error {
	var serr error
	err := c.Control(func(fd uintptr) {
		for _, opt := range []int{syscall.SO_REUSEADDR, syscall.SO_BROADCAST} {
			if serr = syscall.SetsockoptInt(socketFD(fd), syscall.SOL_SOCKET, opt, 1); serr != nil {
				return
			}
		}
	})
	if err != nil {
		return err
	}
	return serr
}

// Stop shuts the node down.
func (n *Node) Stop() {
	if !n.running {
		return
	}
	n.running = false
	close(n.stop)
	if n.tcpLn != nil {
		n.tcpLn.Close()
	}
	if n.udpConn != nil {
		n.udpConn.Close()
	}
	if n.coapConn != nil {
		n.coapConn.Close()
	}
	if n.shareConn != nil {
		n.shareConn.Close()
	}
	if n.dfileConn != nil {
		n.dfileConn.Close()
	}
	if n.dtcpLn != nil {
		n.dtcpLn.Close()
	}
	n.stopBLE()
	n.wg.Wait()
}

// Devices lists currently known peers.
func (n *Node) Devices() []proto.DeviceInfo {
	list := n.table.List()
	sort.Slice(list, func(i, j int) bool { return list[i].Nickname < list[j].Nickname })
	return list
}

// Tasks returns a snapshot of transfer tasks.
func (n *Node) Tasks() []TaskInfo {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]TaskInfo, len(n.tasks))
	copy(out, n.tasks)
	return out
}

// Pending returns incoming transfers awaiting a decision.
func (n *Node) Pending() []*Incoming {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]*Incoming, 0, len(n.pending))
	for _, p := range n.pending {
		if !p.Decided {
			out = append(out, p)
		}
	}
	return out
}

// Resolve finds a peer by summary, BLE summary, BLE addr, nickname, btname,
// or unique case-insensitive substring match.
func (n *Node) Resolve(target string) (proto.DeviceInfo, error) {
	if d, ok := n.table.Get(target); ok {
		return d, nil
	}
	devs := n.table.List()
	for _, d := range devs {
		if strings.EqualFold(d.Nickname, target) || strings.EqualFold(d.BtName, target) {
			return d, nil
		}
	}
	low := strings.ToLower(strings.TrimSpace(target))
	if low != "" {
		var matches []proto.DeviceInfo
		for _, d := range devs {
			if strings.Contains(strings.ToLower(d.Nickname), low) ||
				strings.Contains(strings.ToLower(d.BtName), low) ||
				strings.Contains(strings.ToLower(d.Summary), low) ||
				(d.BLESummary != "" && strings.Contains(strings.ToLower(d.BLESummary), low)) {
				matches = append(matches, d)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
	}
	return proto.DeviceInfo{}, fmt.Errorf("device %q not found (run devices scan first)", target)
}

// Decide answers a pending incoming transfer.
func (n *Node) Decide(id string, accept bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	p := n.pending[id]
	if p == nil || p.Decided {
		return errors.New("no such incoming transfer")
	}
	select {
	case p.Decision <- accept:
		p.Decided = true
		return nil
	default:
		return errors.New("already decided")
	}
}

func (n *Node) addTask(t TaskInfo) *TaskInfo {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tasks = append(n.tasks, t)
	n.emit("task", t.Peer, t.State, t.ID)
	return &n.tasks[len(n.tasks)-1]
}

func (n *Node) updateTask(id string, f func(*TaskInfo)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.tasks {
		if n.tasks[i].ID == id {
			f(&n.tasks[i])
			return
		}
	}
}

// ---------------------------------------------------------------- discovery

// A UDP broadcast must advertise an address reachable on that interface.
// The first adapter can be an unrelated VPN, Ethernet or virtual switch.
type discoveryRoute struct{ source, broadcast net.IP }

func subnetRoute(ipn *net.IPNet) (discoveryRoute, bool) {
	ip := ipn.IP.To4()
	ones, bits := ipn.Mask.Size()
	if ip == nil || !ip.IsGlobalUnicast() || bits != 32 || ones < 1 || ones > 30 {
		return discoveryRoute{}, false
	}
	dst := make(net.IP, 4)
	for i := range dst {
		dst[i] = ip[i] | ^ipn.Mask[i]
	}
	return discoveryRoute{ip, dst}, true
}

func discoveryRoutes() []discoveryRoute {
	var routes []discoveryRoute
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&(net.FlagUp|net.FlagBroadcast|net.FlagLoopback) != net.FlagUp|net.FlagBroadcast {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if route, usable := subnetRoute(ipn); usable {
					routes = append(routes, route)
				}
			}
		}
	}
	return routes
}

func (n *Node) beaconLoop() {
	t := time.NewTicker(n.cfg.BeaconEvery)
	defer t.Stop()
	n.sendBeacon()
	for {
		select {
		case <-n.stop:
			return
		case <-t.C:
			n.sendBeacon()
			for _, lost := range n.table.Sweep() {
				n.emit("device_lost", lost.Summary, lost.Nickname, lost)
			}
		}
	}
}

func (n *Node) sendBeacon() {
	n.beacons.RLock()
	defer n.beacons.RUnlock()
	if n.invisible.Load() {
		return
	}
	info := n.Info()
	if n.cfg.RequireDFileSession {
		info.DFilePort = 0
		info.DTCPPort = 0
	}
	payload := proto.EncodeBeacon(info)
	// Send from the discovery socket so the source port equals our UDP port
	// (peers use it for directed beacons).
	dst := &net.UDPAddr{IP: net.IPv4bcast, Port: n.cfg.UDPPort}
	_, _ = n.udpConn.WriteToUDP(payload, dst)
	// Directed beacons help when broadcast is blocked or multiple nodes share
	// a host and the platform delivers unicast to one socket only.
	for _, d := range n.table.List() {
		ip := net.ParseIP(d.IP)
		if ip == nil || d.UDPPort == 0 || ip.IsLoopback() {
			continue
		}
		_, _ = n.udpConn.WriteToUDP(payload, &net.UDPAddr{IP: ip, Port: d.UDPPort})
	}
}

// AddPeer injects a peer manually (useful when broadcast discovery is not
// available, or for tests).
func (n *Node) AddPeer(d proto.DeviceInfo) {
	if d.Summary == "" || d.Summary == n.info.Summary {
		return
	}
	if d.DeviceType == 0 && d.ShareProto == "" {
		d.DeviceType = proto.DevicePC
	}
	if d.IP == "" {
		d.IP = "127.0.0.1"
	}
	if d.ShareProto == "" {
		d.ShareProto = proto.ShareProto
	}
	d.ProtoVersion = proto.ProtoVersion
	if n.table.Upsert(d) {
		n.emit("device_found", d.Summary, d.Nickname, d)
	}
}

func (n *Node) udpLoop() {
	buf := make([]byte, 4096)
	for {
		sz, src, err := n.udpConn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-n.stop:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}
		d, err := proto.DecodeBeacon(buf[:sz])
		if err != nil {
			continue
		}
		if d.Summary == n.info.Summary {
			continue
		}
		d.IP = src.IP.String()
		if d.Port == 0 {
			d.Port = proto.DefaultTCPPort
		}
		if d.UDPPort == 0 {
			d.UDPPort = src.Port
		}
		// Ignore a beacon that arrives from our own host address and port
		// (two nodes on one machine must use distinct ports).
		isNew := n.table.Upsert(d)
		if isNew {
			n.emit("device_found", d.Summary, d.Nickname, d)
		}
	}
}

// ---------------------------------------------------------------- listener

func (n *Node) acceptLoop() {
	for {
		c, err := n.tcpLn.Accept()
		if err != nil {
			select {
			case <-n.stop:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}
		go n.handleControl(c)
	}
}

// connectBody is the JSON payload of MsgConnect.
type connectBody struct {
	Target     string `json:"target"`     // summary of intended receiver ("" = any)
	Summary    string `json:"summary"`    // sender summary
	Nickname   string `json:"nickname"`   // sender nickname
	BtName     string `json:"btname"`     // sender bluetooth name
	DeviceType int    `json:"deviceType"` // sender device type
	DataPort   int    `json:"dataPort"`   // port the sender listens on for the data connection
	ShareType  uint16 `json:"shareType"`  // 0 file, 1 text
	Version    uint16 `json:"version"`
	TaskID     string `json:"taskId,omitempty"`
	Kind       string `json:"kind,omitempty"` // "file" | "text"
}

// acceptBody is the JSON payload of MsgAccept.
type acceptBody struct {
	Result  int    `json:"result"` // 0 accepted, 1 rejected, 2 busy
	Reason  string `json:"reason,omitempty"`
	Version uint16 `json:"version"`
}

// dataReadyBody is the MsgDataOk payload (informational).
type dataReadyBody struct {
	Connected bool `json:"connected"`
}

// checkAbility builds this node's LAN checkability TLV payload.
func (n *Node) checkAbility() proto.CheckAbility {
	return proto.CheckAbility{
		Summary:     n.info.Summary,
		Nickname:    n.Info().Nickname,
		BtName:      n.Info().BtName,
		ChannelType: proto.ChannelWiFi | proto.ChannelP2P,
		Err:         0,
		OSVersion:   "Windows",
	}
}

// checkExchange performs the TLV checkability exchange over the encrypted
// control channel. The responder handles it in handleControl.
func checkExchange(cc *proto.ControlConn, local proto.CheckAbility) (proto.CheckAbility, error) {
	if err := cc.SendBytes(proto.MsgCheck, local.Encode()); err != nil {
		return proto.CheckAbility{}, err
	}
	typ, body, err := cc.Receive(65 * time.Second)
	if err != nil {
		return proto.CheckAbility{}, err
	}
	if typ != proto.MsgCheck {
		return proto.CheckAbility{}, fmt.Errorf("expected MsgCheck, got %d", typ)
	}
	return proto.DecodeCheckAbility(body)
}

// sendRaw sends a control message whose body is already binary (not JSON).
// It mirrors ControlConn.Send but skips JSON marshalling.
func sendRaw(cc *proto.ControlConn, typ uint16, body []byte) error {
	return cc.SendBytes(typ, body)
}

func (n *Node) handleControl(c net.Conn) {
	defer c.Close()
	if n.invisible.Load() {
		return
	}
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	cc, err := proto.HandshakeResponder(c, 10*time.Second)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	// CCMP checkability exchange (TLV): the connector sends its abilities,
	// the responder answers with its own.
	typ, body, err := cc.Receive(15 * time.Second)
	if err != nil || typ != proto.MsgCheck {
		return
	}
	peerCap, err := proto.DecodeCheckAbility(body)
	if err != nil {
		return
	}
	resp := n.checkAbility()
	resp.Err = 0
	if peerCap.ChannelType&(proto.ChannelWiFi|proto.ChannelP2P|proto.ChannelBLE) == 0 {
		resp.Err = 1 // no usable channel
	}
	if err := cc.SendBytes(proto.MsgCheck, resp.Encode()); err != nil {
		return
	}
	if resp.Err != 0 {
		return
	}
	typ, body, err = cc.Receive(15 * time.Second)
	if err != nil || typ != proto.MsgConnect {
		return
	}
	var cb connectBody
	if err := json.Unmarshal(body, &cb); err != nil {
		return
	}
	if cb.Version != proto.ProtoVersion {
		_ = cc.Send(proto.MsgAccept, acceptBody{Result: 2, Reason: "version mismatch"})
		return
	}
	if cb.Target != "" && cb.Target != n.info.Summary {
		_ = cc.Send(proto.MsgAccept, acceptBody{Result: 1, Reason: "wrong target"})
		return
	}
	peer := proto.DeviceInfo{
		Summary:      cb.Summary,
		Nickname:     cb.Nickname,
		BtName:       cb.BtName,
		DeviceType:   cb.DeviceType,
		ShareProto:   proto.ShareProto,
		ProtoVersion: int(cb.Version),
	}
	if ra, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		peer.IP = ra.IP.String()
	}
	// Remember the sender so it shows up in the device list.
	n.table.Upsert(peer)

	id := fmt.Sprintf("r%d", n.nextID.Add(1))
	inc := &Incoming{
		ID:       id,
		Peer:     peer,
		Decision: make(chan bool, 1),
		Received: make(chan Result, 1),
		Meta: proto.MetaFrame{
			Kind:   cb.Kind,
			TaskID: id,
			Device: cb.Nickname,
			BtName: cb.BtName,
			Time:   time.Now().UnixMilli(),
		},
	}
	if inc.Meta.Kind == "" {
		inc.Meta.Kind = "file"
	}
	accept := n.cfg.AutoAccept
	if !accept {
		n.mu.Lock()
		n.pending[id] = inc
		n.mu.Unlock()
		n.emit("incoming", cb.Summary, fmt.Sprintf("%s wants to send you a %s", cb.Nickname, inc.Meta.Kind), inc)
		select {
		case accept = <-inc.Decision:
		case <-time.After(60 * time.Second):
			accept = false
		case <-n.stop:
			accept = false
		}
		n.mu.Lock()
		delete(n.pending, id)
		inc.Decided = true
		n.mu.Unlock()
	}
	if !accept {
		_ = cc.Send(proto.MsgReject, acceptBody{Result: 1, Reason: "rejected"})
		n.emit("reject", cb.Summary, "transfer rejected", nil)
		return
	}
	if cb.DataPort == 0 {
		_ = cc.Send(proto.MsgAccept, acceptBody{Result: 1, Reason: "no data port"})
		return
	}
	if err := cc.Send(proto.MsgAccept, acceptBody{Result: 0, Version: proto.ProtoVersion}); err != nil {
		return
	}
	// Wait for MsgData (sender is ready to have its data port dialed).
	typ, _, err = cc.Receive(15 * time.Second)
	if err != nil || typ != proto.MsgData {
		return
	}
	dialAddr := net.JoinHostPort(peer.IP, fmt.Sprintf("%d", cb.DataPort))
	dc, err := net.DialTimeout("tcp", dialAddr, 8*time.Second)
	if err != nil {
		_ = cc.Send(proto.MsgClose, map[string]string{"reason": "data dial failed: " + err.Error()})
		n.emit("error", cb.Summary, "data dial failed: "+err.Error(), nil)
		return
	}
	defer dc.Close()
	_ = cc.Send(proto.MsgDataOK, dataReadyBody{Connected: true})

	task := TaskInfo{
		ID: id, Dir: "recv", Peer: cb.Summary, PeerName: pick(cb.Nickname, cb.Summary),
		Kind: inc.Meta.Kind, State: "running", Started: time.Now(),
	}
	n.addTask(task)
	recv := &proto.Receiver{
		R:       dc,
		W:       dc,
		DestDir: n.Config().ReceiveDir,
		OnProgress: func(index int, recv, total int64) {
			n.updateTask(id, func(t *TaskInfo) { t.Done = recv; t.Bytes = total })
			n.emit("progress", cb.Summary, "", map[string]any{"id": id, "dir": "recv", "index": index, "done": recv, "total": total})
		},
	}
	meta, err := recv.Receive()
	res := Result{Text: textOf(meta)}
	if err != nil {
		res.Err = err
		res.ErrS = err.Error()
		n.updateTask(id, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		n.emit("error", cb.Summary, "receive failed: "+err.Error(), id)
	} else {
		n.updateTask(id, func(t *TaskInfo) {
			t.State = "done"
			t.Bytes = meta.Total
			t.Done = meta.Total
			for _, f := range meta.Files {
				t.Files = append(t.Files, f.FileName)
			}
		})
		if meta.Kind == "text" {
			n.emit("text", cb.Summary, textOf(meta), meta)
		} else {
			n.emit("done", cb.Summary, fmt.Sprintf("received %d file(s)", len(meta.Files)), meta)
		}
	}
	_ = cc.Send(proto.MsgReady, nil)
	_ = cc.Send(proto.MsgClose, nil)
	inc.Received <- res
}

func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func textOf(m proto.MetaFrame) string {
	if m.Text != nil {
		return m.Text.Text
	}
	return ""
}

// ---------------------------------------------------------------- sending

// SendFiles accepts files and directories, one ZIP per directory.
func (n *Node) SendFiles(target string, paths []string) (string, error) {
	device, err := n.Resolve(target)
	if err != nil {
		return "", err
	}
	files, cleanup, err := outgoing.Prepare(paths)
	if err != nil {
		return "", err
	}
	defer cleanup()
	return n.SendPrepared(device.TableKey(), files)
}

// SendPrepared rechecks the peer after compression and uses the final sizes.
func (n *Node) SendPrepared(target string, files []outgoing.File) (string, error) {
	d, ok := n.table.Get(target)
	if !ok || d.TableKey() != target {
		return "", errors.New(ui.Text("设备已离线，请重新选择", "Device offline. Select another device."))
	}
	var metas []proto.FileMeta
	taskID := fmt.Sprintf("s%d", n.nextID.Add(1))
	var total int64
	taskSummary := proto.SummaryFromID(n.info.Summary + "|" + taskID)[:16]
	for _, f := range files {
		metas = append(metas, proto.FileMeta{
			TaskID:   taskID,
			Summary:  taskSummary,
			FileName: f.Name(),
			FileType: fileType(f.Path),
			Size:     f.Size(),
			ModTime:  f.ModTime().UnixMilli(),
			FileNum:  len(files),
			Paths:    []string{f.Path},
		})
		total += f.Size()
	}
	return n.sendFileList(target, d, taskID, metas, total)
}

// sendFileList picks the transport:
//  1. If a BLE peer is also known on the same local LAN with real HONOR stack
//     ports (DTCP + DFile), try the direct LAN fast-path first so Wi-Fi is not
//     interrupted for P2P; fall back transparently to BLE+P2P if TCP dial fails.
//  2. BLE-only peers use BLE GATT + Wi-Fi Direct / Hotspot.
//  3. LAN peers advertising DTCP + DFile use sendRealFiles.
//  4. Everything else uses the honshare LAN protocol.
func (n *Node) sendFileList(target string, d proto.DeviceInfo, taskID string, metas []proto.FileMeta, total int64) (string, error) {
	if d.BLEAddr != "" && n.bleRunning() {
		if lanPeer, ok := n.findSameLANPeer(d); ok {
			if tid, err := n.trySameLANSend(lanPeer, taskID, metas, total); err == nil {
				return tid, nil
			} else if !errors.Is(err, errSameLANDialFailed) {
				return tid, err
			}
		}
		return n.sendBLEFiles(d, taskID, metas, total)
	}
	if d.DTCPPort > 0 && d.DFilePort > 0 {
		return n.sendRealFiles(d, taskID, metas, total)
	}
	meta := proto.MetaFrame{
		Version: proto.ProtoVersion,
		Kind:    "file",
		Summary: proto.SummaryFromID(n.info.Summary + "|" + taskID)[:16],
		Files:   metas,
		Total:   total,
		Device:  n.Info().Nickname,
		BtName:  n.Info().BtName,
		Time:    time.Now().UnixMilli(),
	}
	return n.send(target, d, taskID, meta, func(i int) (io.ReadCloser, error) {
		return os.Open(metas[i].Paths[0])
	})
}

var errSameLANDialFailed = errors.New("same-lan tcp dial failed")

// findSameLANPeer checks if a BLE-discovered peer also has a reachable same-LAN
// CoAP/DTCP+DFile entry so transfers can skip Wi-Fi Direct AP teardown/startup.
func (n *Node) findSameLANPeer(d proto.DeviceInfo) (proto.DeviceInfo, bool) {
	var match proto.DeviceInfo
	for _, p := range n.table.List() {
		if p.IP == "" || p.DTCPPort <= 0 || p.DFilePort <= 0 || !samePeerIdentity(d, p) || !sameLocalSubnet(p.IP) {
			continue
		}
		if match.IP != "" {
			return proto.DeviceInfo{}, false // Ambiguous. Keep the selected Bluetooth route.
		}
		match = p
	}
	return match, match.IP != ""
}

func samePeerIdentity(a, b proto.DeviceInfo) bool {
	matched := false
	for _, pair := range [][2]string{{a.DeviceHash, b.DeviceHash}, {a.UDID, b.UDID}, {a.BLESummary, b.BLESummary}} {
		if pair[0] != "" && pair[1] != "" {
			if !strings.EqualFold(pair[0], pair[1]) {
				return false
			}
			matched = true
		}
	}
	return matched || a.Summary != "" && strings.EqualFold(a.Summary, b.Summary)
}

func sameLocalSubnet(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip4.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		local4 := ipNet.IP.To4()
		if local4 == nil || local4.IsLoopback() || local4.IsLinkLocalUnicast() {
			continue
		}
		if ipNet.Contains(ip4) {
			return true
		}
	}
	return false
}

func (n *Node) trySameLANSend(d proto.DeviceInfo, taskID string, metas []proto.FileMeta, total int64) (string, error) {
	dtcpAddr := net.JoinHostPort(d.IP, fmt.Sprintf("%d", d.DTCPPort))
	conn, err := net.DialTimeout("tcp4", dtcpAddr, 1800*time.Millisecond)
	if err != nil {
		n.emit("log", d.Summary, fmt.Sprintf("same-LAN fast-path %s unreachable (%v), falling back to BLE+P2P", dtcpAddr, err), nil)
		return "", errSameLANDialFailed
	}
	n.emit("stage", "", ui.Text("发送 · 已通过局域网连接手机", "Sending · Connected to the phone over the local network"), nil)
	n.emit("log", d.Summary, fmt.Sprintf("same-LAN fast-path connected to %s (skipping Wi-Fi Direct)", dtcpAddr), nil)
	return n.sendRealFilesConn(conn, d, taskID, metas, total)
}

func dfileSources(metas []proto.FileMeta) ([]proto.DFileFileInfo, []dfile.Source) {
	infos := make([]proto.DFileFileInfo, len(metas))
	sources := make([]dfile.Source, len(metas))
	for i, m := range metas {
		infos[i] = proto.DFileFileInfo{FileID: uint16(i + 1), Name: m.FileName, Size: uint64(m.Size)}
		if len(m.Paths) > 0 {
			sources[i].Path = m.Paths[0]
		} else {
			sources[i].Data = m.Data
		}
	}
	return infos, sources
}

// sendRealFiles sends files to a peer using the real HONOR Share stack:
// a DTCP text command session (sender role) followed by a DFile UDP transfer.
// A FileMeta with inline Data (used for text shares) needs no Paths entry.
func (n *Node) sendRealFiles(d proto.DeviceInfo, taskID string, metas []proto.FileMeta, total int64) (string, error) {
	dtcpAddr := net.JoinHostPort(d.IP, fmt.Sprintf("%d", d.DTCPPort))
	conn, err := net.DialTimeout("tcp", dtcpAddr, 6*time.Second)
	if err != nil {
		task := TaskInfo{ID: taskID, Dir: "send", Peer: d.Summary, PeerName: pick(d.Nickname, d.Summary), Kind: "file", Bytes: total, State: "error", Error: err.Error(), Started: time.Now()}
		for _, m := range metas {
			task.Files = append(task.Files, m.FileName)
		}
		n.addTask(task)
		return taskID, fmt.Errorf("dtcp dial %s: %w", dtcpAddr, err)
	}
	return n.sendRealFilesConn(conn, d, taskID, metas, total)
}

func (n *Node) sendRealFilesConn(conn net.Conn, d proto.DeviceInfo, taskID string, metas []proto.FileMeta, total int64) (string, error) {
	defer conn.Close()
	task := TaskInfo{ID: taskID, Dir: "send", Peer: d.Summary, PeerName: pick(d.Nickname, d.Summary), Kind: "file", Bytes: total, State: "pending", Started: time.Now()}
	for _, m := range metas {
		task.Files = append(task.Files, m.FileName)
	}
	n.addTask(task)

	files, data := dfileSources(metas)
	dfileAddr := net.JoinHostPort(d.IP, fmt.Sprintf("%d", d.DFilePort))
	tc := proto.NewDTCPTextConn(conn)
	st, err := tc.RunDTCPSender(proto.DTCPVersionPC, func() error {
		cli, err := dfile.NewClientFrom(dfileAddr, 1, conn.LocalAddr().(*net.TCPAddr).IP)
		if err != nil {
			return err
		}
		defer cli.Close()
		cli.OnProgress = func(sent, total int64) {
			n.updateTask(taskID, func(t *TaskInfo) { t.State = "running"; t.Done = sent })
			n.emit("progress", d.Summary, "", map[string]any{"id": taskID, "done": sent, "total": total})
		}
		return cli.SendSources(files, data)
	})
	if err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		n.emit("error", d.Summary, "real send failed: "+err.Error(), taskID)
		return taskID, err
	}
	n.updateTask(taskID, func(t *TaskInfo) { t.State = "done"; t.Done = total })
	n.emit("done", d.Summary, fmt.Sprintf("real send complete (session %s, peer v%d)", st.Session, st.PeerVersion), taskID)
	return taskID, nil
}

// SendText sends a text share. For peers advertising the real HONOR stack
// the text is delivered as a DFile file "1.txt" (the PC -> phone text transfer
// captured on the Wi-Fi Direct interface), otherwise over the honshare LAN
// protocol.
func (n *Node) SendText(target, text string) (string, error) {
	d, err := n.Resolve(target)
	if err != nil {
		return "", err
	}
	taskID := fmt.Sprintf("s%d", n.nextID.Add(1))
	if d.BLEAddr != "" && n.bleRunning() {
		tb := []byte(text)
		metas := []proto.FileMeta{{FileName: "1.txt", Size: int64(len(tb)), FileNum: 1, Data: tb}}
		if lanPeer, ok := n.findSameLANPeer(d); ok {
			if tid, err := n.trySameLANSend(lanPeer, taskID, metas, int64(len(tb))); err == nil {
				return tid, nil
			} else if !errors.Is(err, errSameLANDialFailed) {
				return tid, err
			}
		}
		return n.sendBLEFiles(d, taskID, metas, int64(len(tb)))
	}
	if d.DTCPPort > 0 && d.DFilePort > 0 {
		tb := []byte(text)
		return n.sendRealFiles(d, taskID, []proto.FileMeta{{FileName: "1.txt", Size: int64(len(tb)), FileNum: 1, Data: tb}}, int64(len(tb)))
	}
	meta := proto.MetaFrame{
		Version: proto.ProtoVersion,
		Kind:    "text",
		Summary: proto.SummaryFromID(n.info.Summary + "|" + taskID)[:16],
		Text:    &proto.TextMeta{TaskID: taskID, Text: text},
		Device:  n.Info().Nickname,
		BtName:  n.Info().BtName,
		Time:    time.Now().UnixMilli(),
	}
	return n.send(target, d, taskID, meta, nil)
}

func (n *Node) send(target string, d proto.DeviceInfo, taskID string, meta proto.MetaFrame, open func(i int) (io.ReadCloser, error)) (string, error) {
	// Local data listener: the receiver dials back to pull acknowledgements
	// and to receive the DTCP stream over this accepted connection.
	dln, err := net.Listen("tcp", ":0")
	if err != nil {
		return "", err
	}
	defer dln.Close()
	dataPort := dln.Addr().(*net.TCPAddr).Port

	addr := net.JoinHostPort(d.IP, fmt.Sprintf("%d", d.Port))
	conn, err := net.DialTimeout("tcp", addr, 6*time.Second)
	if err != nil {
		return "", fmt.Errorf("dial %s: %w", addr, err)
	}
	cc, err := proto.HandshakeInitiator(conn, 8*time.Second)
	if err != nil {
		conn.Close()
		return "", fmt.Errorf("handshake: %w", err)
	}
	defer cc.Close()
	// CCMP checkability exchange (TLV): send our abilities, receive the peer's.
	peerCap, err := checkExchange(cc, n.checkAbility())
	if err != nil {
		n.emit("error", d.Summary, "checkability failed: "+err.Error(), nil)
		return taskID, fmt.Errorf("checkability: %w", err)
	}
	if peerCap.Err != 0 {
		return taskID, fmt.Errorf("peer refused checkability: err=%d", peerCap.Err)
	}

	var files []string
	for _, f := range meta.Files {
		files = append(files, f.FileName)
	}
	task := TaskInfo{ID: taskID, Dir: "send", Peer: d.Summary, PeerName: pick(d.Nickname, d.Summary), Kind: meta.Kind, Files: files, Bytes: meta.Total, State: "pending", Started: time.Now()}
	n.addTask(task)

	cb := connectBody{
		Target: d.Summary, Summary: n.info.Summary, Nickname: n.Info().Nickname, BtName: n.Info().BtName,
		DeviceType: n.info.DeviceType, DataPort: dataPort, ShareType: 0, Version: proto.ProtoVersion,
		TaskID: taskID, Kind: meta.Kind,
	}
	if meta.Kind == "text" {
		cb.ShareType = 1
	}
	if err := cc.Send(proto.MsgConnect, cb); err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return taskID, err
	}
	typ, body, err := cc.Receive(65 * time.Second)
	if err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return taskID, err
	}
	if typ != proto.MsgAccept {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "rejected"; t.Error = "receiver rejected" })
		return taskID, errors.New("receiver rejected the transfer")
	}
	var ab acceptBody
	_ = json.Unmarshal(body, &ab)
	if ab.Result != 0 {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "rejected"; t.Error = "receiver rejected the transfer" })
		return taskID, fmt.Errorf("receiver rejected the transfer: %s", ab.Reason)
	}
	// Tell the receiver to open the data connection.
	if err := cc.Send(proto.MsgData, nil); err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return taskID, err
	}
	_ = dln.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	dc, err := dln.Accept()
	if err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return taskID, fmt.Errorf("accept data connection: %w", err)
	}
	defer dc.Close()
	typ, _, err = cc.Receive(10 * time.Second)
	if err != nil || typ != proto.MsgDataOK {
		if err == nil {
			err = errors.New("receiver did not confirm data channel")
		}
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		return taskID, err
	}
	n.updateTask(taskID, func(t *TaskInfo) { t.State = "running" })
	n.emit("accept", d.Summary, "transfer accepted", taskID)

	sender := &proto.Sender{
		W: dc, R: dc,
		OnProgress: func(index int, sent, total int64) {
			var base int64
			for i := 0; i < index; i++ {
				base += meta.Files[i].Size
			}
			n.updateTask(taskID, func(t *TaskInfo) { t.Done = base + sent })
			n.emit("progress", d.Summary, "", map[string]any{"id": taskID, "dir": "send", "index": index, "done": base + sent, "total": meta.Total})
		},
	}
	if meta.Kind == "text" {
		err = sender.SendText(meta)
		// For text, wait for the receiver's Done frame.
		if err == nil {
			for {
				h, _, rerr := proto.ReadFrame(dc)
				if rerr != nil {
					err = rerr
					break
				}
				if h.DType == proto.DtypeDone {
					break
				}
			}
		}
	} else {
		err = sender.SendFiles(meta, open)
	}
	if err != nil {
		n.updateTask(taskID, func(t *TaskInfo) { t.State = "error"; t.Error = err.Error() })
		n.emit("error", d.Summary, "send failed: "+err.Error(), taskID)
		return taskID, err
	}
	n.updateTask(taskID, func(t *TaskInfo) { t.State = "done"; t.Done = meta.Total })
	n.emit("done", d.Summary, "send complete", taskID)
	return taskID, nil
}

func fileType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp", ".webp", ".heic":
		return "image"
	case ".mp4", ".mov", ".avi", ".mkv", ".3gp":
		return "video"
	case ".mp3", ".wav", ".flac", ".aac", ".m4a":
		return "audio"
	case ".doc", ".docx", ".pdf", ".txt", ".md":
		return "doc"
	case ".xls", ".xlsx", ".ppt", ".pptx":
		return "office"
	case ".zip", ".rar", ".7z", ".tar", ".gz":
		return "archive"
	case ".apk":
		return "apk"
	}
	return "file"
}

// helper kept for deterministic ids in tests
func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
