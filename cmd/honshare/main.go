// Command honshare replicates the HONOR Share protocol stack found in
// Hihonornote / HONOR OfficeCenter for sending and receiving files and text on
// the local network.
//
// Subcommands:
//
//	honshare serve  [flags]                run a peer: discover, receive, and serve web UI/API
//	honshare discover [flags]              list discovered peers for a few seconds
//	honshare send   [flags] <device> <files-or-directories...>
//	honshare sendtext [flags] <device> <text>
//	honshare receive [flags]               receive into a directory, auto-accept optional
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"honshare/internal/node"
	"honshare/internal/proto"
)

type commonFlags struct {
	nickname   string
	btname     string
	tcpPort    int
	udpPort    int
	recvDir    string
	autoAccept bool
	summary    string
	devType    int
	webAddr    string
	coap       bool
	udid       string
	dfilePort  int
	dtcpPort   int
	ble        bool
	bleBackend string
	realtekDLL string
	driversDir string
	stack      string
	bleAdvMode string
	debugBLE   bool
	winrtPath  string
}

func addCommon(fs *flag.FlagSet, f *commonFlags) {
	fs.StringVar(&f.nickname, "name", "", "device nickname advertised on the LAN/BLE (default: hostname)")
	fs.StringVar(&f.btname, "btname", "", "bluetooth-style name (default: nickname)")
	fs.IntVar(&f.tcpPort, "tcp", proto.DefaultTCPPort, "TCP port for the encrypted control channel (0 = ephemeral)")
	fs.IntVar(&f.udpPort, "udp", proto.DefaultUDPPort, "UDP port for LAN discovery beacons (0 = ephemeral)")
	fs.StringVar(&f.recvDir, "dir", "", "receive directory (default: Downloads/HONOR Share)")
	fs.BoolVar(&f.autoAccept, "auto", false, "accept incoming transfers without confirmation")
	fs.StringVar(&f.summary, "summary", "", "16-byte device summary, 32 hex chars (default: derived from name)")
	fs.IntVar(&f.devType, "type", proto.DevicePC, "device type: 0 phone, 3 pc, 4 tv, 5 pad")
	fs.StringVar(&f.webAddr, "web", "", "web UI/API listen address for serve, e.g. 127.0.0.1:8640 (default: 127.0.0.1:8640)")
	fs.BoolVar(&f.coap, "coap", true, "enable the real HONOR CoAP discovery layer (UDP 5684 device_discover + UDP 5700 share_discover)")
	fs.StringVar(&f.udid, "udid", "", "64-hex device UDID for the CoAP device_discover payload (default derived from summary)")
	fs.IntVar(&f.dfilePort, "dfile", 0, "UDP port for the real HONOR DFile receiver (default 63127, -1 = disable)")
	fs.IntVar(&f.dtcpPort, "dtcp", 0, "TCP port for the real HONOR DTCP text command receiver (default 57849, -1 = disable)")
	fs.BoolVar(&f.ble, "ble", true, "enable real-device BLE discovery, GATT server/client, CCMP, and Wi-Fi Direct via honshare-winrt.exe")
	fs.StringVar(&f.bleBackend, "ble-backend", "winrt", "BLE advertising backend: winrt (safe default), intel-ioctl, realtek-ioctl, qualcomm-hci, mediatek-ioctl, realtek-dll, auto-oem")
	fs.StringVar(&f.realtekDLL, "realtek-dll", "", "optional explicit path to RealtekBTHuawei.dll when using -ble-backend realtek-dll")
	fs.StringVar(&f.driversDir, "drivers-dir", "", "optional decoupled external drivers directory (overrides default drivers/ search)")
	fs.StringVar(&f.stack, "stack", "dual", "protocol stack profile: dual (HONOR+Huawei, default), honor, huawei")
	fs.StringVar(&f.bleAdvMode, "ble-mode", "single-legacy", "WinRT BLE advertising mode (when -ble-backend winrt): single-legacy, single-0e-name, gatt-0e, gatt-0e-pure, gatt-svc, ext, ext-inline, sec, huawei, all")
	fs.BoolVar(&f.debugBLE, "debug-ble", false, "log raw hex of matched HONOR/HUAWEI BLE advertisements")
	fs.StringVar(&f.winrtPath, "winrt", "", "explicit path to honshare-winrt.exe helper (optional)")
}

