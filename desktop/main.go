package main

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"honshare/internal/node"
	"honshare/internal/outgoing"
	"honshare/internal/proto"
	"honshare/internal/ui"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed icon.png
var icon []byte

type File struct {
	ID        uint64
	Name      string
	Size      int64
	Directory bool
}
type Request struct {
	ID, Peer, Kind string
	Files          []string
	Size           int64
}
type State struct {
	Alias, ShareNickname           string
	AlwaysAllow, Working, Packing  bool
	RespectFullscreen              bool
	Invisible                      bool
	LANName                        string
	LAN                            string
	LANFailed                      bool
	LANAdapters, LANAddresses      []string
	LANWaiting                     bool
	Mica                           bool
	Name, Folder, Failure, Message string
	Ready, Bluetooth               bool
	Peers                          []Peer
	Check                          Check
	Radio                          map[string]any
	Preference                     string
	Issue, Stage                   string
	Tasks                          []node.TaskInfo
	Requests                       []Request
	Files                          []File
}

type Desktop struct {
	alerts                             transferAlerts
	tray                               *application.SystemTray
	trayLine                           *application.MenuItem
	lastStatus                         string
	modeMu                             sync.Mutex
	lan                                *lanSession
	lanJobs                            []node.TaskInfo
	app                                *application.App
	win                                *application.WebviewWindow
	n                                  *node.Node
	alias, shareNickname, name, folder string
	mu                                 sync.Mutex
	ready                              bool
	failure, message                   string
	check                              Check
	preference                         string
	issue, configDir, stage            string
	files                              []File
	paths                              map[uint64]string
	next                               uint64
	sending                            atomic.Bool
	packing                            atomic.Bool
	receiveMu                          sync.Mutex
	alwaysAllow                        atomic.Bool
	focusDuringFullscreen              atomic.Bool
	hidden                             atomic.Bool
	dirty                              chan struct{}
	stop                               chan struct{}
}

func (d *Desktop) Snapshot() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := State{RespectFullscreen: !d.focusDuringFullscreen.Load(), Packing: d.packing.Load(), Working: d.sending.Load(), Alias: d.alias, ShareNickname: d.shareNickname, AlwaysAllow: d.alwaysAllow.Load(), Mica: useMica, Name: d.name, Folder: d.folder, Failure: d.failure, Ready: d.ready, Message: d.message, Files: append([]File(nil), d.files...)}
	if !d.ready {
		return s
	}
	s.Invisible = d.n.Hidden()
	s.Radio = d.n.BLEInfo()
	s.Preference = d.preference
	s.Bluetooth = s.Radio["enabled"] == true
	s.Check = d.check
	s.Issue = d.issue
	s.Stage = d.stage
	if w := d.lan; w != nil {
		s.LAN = strings.Join(w.adapters, ui.Text("、", ", "))
		s.LANAdapters = append([]string(nil), w.adapters...)
		s.LANAddresses = append([]string(nil), w.addresses...)
		s.LANWaiting = len(w.addresses) == 0
		s.LANName = w.displayName
		s.LANFailed = w.failed
		for _, p := range w.peers {
			s.Peers = append(s.Peers, p)
		}
		sort.Slice(s.Peers, func(i, j int) bool { return s.Peers[i].Key < s.Peers[j].Key })
		if w.request != nil {
			s.Requests = append(s.Requests, *w.request)
		}
	} else {
		for _, dev := range d.n.Devices() {
			s.Peers = append(s.Peers, peer(dev))
		}
	}
	s.Tasks = append(d.n.Tasks(), d.lanJobs...)
	sort.SliceStable(s.Tasks, func(i, j int) bool { return s.Tasks[i].Started.Before(s.Tasks[j].Started) })
	if len(s.Tasks) > 100 {
		s.Tasks = s.Tasks[len(s.Tasks)-100:]
	}
	for _, p := range d.n.Pending() {
		r := Request{ID: p.ID, Peer: p.Peer.Nickname, Kind: p.Meta.Kind, Size: p.Meta.Total}
		for _, file := range p.Meta.Files {
			r.Files = append(r.Files, file.FileName)
		}
		s.Requests = append(s.Requests, r)
	}
	return s
}

