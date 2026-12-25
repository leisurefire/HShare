package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"honshare/internal/ui"
)

type profile struct{ Alias, ShareNickname, Device, Folder string }

// Alias was promised to be private. In particular, never migrate it into
// a radio field when opening a profile written before 0.1.7.
func (p profile) nickname() string {
	if p.ShareNickname == "" {
		return p.Device
	}
	return p.ShareNickname
}

func (p profile) validate() error {
	if p.Device == "" {
		return errors.New(ui.Text("请输入设备名称", "Enter a device name."))
	}
	for _, name := range []string{p.Device, p.ShareNickname, p.Alias} {
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 40 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return errors.New(ui.Text("昵称和设备名称限 40 个字符，不能包含控制字符", "Names must be 40 characters or fewer and cannot include control characters."))
		}
	}
	if !filepath.IsAbs(p.Folder) || strings.HasPrefix(filepath.ToSlash(p.Folder), "//") || strings.ContainsRune(p.Folder, 0) {
		return errors.New(ui.Text("请使用本机文件夹的完整路径", "Enter a full path to a local folder."))
	}
	return nil
}

func loadProfile(dir string, fallback profile) (profile, string) {
	var p profile
	data, err := os.ReadFile(filepath.Join(dir, "profile.json"))
	if errors.Is(err, os.ErrNotExist) {
		return fallback, ""
	}
	if err != nil || json.Unmarshal(data, &p) != nil || p.validate() != nil {
		return fallback, ui.Text("无法读取本机资料，已使用默认设置，请核对接收目录", "Could not load your profile. Check the default inbox location.")
	}
	return p, ""
}

func writeProfile(dir string, p profile) error {
	if err := p.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(p.Folder, 0755); err != nil {
		return fmt.Errorf(ui.Text("无法创建接收目录：%w", "Could not create the inbox: %w"), err)
	}
	probe, err := os.CreateTemp(p.Folder, ".hshare-check-*")
	if err != nil {
		return fmt.Errorf(ui.Text("接收目录不可写：%w", "Cannot write to the inbox: %w"), err)
	}
	if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "profile-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(p), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "profile.json"))
}

func (d *Desktop) PickFolder() (string, error) {
	d.mu.Lock()
	dir := d.folder
	d.mu.Unlock()
	owner, ok := d.app.Window.GetByName("profile")
	if !ok {
		owner = d.win
	}
	dlg := d.app.Dialog.OpenFile().AttachToWindow(owner).CanChooseFiles(false).CanChooseDirectories(true).SetTitle(ui.Text("选择接收文件夹", "Choose inbox folder"))
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		dlg.SetDirectory(dir)
	}
	path, err := dlg.PromptForSingleSelection()
	if pickerCancelled(err) {
		return "", nil
	}
	return path, err
}

func (d *Desktop) SaveProfile(alias, shareNickname, name, folder string) error {
	p := profile{Alias: strings.TrimSpace(alias), ShareNickname: strings.TrimSpace(shareNickname), Device: strings.TrimSpace(name), Folder: filepath.Clean(strings.TrimSpace(folder))}
	if err := p.validate(); err != nil {
		return err
	}
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("任务进行中，请稍后再修改", "Busy. Try editing your profile later."))
	}
	defer d.sending.Store(false)
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	defer d.mark()
	d.mu.Lock()
	old := profile{Alias: d.alias, ShareNickname: d.shareNickname, Device: d.name, Folder: d.folder}
	w, saved := d.lan, d.preference
	if !d.ready || (w != nil && w.active != "") || len(d.n.Pending()) != 0 {
		d.mu.Unlock()
		return errors.New(ui.Text("请等待当前请求处理完成", "Respond to the current request first."))
	}
	for _, t := range d.n.Tasks() {
		if t.State == "running" || t.State == "accepted" || t.State == "pending" {
			d.mu.Unlock()
			return errors.New(ui.Text("请等待传输完成", "Wait for the transfer to finish."))
		}
	}
	restartLAN := w != nil && (old.Device != p.Device || old.Folder != p.Folder)
	restartBLE := w == nil && (old.Device != p.Device || old.nickname() != p.nickname())
	if err := d.n.SetLocalProfile(p.nickname(), p.Device, p.Folder, func() error { return writeProfile(d.configDir, p) }); err != nil {
		d.mu.Unlock()
		return err
	}
	d.alias, d.shareNickname, d.name, d.folder = p.Alias, p.ShareNickname, p.Device, p.Folder
	if restartLAN {
		d.lan = nil
	}
	d.mu.Unlock()
	if restartLAN {
		w.stop()
		if err := d.setLANLocked(w.adapters); err != nil {
			_ = d.n.ResumePhoneDiscovery(saved, len(inspectServices().Conflicts) > 0)
			return fmt.Errorf(ui.Text("资料已保存，请重新选择网络：%w", "Profile saved. Select the network again: %w"), err)
		}
	} else if restartBLE && !d.n.Hidden() && d.n.BLEInfo()["enabled"] == true {
		if saved == "" {
			saved = "winrt-compat"
		}
		if err := d.n.SwitchDiscovery(saved, len(inspectServices().Conflicts) > 0); err != nil {
			return fmt.Errorf(ui.Text("资料已保存，请重新启用发现：%w", "Profile saved. Restart discovery: %w"), err)
		}
	}
	return nil
}

// A separate opt-out marker keeps the selected driver intact and prevents
// a transient advertisement while restoring preferences on startup.
func hiddenAtStartup(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "hidden"))
	return !errors.Is(err, os.ErrNotExist)
}

func (d *Desktop) SetVisibility(mode string) error {
	if mode != "all" && mode != "hidden" {
		return errors.New(ui.Text("未知可见性", "Unknown visibility option"))
	}
	hidden := mode != "all"
	if !d.sending.CompareAndSwap(false, true) {
		return errors.New(ui.Text("请等待当前任务完成", "Wait for the current task to finish."))
	}
	defer d.sending.Store(false)
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	defer d.mark()
	d.mu.Lock()
	ready, w, saved := d.ready, d.lan, d.preference
	d.mu.Unlock()
	if !ready || w != nil || len(d.n.Pending()) != 0 {
		return errors.New(ui.Text("请先结束传输并切回 WLAN 直连", "Finish the transfer and switch to Wi-Fi Direct first."))
	}
	marker := filepath.Join(d.configDir, "hidden")
	if hidden {
		if err := os.MkdirAll(d.configDir, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			return err
		}
		if err := d.n.SetHidden(true, saved, false); err != nil {
			d.record(ui.Text("关闭广播", "Stop advertising"), err.Error())
			return err
		}
		d.mu.Lock()
		if strings.Contains(d.issue, ui.Text(" · 关闭广播 · ", " · Stop advertising · ")) {
			d.issue = ""
		}
		d.mu.Unlock()
		return nil
	}
	if !d.n.Hidden() {
		return nil
	}
	if err := d.n.SetHidden(false, saved, len(inspectServices().Conflicts) > 0); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(ui.Text("已开启发现，重启后仍将隐藏：%w", "Discovery is on but will be hidden after restart: %w"), err)
	}
	return nil
}