func dfilePortLabel(p int) int {
	if p == 0 {
		return 63127
	}
	return p
}

func dtcpPortLabel(p int) int {
	if p == 0 {
		return 57849
	}
	return p
}

func (f *commonFlags) nodeCfg() node.Config {
	return node.Config{
		Nickname: f.nickname, BtName: f.btname, DeviceType: f.devType,
		TCPPort: f.tcpPort, UDPPort: f.udpPort, ReceiveDir: f.recvDir,
		AutoAccept: f.autoAccept, Summary: f.summary, CoAP: f.coap, UDID: f.udid,
		DFilePort: f.dfilePort, DTCPPort: f.dtcpPort,
		BLE: f.ble, BLEBackend: f.bleBackend, RealtekDLL: f.realtekDLL, DriversDir: f.driversDir,
		ProtocolStack: f.stack, BLEAdvMode: f.bleAdvMode, DebugBLE: f.debugBLE, WinRTPath: f.winrtPath,
	}
}

func newStarted(f *commonFlags) (*node.Node, error) {
	n, err := node.New(f.nodeCfg())
	if err != nil {
		return nil, err
	}
	if err := n.Start(); err != nil {
		return nil, err
	}
	return n, nil
}

func printDevices(n *node.Node) {
	devs := n.Devices()
	if len(devs) == 0 {
		fmt.Println("(no devices found)")
		return
	}
	fmt.Printf("%-18s %-24s %-20s %-10s %-6s %s\n", "SUMMARY", "NICKNAME", "ADDR / IP", "TRANSPORT", "RSSI", "EXTRA")
	for _, d := range devs {
		sum := d.Summary
		if d.BLESummary != "" {
			sum = d.BLESummary
		}
		if len(sum) > 16 {
			sum = sum[:16] + "…"
		}
		addr := d.IP
		if d.BLEAddr != "" {
			addr = d.BLEAddr
		} else if d.IP != "" && d.Port > 0 {
			addr = fmt.Sprintf("%s:%d", d.IP, d.Port)
		}
		tr := d.Transport
		if tr == "" {
			tr = "lan"
		}
		rssi := "-"
		if d.RSSI != 0 {
			rssi = fmt.Sprintf("%d", d.RSSI)
		}
		extra := ""
		if d.IsHuawei {
			extra = "Huawei/OHOS"
		} else if d.BLEAddr != "" {
			extra = "HONOR"
		} else if len(d.UDID) > 12 {
			extra = "udid:" + d.UDID[:12] + "…"
		}
		fmt.Printf("%-18s %-24s %-20s %-10s %-6s %s\n", sum, trunc(d.Nickname, 24), addr, tr, rssi, extra)
	}
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "~"
}

