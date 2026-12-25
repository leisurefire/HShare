package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"honshare/internal/node"
	"honshare/internal/proto"
	"honshare/internal/ui"
)

type LANNetwork struct {
	Name, Address string
	Prefix        int
}

func (d *Desktop) LANNetworks() []LANNetwork {
	var out []LANNetwork
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			sub, ok := addr.(*net.IPNet)
			if !ok || sub.IP.To4() == nil || !sub.IP.IsPrivate() {
				continue
			}
			bits, _ := sub.Mask.Size()
			if bits < 1 || bits > 30 {
				continue
			}
			out = append(out, LANNetwork{iface.Name, sub.IP.String(), bits})
			break
		}
	}
	wlan := func(s string) bool {
		s = strings.ToLower(s)
		return s == "wlan" || s == "wi-fi" || strings.Contains(s, "无线局域网")
	}
	sort.SliceStable(out, func(i, j int) bool { return wlan(out[i].Name) && !wlan(out[j].Name) })
	return out
}

// Only follow adapters explicitly selected by the user. Keep one private
// address per adapter, with the same deterministic order on every refresh.
func selectedLAN(names []string, available []LANNetwork) []LANNetwork {
	out := make([]LANNetwork, 0, len(names))
	for _, name := range names {
		for _, n := range available {
			if n.Name == name {
				out = append(out, n)
				break
			}
		}
	}
	return out
}

type lanEvent struct {
	Addresses                                               []string
	Uncertain                                               bool
	Failed                                                  bool
	Local                                                   string
	Protocol, Event, ID, Sender, Name, Model, State, Reason string
	Total, Done                                             int64
	Files                                                   []struct{ Name string }
	Names                                                   []string
	AllFilesSent                                            bool
}

type lanSession struct {
	displayName string
	adapters    []string
	closed      bool // protected by writeMu
	commands    io.WriteCloser
	writeMu     sync.Mutex
	ready, done chan struct{}
	// The fields below are protected by Desktop.mu.
	addresses []string
	peers     map[string]Peer
	request   *Request
	expected  int
	active    string
	result    chan error
	failed    bool
}

func (w *lanSession) write(value any) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.closed {
		return errors.New(ui.Text("局域网会话已结束", "Network session ended."))
	}
	if err := json.NewEncoder(w.commands).Encode(value); err != nil {
		return errors.New(ui.Text("局域网组件已断开，请重新启用", "Network module disconnected. Enable it again."))
	}
	return nil
}
func (w *lanSession) stop() {
	w.writeMu.Lock()
	if !w.closed {
		w.closed = true
		_ = w.commands.Close()
	}
	w.writeMu.Unlock()
	<-w.done
}

type lanPort interface {
	io.WriteCloser
	Next() []byte
}

func lanName(name, platform string) string {
	suffix := ""
	if platform == "darwin" {
		suffix = " · Mac"
	}
	name = strings.TrimSpace(strings.TrimSuffix(name, suffix))
	if name == "" {
		name = "HShare"
	}
	chars := []rune(name)
	if limit := 60 - len([]rune(suffix)); len(chars) > limit {
		chars = chars[:limit]
	}
	return string(chars) + suffix
}

func startLAN(lib, name, folder, profile string, adapters []string, handle func(*lanSession, lanEvent)) (*lanSession, error) {
	displayName := lanName(name, runtime.GOOS)
	config, err := json.Marshal(map[string]any{
		"name": displayName, "folder": folder,
		"identity": filepath.Join(profile, "nekodrop", "huawei", "identity.pem"),
	})
	if err != nil {
		return nil, err
	}
	port, err := openLANPort(lib, config)
	if err != nil {
		return nil, fmt.Errorf(ui.Text("无法加载同 WLAN 分享模块。%w", "Cannot load the WLAN sharing module. %w"), err)
	}
	w := &lanSession{commands: port, adapters: append([]string(nil), adapters...), displayName: displayName, ready: make(chan struct{}), done: make(chan struct{}), peers: make(map[string]Peer)}
	go func() {
		for {
			data := port.Next()
			if data == nil {
				break
			}
			var e lanEvent
			if json.Unmarshal(data, &e) != nil || e.Protocol != "huawei" {
				continue
			}
			if e.Event == "ready" {
				close(w.ready)
				continue
			}
			handle(w, e)
		}
		w.writeMu.Lock()
		w.closed = true
		w.writeMu.Unlock()
		close(w.done)
		handle(w, lanEvent{Event: "exit"})
	}()
	select {
	case <-w.ready:
		return w, nil
	case <-w.done:
		return nil, errors.New(ui.Text("局域网启动失败，请检查网卡、接收目录和 UDP 5684 端口占用", "WLAN sharing could not start. Check the adapter, inbox and UDP port 5684."))
	case <-time.After(12 * time.Second):
		w.stop()
		return nil, errors.New(ui.Text("局域网组件启动超时", "WLAN sharing timed out during startup."))
	}
}