func (d *Desktop) mark() {
	select {
	case d.dirty <- struct{}{}:
	default:
	}
}
func (d *Desktop) show() {
	d.hidden.Store(false)
	d.alerts.windowOpened()
	d.n.SetAppActive(true)
	d.win.Show()
	if d.win.IsMinimised() {
		d.win.UnMinimise()
	}
	d.win.Focus()
	d.mark()
}

func (d *Desktop) listen() {
	var tick <-chan time.Time
	var hadRequests bool
	for {
		select {
		case <-d.stop:
			return
		case ev := <-d.n.Events():
			if ev.Kind == "log" || ev.Kind == "dtcp" {
				continue
			}
			if ev.Kind == "text" && d.hidden.Load() && !d.deferFocus(fullscreenActive) {
				d.show()
			}
			if ev.Kind == "text" {
				d.mu.Lock()
				d.message = ev.Message
				d.mu.Unlock()
			}
			if ev.Kind == "stage" || ev.Kind == "done" || ev.Kind == "reject" {
				label := ev.Message
				if ev.Kind == "done" {
					label = ui.Text("传输完成", "Transfer complete")
				}
				if ev.Kind == "reject" {
					label = ui.Text("传输已拒绝或取消", "Transfer declined or cancelled")
				}
				d.mu.Lock()
				d.stage = ev.Time.Format("15:04:05") + " · " + label
				d.mu.Unlock()
			}
			if ev.Kind == "error" {
				kind := ui.Text("连接", "Connection")
				if strings.HasPrefix(ev.Message, "BLE incoming") || strings.HasPrefix(ev.Message, "DTCP:Data") || strings.HasPrefix(ev.Message, "DFile") {
					kind = ui.Text("手机发到电脑", "Receiving from phone")
				}
				if strings.HasPrefix(ev.Message, "BLE send") || strings.HasPrefix(ev.Message, "BLE GATT connect") {
					kind = ui.Text("发送", "Sending")
				}
				d.record(kind, ev.Message)
			}
			d.mark()
		case <-d.dirty:
			if tick == nil {
				tick = time.After(100 * time.Millisecond)
			}
		case <-tick:
			tick = nil
			pending := d.updateBackground()
			// Keep the confirmation dialog current even when the main window
			// is hidden, including the final withdrawal or timeout.
			if pending || hadRequests || !d.hidden.Load() || len(d.app.Window.GetAll()) > 1 {
				d.app.Event.Emit("refresh")
			}
			hadRequests = pending
		}
	}
}