func waitFor(n *node.Node, dur time.Duration) {
	deadline := time.After(dur)
	for {
		select {
		case ev := <-n.Events():
			if ev.Kind == "device_found" {
				d, _ := ev.Data.(proto.DeviceInfo)
				if d.BLEAddr != "" {
					fmt.Printf("found [BLE]: %s (%s) ble=%s rssi=%d\n", d.Nickname, d.Summary, d.BLEAddr, d.RSSI)
				} else {
					fmt.Printf("found [LAN]: %s (%s) at %s:%d\n", d.Nickname, d.Summary, d.IP, d.Port)
				}
			}
		case <-deadline:
			return
		}
	}
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf)
	seed := fs.String("seed", "", "path to a file with a stable random summary or full state file (optional)")
	_ = fs.Parse(args)
	if cf.webAddr == "" {
		cf.webAddr = "127.0.0.1:8640"
	}
	if *seed != "" {
		if b, err := os.ReadFile(*seed); err == nil {
			cf.summary = strings.TrimSpace(string(b))
		}
	}
	n, err := newStarted(&cf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer n.Stop()
	n.SetAppActive(true)
	// Persist the summary if requested and absent.
	if *seed != "" && cf.summary == "" {
		_ = os.WriteFile(*seed, []byte(n.Info().Summary), 0o644)
	}
	os.MkdirAll(n.Config().ReceiveDir, 0o755)
	bleInfo := n.BLEInfo()
	bleStatus := "disabled"
	if en, _ := bleInfo["enabled"].(bool); en {
		bleStatus = fmt.Sprintf("active (backend=%v/%v stack=%v mode=%v summary=%v bt=%v freq=%vMHz adapter=%v)",
			bleInfo["backend"], bleInfo["backend_used"], bleInfo["stack"], bleInfo["adv_mode"],
			bleInfo["ble_summary"], bleInfo["bt_mac"], bleInfo["wifi_freq"], bleInfo["radio_vendor"])
	}
	fmt.Printf("HONOR/Huawei Share peer running\n  name    : %s\n  btname  : %s\n  summary : %s\n  ble     : %s\n  control : tcp/%d\n  discovery: udp/%d\n  coap    : udp/5684 + udp/5700 (HONOR/Huawei CoAP discovery)\n  dfile   : udp/%d (DFile UDP receiver)\n  dtcp    : tcp/%d (DTCP text receiver)\n  receive : %s\n  web     : http://%s\n",
		n.Info().Nickname, n.Info().BtName, n.Info().Summary, bleStatus, n.Info().Port, n.Info().UDPPort,
		dfilePortLabel(cf.dfilePort), dtcpPortLabel(cf.dtcpPort), n.Config().ReceiveDir, cf.webAddr)
	if used, _ := bleInfo["backend_used"].(string); used != "" && used != "winrt" {
		fmt.Printf("  [NOTICE] OEM BLE backend %q active (cross-protocol vendor BT driver interface; opt-in only).\n", used)
	}
	if conflicts := detectVendorGATTConflicts(); len(conflicts) > 0 {
		fmt.Printf("  [WARN] Vendor Share service(s) running (%s): they may hold BLE GATT 0xFE35 and hijack incoming Phone -> PC connections.\n",
			strings.Join(conflicts, ", "))
	}

	srv := newWebServer(n)
	// Event pump: log events to the console and fan them out to SSE clients.
	go func() {
		for ev := range n.Events() {
			srv.Publish(ev)
			switch ev.Kind {
			case "device_found":
				d, _ := ev.Data.(proto.DeviceInfo)
				if d.BLEAddr != "" {
					fmt.Printf("[%s] device found [BLE]: %s (%s) addr=%s rssi=%d\n", ev.Time.Format("15:04:05"), d.Nickname, d.Summary, d.BLEAddr, d.RSSI)
				} else {
					fmt.Printf("[%s] device found [LAN]: %s (%s) %s:%d\n", ev.Time.Format("15:04:05"), d.Nickname, d.Summary, d.IP, d.Port)
				}
			case "device_lost":
				fmt.Printf("[%s] device lost: %s\n", ev.Time.Format("15:04:05"), ev.Message)
			case "incoming":
				inc, _ := ev.Data.(*node.Incoming)
				fmt.Printf("[%s] incoming from %s (%s) - type 'a %s' / 'r %s' or accept in web UI\n", ev.Time.Format("15:04:05"), inc.Peer.Nickname, inc.ID, inc.ID, inc.ID)
			case "done", "error", "reject", "text", "accept", "log":
				fmt.Printf("[%s] %s: %s %s\n", ev.Time.Format("15:04:05"), ev.Kind, ev.Message, ev.Summary)
			}
		}
	}()
	// HTTP server.
	errCh := make(chan error, 1)
	go func() { errCh <- http.ListenAndServe(cf.webAddr, srv.handler()) }()
	// Terminal input: accept/reject with "a <id>" / "r <id>", "d" for devices, "q" to quit.
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "q" || line == "quit" || line == "exit" {
				fmt.Println("bye")
				n.Stop()
				os.Exit(0)
			}
			if line == "d" || line == "devices" {
				printDevices(n)
				continue
			}
			parts := strings.Fields(line)
			if len(parts) == 2 && (parts[0] == "a" || parts[0] == "accept") {
				if err := n.Decide(parts[1], true); err != nil {
					fmt.Println("accept err:", err)
				} else {
					fmt.Println("accepted", parts[1])
				}
			} else if len(parts) == 2 && (parts[0] == "r" || parts[0] == "reject") {
				if err := n.Decide(parts[1], false); err != nil {
					fmt.Println("reject err:", err)
				} else {
					fmt.Println("rejected", parts[1])
				}
			} else if len(parts) == 2 && (parts[0] == "m" || parts[0] == "mode") {
				if res, err := n.SetBLEAdvMode(parts[1]); err != nil {
					fmt.Println("ble mode err:", err)
				} else {
					fmt.Println("ble mode ->", parts[1], res)
				}
			} else if len(parts) == 2 && (parts[0] == "b" || parts[0] == "backend") {
				if res, err := n.SetBLEConfig(parts[1], "", ""); err != nil {
					fmt.Println("ble backend err:", err)
				} else {
					fmt.Println("ble backend ->", parts[1], res)
				}
			} else if len(parts) == 2 && (parts[0] == "s" || parts[0] == "stack") {
				if res, err := n.SetBLEConfig("", "", parts[1]); err != nil {
					fmt.Println("stack err:", err)
				} else {
					fmt.Println("stack ->", parts[1], res)
				}
			}
		}
	}()
	if err := <-errCh; err != nil {
		fmt.Fprintln(os.Stderr, "web:", err)
		return 1
	}
	return 0
}