func (w *lanSession) syncNetworks(available []LANNetwork) error {
	return w.write(map[string]any{"do": "networks", "nets": selectedLAN(w.adapters, available)})
}

func (d *Desktop) watchLAN(w *lanSession) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-d.stop:
			return
		case <-ticker.C:
			// Retry even when addresses are unchanged: an interface may
			// temporarily reject a bind while reconnecting.
			_ = w.syncNetworks(d.LANNetworks())
		}
	}
}

func (w *lanSession) discover() error {
	if err := w.write(map[string]any{"do": "config", "values": map[string]bool{"discoverable": true}}); err != nil {
		return err
	}
	return w.write(map[string]any{"do": "look", "on": true})
}

func (d *Desktop) SetLAN(address string) error {
	if address == "" {
		return d.SetLANNetworks(nil)
	}
	for _, n := range d.LANNetworks() {
		if n.Address == address {
			return d.SetLANNetworks([]string{n.Name})
		}
	}
	return errors.New(ui.Text("所选网络已断开，请重新选择私有 IPv4 网络", "Network disconnected. Choose a private IPv4 network."))
}

func (d *Desktop) SetLANNetworks(names []string) error {
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("已有任务正在进行", "A task is already in progress."))
	}
	defer d.sending.Store(false)
	defer d.mark()
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	if len(names) > 16 {
		return errors.New(ui.Text("最多选择 16 张网卡", "Select up to 16 adapters."))
	}
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || seen[name] {
			return errors.New(ui.Text("请重新选择网卡", "Select the adapters again."))
		}
		seen[name] = true
	}
	if len(names) > 0 && len(selectedLAN(names, d.LANNetworks())) != len(names) {
		return errors.New(ui.Text("所选网络已断开，请刷新网卡列表", "Network disconnected. Refresh the adapter list."))
	}
	return d.setLANLocked(names)
}
func (d *Desktop) setLANLocked(names []string) error {
	if d.n.Hidden() {
		return errors.New(ui.Text("请先开启所有人可发现，同 WLAN 分享会公开设备名称", "Allow everyone to discover this PC first. Same WLAN sharing makes its name visible."))
	}
	select {
	case <-d.stop:
		return errors.New(ui.Text("正在退出", "Exiting"))
	default:
	}
	d.mu.Lock()
	old, saved, ready := d.lan, d.preference, d.ready
	if !ready || old != nil && old.active != "" {
		d.mu.Unlock()
		return errors.New(ui.Text("请等待当前任务完成", "Wait for the current task to finish."))
	}
	d.mu.Unlock()
	if old != nil {
		d.mu.Lock()
		if old.active != "" {
			d.mu.Unlock()
			return errors.New(ui.Text("有新的传输请求，请先处理", "Respond to the new transfer request first."))
		}
		d.lan = nil
		d.mu.Unlock()
		old.stop()
	}
	restore := func() error {
		c := inspectServices()
		d.mu.Lock()
		d.check = c
		d.stage = ui.Text("正在恢复直连", "Restoring Wi-Fi Direct")
		d.mu.Unlock()
		return d.n.ResumePhoneDiscovery(saved, len(c.Conflicts) > 0)
	}
	if len(names) == 0 {
		return restore()
	}
	if err := d.n.PausePhoneDiscovery(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return errors.Join(err, restore())
	}
	profile, err := os.UserCacheDir()
	if err != nil {
		return errors.Join(err, restore())
	}
	w, err := startLAN(filepath.Join(filepath.Dir(exe), "hshare_lan.dll"), d.name, d.folder, filepath.Join(profile, "HShare", "LAN"), names, d.lanEvent)
	if err != nil {
		return errors.Join(err, restore())
	}
	d.mu.Lock()
	d.lan = w
	d.stage = ui.Text("华为分享 · 正在同一局域网查找设备", "Huawei Share · Looking for devices on this network")
	d.mu.Unlock()
	if err = w.syncNetworks(d.LANNetworks()); err == nil {
		err = w.discover()
	}
	if err != nil {
		d.mu.Lock()
		d.lan = nil
		d.mu.Unlock()
		w.stop()
		return errors.Join(err, restore())
	}
	go d.watchLAN(w)
	return nil
}