func (d *Desktop) add(paths []string) error {
	var chosen []File
	for i, path := range paths {
		st, err := outgoing.Inspect(path)
		if err != nil {
			return err
		}
		paths[i] = st.Path
		f := File{Name: st.Name(), Directory: st.IsDir()}
		if !st.IsDir() {
			f.Size = st.Size()
		}
		chosen = append(chosen, f)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, f := range chosen {
		duplicate := false
		for _, path := range d.paths {
			if path == paths[i] {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		d.next++
		f.ID = d.next
		d.paths[f.ID] = paths[i]
		d.files = append(d.files, f)
	}
	d.mark()
	return nil
}

// Wails returns an internal dialog error that callers cannot import.
// Handle it only at the picker boundary, never for a transfer or a file error.
func pickerCancelled(err error) bool {
	if err == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(err.Error())) {
	case "cancelled by user", "canceled by user":
		return true
	}
	return false
}

func (d *Desktop) Choose() (bool, error) {
	return d.addSelection(d.app.Dialog.OpenFile().AttachToWindow(d.win).SetTitle(ui.Text("选择要发送的文件", "Select files to send")).PromptForMultipleSelection())
}

func (d *Desktop) ChooseFolder() (bool, error) {
	return d.addSelection(d.app.Dialog.OpenFile().AttachToWindow(d.win).CanChooseFiles(false).CanChooseDirectories(true).SetTitle(ui.Text("选择要打包发送的文件夹", "Select folders to send as ZIP files")).PromptForMultipleSelection())
}

func (d *Desktop) addSelection(paths []string, err error) (bool, error) {
	if pickerCancelled(err) || (err == nil && len(paths) == 0) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = d.add(paths)
	return err == nil, err
}

func (d *Desktop) ClearFiles() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files = nil
	clear(d.paths)
	d.mark()
}
func (d *Desktop) Remove(id uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, f := range d.files {
		if f.ID == id {
			delete(d.paths, id)
			d.files = append(d.files[:i], d.files[i+1:]...)
			break
		}
	}
	d.mark()
}
func (d *Desktop) Decide(id string, yes bool) error {
	defer d.mark()
	d.receiveMu.Lock()
	defer d.receiveMu.Unlock()
	return d.decide(id, yes)
}

func (d *Desktop) decide(id string, yes bool) error {
	if strings.HasPrefix(id, "hr:") {
		return d.answerLAN(id, yes)
	}
	return d.n.Decide(id, yes)
}
func (d *Desktop) Dismiss() { d.mu.Lock(); d.message = ""; d.mu.Unlock(); d.mark() }
func (d *Desktop) OpenFolder() error {
	d.mu.Lock()
	dir := d.folder
	d.mu.Unlock()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := decorateInbox(dir); err != nil {
		log.Printf(ui.Text("设置接收目录图标失败: %v", "Could not set inbox icon: %v"), err)
	}
	err := d.app.Browser.OpenFile(dir)
	if pickerCancelled(err) {
		return nil
	}
	return err
}

func (d *Desktop) Send(target string, textMode bool, body string) (result error) {
	defer func() {
		if result != nil {
			d.record(ui.Text("发送", "Sending"), result.Error())
			if strings.Contains(result.Error(), "dtcp: receiver rejected transfer") {
				result = errors.New(explain(result.Error()))
			}
		}
	}()
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("已有发送任务正在进行", "A transfer is already in progress."))
	}
	d.mark()
	defer d.mark()
	defer d.sending.Store(false)
	d.mu.Lock()
	ready := d.ready
	lan := d.lan != nil
	files := append([]File(nil), d.files...)
	var paths []string
	for _, f := range files {
		paths = append(paths, d.paths[f.ID])
	}
	d.mu.Unlock()
	if !ready || target == "" {
		return errors.New(ui.Text("请选择在线设备", "Select an online device."))
	}
	if lan {
		if textMode || len(paths) == 0 {
			return errors.New(ui.Text("同 WLAN 模式请选择文件或文件夹发送", "Choose files or folders to send over the same WLAN."))
		}
	} else {
		device, err := d.n.Resolve(target)
		if err != nil || device.TableKey() != target {
			return errors.New(ui.Text("设备已离线，请重新选择", "Device offline. Select another device."))
		}
		if peer(device).Waiting {
			return errors.New(ui.Text("请打开手机的荣耀分享或华为分享，等待蓝牙发现后再发送", "Turn on HONOR Share or Huawei Share and wait for Bluetooth discovery."))
		}
		if device.BLEAddr != "" && d.n.BLEInfo()["enabled"] != true {
			return errors.New(ui.Text("蓝牙未就绪，请重新检测", "Bluetooth is unavailable. Check again."))
		}
		if textMode {
			if strings.TrimSpace(body) == "" {
				return errors.New(ui.Text("请输入文字", "Enter some text."))
			}
			_, err = d.n.SendText(target, body)
			return err
		}
	}
	if len(paths) == 0 {
		return errors.New(ui.Text("请先添加文件或文件夹", "Add files or folders first."))
	}
	for _, f := range files {
		if f.Directory {
			d.packing.Store(true)
			d.mark()
			break
		}
	}
	prepared, cleanup, err := outgoing.Prepare(paths)
	d.packing.Store(false)
	d.mark()
	if err != nil {
		return err
	}
	defer cleanup()
	for i, f := range prepared {
		// The picker stores absolute paths. Only directories get a new path.
		if files[i].Directory != (paths[i] != f.Path) {
			return fmt.Errorf(ui.Text("所选项目类型已改变，请重新选择：%s", "The item type changed. Select it again: %s"), files[i].Name)
		}
		paths[i], files[i].Name, files[i].Size = f.Path, f.Name(), f.Size()
	}
	if lan {
		err = d.sendLAN(target, files, paths)
	} else {
		_, err = d.n.SendPrepared(target, prepared)
	}
	if err == nil {
		for _, f := range files {
			d.Remove(f.ID)
		}
	}
	return err
}

func (d *Desktop) dropped(paths []string) {
	if d.sending.Load() || len(paths) == 0 {
		return
	}
	if err := d.add(paths); err != nil {
		d.app.Event.Emit("problem", err.Error())
	} else {
		d.app.Event.Emit("files-added")
	}
}