func runDiscover(args []string) int {
	fs := flag.NewFlagSet("discover", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf)
	secs := fs.Int("timeout", 4, "seconds to listen for devices")
	_ = fs.Parse(args)
	n, err := newStarted(&cf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer n.Stop()
	n.SetAppActive(true)
	waitFor(n, time.Duration(*secs)*time.Second)
	printDevices(n)
	return 0
}

func runSend(args []string) int {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf)
	wait := fs.Int("wait", 4, "seconds to discover peers before sending")
	text := fs.String("text", "", "send text instead of files")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: honshare send [flags] <device-name-or-summary> <files-or-directories...>")
		return 2
	}
	target := fs.Arg(0)
	files := fs.Args()[1:]
	if *text == "" && len(files) == 0 {
		fmt.Fprintln(os.Stderr, "error: no files given")
		return 2
	}
	n, err := newStarted(&cf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer n.Stop()
	n.SetAppActive(true)
	waitFor(n, time.Duration(*wait)*time.Second)
	go func() {
		for range n.Events() {
		}
	}()
	printDevices(n)
	var id string
	if *text != "" {
		id, err = n.SendText(target, *text)
	} else {
		id, err = n.SendFiles(target, files)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	// Wait for completion.
	deadline := time.Now().Add(30 * time.Minute)
	for time.Now().Before(deadline) {
		tasks := n.Tasks()
		for _, t := range tasks {
			if t.ID != id {
				continue
			}
			if t.State == "done" {
				fmt.Printf("sent: %s -> %s (%d bytes)\n", strings.Join(t.Files, ", "), t.PeerName, t.Done)
				return 0
			}
			if t.State == "error" || t.State == "rejected" {
				fmt.Fprintf(os.Stderr, "failed: %s\n", t.Error)
				return 1
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "timeout waiting for transfer")
	return 1
}

func runReceive(args []string) int {
	fs := flag.NewFlagSet("receive", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf)
	secs := fs.Int("timeout", 0, "stop after N seconds (0 = forever)")
	_ = fs.Parse(args)
	cf.autoAccept = true
	n, err := newStarted(&cf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer n.Stop()
	n.SetAppActive(true)
	os.MkdirAll(n.Config().ReceiveDir, 0o755)
	fmt.Printf("receiving as %s (%s) into %s\n", n.Info().Nickname, n.Info().Summary, n.Config().ReceiveDir)
	go func() {
		for range n.Events() {
		}
	}()
	if *secs > 0 {
		time.Sleep(time.Duration(*secs) * time.Second)
		return 0
	}
	select {}
}

// ------------------------------------------------------------------ web UI

type webServer struct {
	n  *node.Node
	mu sync.Mutex
	// SSE subscribers
	subs map[chan node.Event]struct{}
}

func newWebServer(n *node.Node) *webServer {
	return &webServer{n: n, subs: map[chan node.Event]struct{}{}}
}

// Publish fans an event out to all connected SSE clients.
func (ws *webServer) Publish(ev node.Event) {
	ws.mu.Lock()
	for ch := range ws.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	ws.mu.Unlock()
}

func (ws *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io := strings.NewReader(indexHTML)
		http.ServeContent(w, r, "index.html", time.Time{}, io)
	})
	mux.HandleFunc("/api/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"info": ws.n.Info(),
			"ble":  ws.n.BLEInfo(),
			"config": map[string]any{
				"receiveDir": ws.n.Config().ReceiveDir, "autoAccept": ws.n.Config().AutoAccept,
			},
		})
	})
	mux.HandleFunc("/api/devices", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ws.n.Devices())
	})
	mux.HandleFunc("/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ws.n.Tasks())
	})
	mux.HandleFunc("/api/pending", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ws.n.Pending())
	})
	mux.HandleFunc("/api/ble/mode", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		var req struct {
			Backend string `json:"backend"`
			Mode    string `json:"mode"`
			Stack   string `json:"stack"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		res, err := ws.n.SetBLEConfig(req.Backend, req.Mode, req.Stack)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ble": ws.n.BLEInfo(), "result": res})
	})
	mux.HandleFunc("/api/decide", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		var req struct {
			ID     string `json:"id"`
			Accept bool   `json:"accept"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if err := ws.n.Decide(req.ID, req.Accept); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		var req struct {
			Device string   `json:"device"`
			Files  []string `json:"files"`
			Text   string   `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var id string
		var err error
		if req.Text != "" {
			id, err = ws.n.SendText(req.Device, req.Text)
		} else {
			id, err = ws.n.SendFiles(req.Device, req.Files)
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, map[string]string{"taskId": id})
	})
	// /api/sendupload accepts multipart/form-data with field "device" and one
	// or more "files" parts; the browser cannot reveal local paths, so files
	// are staged into a temp directory and then sent.
	mux.HandleFunc("/api/sendupload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		device := r.FormValue("device")
		fhs := r.MultipartForm.File["files"]
		if device == "" || (len(fhs) == 0 && r.FormValue("entries") == "") {
			http.Error(w, "device and files required", 400)
			return
		}
		stage, err := os.MkdirTemp("", "honshare-send-*")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer os.RemoveAll(stage)
		paths, err := stageUpload(stage, fhs, r.FormValue("entries"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id, err := ws.n.SendFiles(device, paths)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, map[string]string{"taskId": id})
	})
	// Resolve a bare filename against the peer's allowed share dir is not
	// needed; /api/send takes absolute paths supplied through the API.
	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no streaming", 500)
			return
		}
		ch := make(chan node.Event, 32)
		ws.mu.Lock()
		ws.subs[ch] = struct{}{}
		ws.mu.Unlock()
		defer func() {
			ws.mu.Lock()
			delete(ws.subs, ch)
			ws.mu.Unlock()
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		fmt.Fprintf(w, "event: hello\ndata: {}\n\n")
		fl.Flush()
		enc := json.NewEncoder(w)
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				fmt.Fprintf(w, "event: %s\ndata: ", ev.Kind)
				_ = enc.Encode(ev)
				fmt.Fprint(w, "\n")
				fl.Flush()
			}
		}
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "serve":
		os.Exit(runServe(os.Args[2:]))
	case "discover":
		os.Exit(runDiscover(os.Args[2:]))
	case "send":
		os.Exit(runSend(os.Args[2:]))
	case "sendtext":
		os.Exit(runSendText(os.Args[2:]))
	case "receive":
		os.Exit(runReceive(os.Args[2:]))
	case "version":
		fmt.Println("honshare 1.0.0 (protocol " + proto.ShareProto + " v" + fmt.Sprint(proto.ProtoVersion) + ")")
	default:
		usage()
		os.Exit(2)
	}
}

func runSendText(args []string) int {
	// Flags come first, then positional <device> <text...>.
	fs := flag.NewFlagSet("sendtext", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf)
	wait := fs.Int("wait", 4, "seconds to discover peers before sending")
	var flagArgs, tail []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			name := strings.TrimLeft(a, "-")
			hasEq := strings.Contains(name, "=")
			flagArgs = append(flagArgs, a)
			if !hasEq && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !isBoolFlag(name) {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
			continue
		}
		tail = args[i:]
		break
	}
	_ = fs.Parse(flagArgs)
	pos := tail
	if len(pos) < 2 {
		fmt.Fprintln(os.Stderr, "usage: honshare sendtext [flags] <device-name-or-summary> <text...>")
		return 2
	}
	target := pos[0]
	text := strings.Join(pos[1:], " ")
	n, err := newStarted(&cf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer n.Stop()
	n.SetAppActive(true)
	waitFor(n, time.Duration(*wait)*time.Second)
	go func() {
		for range n.Events() {
		}
	}()
	printDevices(n)
	id, err := n.SendText(target, text)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	for {
		for _, t := range n.Tasks() {
			if t.ID == id && (t.State == "done" || t.State == "error" || t.State == "rejected") {
				if t.State == "done" {
					fmt.Println("text sent")
					return 0
				}
				fmt.Fprintln(os.Stderr, "failed:", t.Error)
				return 1
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func isBoolFlag(name string) bool {
	switch strings.TrimRight(name, "=") {
	case "auto", "ble", "coap", "debug-ble":
		return true
	}
	return false
}

func usage() {
	fmt.Fprintf(os.Stderr, `honshare - HONOR Share protocol peer (send/receive over LAN)

Usage:
  honshare serve    [flags]                 run peer + web UI (http://127.0.0.1:8640)
  honshare discover [flags]                 discover devices on the LAN
  honshare send     [flags] <device> <files-or-directories...>
  honshare sendtext [flags] <device> <text...>
  honshare receive  [flags]                 receive files automatically

Common flags:
  -name <nickname>   device name      -btname <name>   bluetooth-style name
  -tcp <port>        control port (default %d)
  -udp <port>        discovery port (default %d)
  -dir <path>        receive directory (default %%USERPROFILE%%\Downloads\HONOR Share)
  -auto                    auto-accept incoming transfers
  -summary <hex>           32-hex device summary (default derived from name)
  -ble-backend <name>      winrt (safe default), intel-ioctl, realtek-ioctl, qualcomm-hci, mediatek-ioctl, realtek-dll, auto-oem
  -drivers-dir <path>      optional decoupled external driver directory (overrides default drivers/ search)
  -stack <name>            dual (HONOR+Huawei, default), honor, huawei
`, proto.DefaultTCPPort, proto.DefaultUDPPort)
}

var _ = filepath.Join
var _ = net.JoinHostPort

// detectVendorGATTConflicts checks (without elevation) whether HONOR or Huawei
// PC Manager background services that register BLE GATT service 0xFE35 are
// currently running on Windows.
func detectVendorGATTConflicts() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	out, err := exec.Command("tasklist", "/FO", "CSV", "/NH").Output()
	if err != nil {
		return nil
	}
	lower := strings.ToLower(string(out))
	known := []string{
		"HnTrustCircleService.exe",
		"HiConnectivityService.exe",
		"NearbyService.exe",
		"MateBookService.exe",
		"HwDistributedMainService.exe",
		"HnrSmService.exe",
		"HonorShare.exe",
		"HonorConnect.exe",
	}
	var found []string
	for _, proc := range known {
		if strings.Contains(lower, "\""+strings.ToLower(proc)+"\"") {
			found = append(found, proc)
		}
	}
	return found
}