func (d *Desktop) shutdownLAN() {
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	d.mu.Lock()
	w := d.lan
	d.lan = nil
	d.mu.Unlock()
	if w != nil {
		w.stop()
	}
}

func (d *Desktop) lanEvent(w *lanSession, e lanEvent) {
	d.mu.Lock()
	if d.lan != w {
		d.mu.Unlock()
		return
	}
	defer func() {
		d.mu.Unlock()
		d.mark()
	}()
	switch e.Event {
	case "broadcast":
		if e.Failed {
			d.issue = ui.Text("部分网卡无法发送局域网广播，请检查连接和防火墙设置", "Some adapters cannot broadcast. Check your connection and firewall.")
		} else if d.issue == ui.Text("部分网卡无法发送局域网广播，请检查连接和防火墙设置", "Some adapters cannot broadcast. Check your connection and firewall.") {
			d.issue = ""
		}
		return
	case "networks":
		w.addresses = e.Addresses
		if len(w.addresses) == 0 {
			d.stage = ui.Text("等待所选网卡恢复连接", "Waiting for the selected adapters to reconnect")
		} else {
			d.stage = ui.Text("正在查找局域网设备", "Looking for devices on this network")
		}
		return
	case "peer":
		if !strings.HasPrefix(e.ID, "hw:") {
			return
		}
		typ := proto.DevicePhone
		if strings.HasSuffix(e.Model, "computer") {
			typ = proto.DevicePC
		}
		if strings.HasSuffix(e.Model, "tablet") {
			typ = proto.DevicePad
		}
		w.peers[e.ID] = Peer{DeviceInfo: proto.DeviceInfo{Nickname: e.Name, DeviceType: typ}, Key: e.ID, Uncertain: e.Uncertain, Local: e.Local}
		return
	case "peer_gone":
		delete(w.peers, e.ID)
		return
	case "asked":
		if !strings.HasPrefix(e.ID, "hr:") || w.active != "" || len(e.Files) == 0 || e.Total < 0 {
			return
		}
		names := []string{fmt.Sprintf(ui.Text("%d 个文件（确认后显示文件名）", "Files: %d (names shown after acceptance)"), len(e.Files))}
		w.expected = len(e.Files)
		w.request = &Request{ID: e.ID, Peer: e.Sender, Kind: "file", Size: e.Total, Files: names}
		d.newLANJob(w, node.TaskInfo{ID: e.ID, Dir: "recv", State: "pending", PeerName: e.Sender, Bytes: e.Total, Files: names})
		return
	case "exit":
		w.failed = true
		clear(w.peers)
		d.issue = ui.Text("局域网组件已退出，请重新启用或切换回直连", "The network module stopped. Restart it or switch to Wi-Fi Direct.")
		e.ID = w.active
	case "lost":
		if w.active == "" && strings.HasPrefix(e.ID, "hr:") {
			d.issue = ui.Text("局域网 · 未进入接收确认，", "WLAN · Request failed before confirmation. ") + lanFailure(e.Reason)
			return
		}
	}
	if e.ID == "" || w.active != e.ID || len(d.lanJobs) == 0 {
		return
	}
	t := &d.lanJobs[len(d.lanJobs)-1]
	var problem string
	switch e.Event {
	case "incoming":
		if t.State == "accepted" || t.State == "running" {
			t.State = "running"
			t.Done = e.Done
		}
		return
	case "stored":
		if (t.State != "accepted" && t.State != "running") || len(e.Names) == 0 || (w.expected < 999 && len(e.Names) != w.expected) {
			problem = ui.Text("接收结果异常", "Unexpected receive result")
		} else {
			t.Files = e.Names
			if len(e.Names) == 1 && filepath.IsLocal(e.Names[0]) && filepath.Base(e.Names[0]) == e.Names[0] {
				go d.hashLANFile(t.ID, filepath.Join(d.folder, e.Names[0]), t.Bytes)
			}
		}
	case "send":
		switch e.State {
		case "asking":
			d.stage = ui.Text("同 WLAN · 等待手机确认", "Same WLAN · Waiting for phone confirmation")
			return
		case "sending":
			t.State = "running"
			t.Done = e.Done
			return
		case "sent":
			if !e.AllFilesSent || e.Done != e.Total || e.Total != t.Bytes {
				problem = ui.Text("发送字节数与文件不一致", "Transferred byte count does not match the files.")
			}
		case "declined":
			problem = ui.Text("接收端未同意此次传输", "The recipient did not accept.")
			t.State = "rejected"
		case "failed":
			problem = lanFailure(e.Reason)
		default:
			return
		}
	case "lost":
		problem = lanFailure(e.Reason)
	case "exit":
		problem = d.issue
	default:
		return
	}
	var result error
	if problem == "" {
		t.State = "done"
		t.Done = t.Bytes
		d.stage = ui.Text("同 WLAN · 传输完成", "Same WLAN · Transfer complete")
	} else {
		if t.State != "rejected" {
			t.State = "error"
			t.Error = problem
			d.issue = problem
		}
		result = errors.New(problem)
		d.stage = ui.Text("同 WLAN · 传输结束", "Same WLAN · Transfer ended")
	}
	w.request = nil
	w.active = ""
	w.expected = 0
	if w.result != nil {
		w.result <- result
		w.result = nil
	}
}