func main() {
	ui.English = !systemChinese()
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	config, err := os.UserConfigDir()
	if err != nil {
		log.Fatal(err)
	}
	config = filepath.Join(config, "HShare")
	host, _ := os.Hostname()
	if host == "" {
		host = "HShare"
	}
	p, warning := loadProfile(config, profile{Device: host, Folder: filepath.Join(home, "Downloads", "HShare")})
	if err := decorateInbox(p.Folder); err != nil {
		log.Printf(ui.Text("设置接收目录图标失败: %v", "Could not set inbox icon: %v"), err)
	}
	n, err := node.New(node.Config{DeviceType: proto.DevicePC, Nickname: p.nickname(), BtName: p.Device, Summary: proto.SummaryFromID(host + "|" + host), ReceiveDir: p.Folder, StartHidden: hiddenAtStartup(config), AppActive: true,
		TCPPort: -1, CoAP: true, BLE: runtime.GOOS == "windows", KeepBLEScanner: true, BLEBackend: "winrt", ProtocolStack: "dual",
		WinRTPath: filepath.Join(filepath.Dir(exe), "honshare-winrt.exe"), RequireDFileSession: true, DTCPPort: -1, DFilePort: -1})
	if err != nil {
		log.Fatal(err)
	}
	d := &Desktop{n: n, alias: p.Alias, shareNickname: p.ShareNickname, configDir: config, issue: warning, name: p.Device, folder: n.Config().ReceiveDir, paths: map[uint64]string{}, dirty: make(chan struct{}, 1), stop: make(chan struct{})}
	d.alwaysAllow.Store(alwaysAllowAtStartup(config))
	d.focusDuringFullscreen.Store(markerEnabled(config, focusFullscreenMarker))
	web, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		log.Fatal(err)
	}
	started := make(chan struct{})
	app := application.New(application.Options{
		Name: "HShare", Icon: icon, Windows: application.WindowsOptions{WndProcInterceptor: d.nativeFrame},
		Services: []application.Service{application.NewService(d), application.NewService(&d.alerts)},
		Assets:   application.AssetOptions{Handler: application.BundledAssetFileServer(web)},
		SingleInstance: &application.SingleInstanceOptions{UniqueID: "org.hshare.desktop", OnSecondInstanceLaunch: func(application.SecondInstanceData) {
			if d.win != nil {
				d.show()
			}
		}},
		OnShutdown: func() { close(d.stop); <-started; d.shutdownLAN(); n.Stop() },
	})
	d.alerts.desktop = d
	d.app = app
	d.win = app.Window.NewWithOptions(mainWindowOptions())
	d.win.OnWindowEvent(events.Common.WindowFocus, func(*application.WindowEvent) {
		d.alerts.windowOpened()
	})
	d.win.OnWindowEvent(events.Common.WindowFilesDropped, func(e *application.WindowEvent) {
		d.dropped(e.Context().DroppedFiles())
	})
	d.win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		d.hidden.Store(true)
		n.SetAppActive(false)
		d.win.Hide()
	})
	tray := app.SystemTray.New()
	d.tray = tray
	tray.SetIcon(icon)
	tray.SetTooltip(ui.Text("HShare · 附近互传", "HShare · Nearby sharing"))
	tray.OnClick(d.show)
	menu := app.NewMenu()
	d.trayLine = menu.Add(ui.Text("正在启动…", "Starting…")).SetEnabled(false)
	menu.AddSeparator()
	menu.Add(ui.Text("打开 HShare", "Open HShare")).OnClick(func(*application.Context) { d.show() })
	menu.Add(ui.Text("打开接收文件夹", "Open inbox")).OnClick(func(*application.Context) {
		if err := d.OpenFolder(); err != nil {
			d.show()
			app.Event.Emit("problem", err.Error())
		}
	})
	menu.AddSeparator()
	menu.Add(ui.Text("退出 HShare", "Quit HShare")).OnClick(func(*application.Context) { app.Quit() })
	tray.SetMenu(menu)
	go func() {
		defer close(started)
		c := inspectServices()
		err := n.Start()
		if err == nil {
			d.restore(c)
		}
		d.mu.Lock()
		d.check = c
		if err != nil {
			d.failure = err.Error()
		} else {
			d.ready = true
		}
		d.mu.Unlock()
		d.mark()
	}()
	go d.listen()
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