func lanFailure(reason string) string {
	switch reason {
	case "busy":
		return ui.Text("局域网已有传输任务", "Another WLAN transfer is in progress.")
	case "peer_gone":
		return ui.Text("设备已离线，请重新搜索", "Device offline. Scan again.")
	case "cancelled":
		return ui.Text("传输已取消或确认超时", "Transfer cancelled or confirmation timed out.")
	}
	return fmt.Sprintf(ui.Text("局域网分享失败 · %.200s", "WLAN sharing failed · %.200s"), reason)
}

func (d *Desktop) newLANJob(w *lanSession, t node.TaskInfo) {
	t.Started = time.Now()
	t.Kind = "file"
	w.active = t.ID
	d.lanJobs = append(d.lanJobs, t)
	if len(d.lanJobs) > 100 {
		d.lanJobs = d.lanJobs[1:]
	}
}

func (d *Desktop) answerLAN(id string, accept bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.lan
	if w == nil || w.request == nil || w.request.ID != id {
		return errors.New(ui.Text("接收请求已结束", "Request expired."))
	}
	if err := w.write(map[string]any{"do": "answer", "id": id, "accept": accept}); err != nil {
		return err
	}
	w.request = nil
	t := &d.lanJobs[len(d.lanJobs)-1]
	if accept {
		t.State = "accepted"
	} else {
		t.State = "rejected"
	}
	d.mark()
	return nil
}

func (d *Desktop) sendLAN(peer string, files []File, paths []string) error {
	d.mu.Lock()
	w := d.lan
	if w == nil || w.failed || w.peers[peer].Key == "" || w.active != "" {
		d.mu.Unlock()
		return errors.New(ui.Text("设备已离线或正在接收，请稍后再试", "Device offline or busy. Try again later."))
	}
	id := fmt.Sprintf("hs:%d", time.Now().UnixNano())
	task := node.TaskInfo{ID: id, PeerName: w.peers[peer].Nickname, Dir: "send", State: "pending"}
	for _, f := range files {
		task.Files = append(task.Files, f.Name)
		task.Bytes += f.Size
	}
	result := make(chan error, 1)
	w.result = result
	d.newLANJob(w, task)
	d.mu.Unlock()
	d.mark()
	if err := w.write(map[string]any{"do": "send", "id": id, "peer": peer, "files": paths}); err != nil {
		d.lanEvent(w, lanEvent{ID: id, Event: "send", State: "failed", Reason: err.Error()})
	}
	select {
	case err := <-result:
		if err == nil && len(paths) == 1 {
			if files[0].Directory {
				// The temporary ZIP is removed as soon as sendLAN returns.
				d.hashLANFile(id, paths[0], task.Bytes)
			} else {
				go d.hashLANFile(id, paths[0], task.Bytes)
			}
		}
		return err
	case <-d.stop:
		return errors.New(ui.Text("正在退出", "Exiting"))
	}
}

// Compare local files from opposite directions in this session. This is
// evidence of matching content only, never attestation of a remote device.
func (d *Desktop) hashLANFile(id, path string, size int64) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil || n != size {
		return
	}
	end, err := f.Stat()
	if err != nil || !os.SameFile(st, end) || !end.ModTime().Equal(st.ModTime()) {
		return
	}
	sum := fmt.Sprintf("%x", h.Sum(nil))
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.lanJobs {
		t := &d.lanJobs[i]
		if t.ID != id || t.State != "done" {
			continue
		}
		t.SHA256 = sum
		for j := range d.lanJobs {
			other := &d.lanJobs[j]
			if other.Dir != t.Dir && other.SHA256 == sum && other.State == "done" {
				other.ContentMatch = true
				t.ContentMatch = true
			}
		}
		d.mark()
		return
	}
}
