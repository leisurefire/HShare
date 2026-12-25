package main

import (
	"encoding/json"
	"honshare/internal/node"
	"honshare/internal/proto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileAndVisibility(t *testing.T) {
	root := t.TempDir()
	n, _ := node.New(node.Config{Nickname: "old", ReceiveDir: root})
	d := Desktop{n: n, ready: true, configDir: root, name: "old", folder: root}
	old := n.Info().Summary
	dest := filepath.Join(root, "新的目录")
	if err := d.SaveProfile(" 本机用户 ", "", "设备", dest); err != nil {
		t.Fatal(err)
	}
	p, msg := loadProfile(root, profile{})
	if msg != "" || p.Alias != "本机用户" || n.Info().Nickname != p.Device || n.Config().ReceiveDir != dest || old != n.Info().Summary {
		t.Fatal(p, msg)
	}
	if d.SaveProfile("x", "", "bad\nname", dest) == nil || d.SaveProfile("x", "", "ok", "relative") == nil || d.SaveProfile("x", "", "ok", filepath.Join(root, "profile.json")) == nil || n.Info().Nickname != p.Device {
		t.Fatal("invalid update")
	}
	if lanName(p.Device, "windows") != "设备" || lanName(p.Device, "darwin") != "设备 · Mac" {
		t.Fatal("platform")
	}
	if d.SetVisibility("hidden") != nil || !hiddenAtStartup(root) || !n.Hidden() || d.SetLAN("whatever") == nil {
		t.Fatal("hidden marker")
	}
	if d.SetVisibility("known") == nil || d.SetVisibility("clear") == nil || !n.Hidden() {
		t.Fatal("obsolete visibility options must not change hidden mode")
	}
	if d.SetVisibility("all") != nil || hiddenAtStartup(root) || n.Hidden() {
		t.Fatal("visibility restore")
	}
}
func TestToastConsent(t *testing.T) {
	for _, action := range []string{"accept", "reject"} {
		pipe := &capturePipe{}
		w := &lanSession{commands: pipe}
		d := &Desktop{lan: w}
		a := &d.alerts
		a.desktop = d
		d.hidden.Store(true)
		a.service = &fakeNotifier{}
		d.lanEvent(w, lanEvent{Event: "asked", ID: "hr:1", Sender: "phone", Files: []struct{ Name string }{{}}, Total: 4})
		if w.request == nil {
			t.Fatal("missing request")
		}
		opts := toastOptions("token", Request{Peer: "a\n\u202eb", Files: []string{"private"}})
		if strings.Contains(opts.Title, "\n") || strings.Contains(opts.Body, "private") {
			t.Fatal(opts)
		}
		a.syncRequests([]Request{*w.request}, nil)
		tok := a.tokens["hr:1"]
		a.respond("old", action)
		a.respond(tok, "other")
		if pipe.Len() != 0 || tok == "" {
			t.Fatal("stale action")
		}
		a.respond(tok, action)
		before := pipe.Len()
		a.respond(tok, action)
		var decision struct {
			Accept bool
			ID     string
		}
		if before == 0 || pipe.Len() != before || json.Unmarshal(pipe.Bytes(), &decision) != nil || decision.ID != "hr:1" || decision.Accept != (action == "accept") {
			t.Fatal(pipe.String())
		}
		a.syncRequests(nil, nil)
		if len(a.tokens) != 0 {
			t.Fatal("stale token")
		}
	}
	if trayStatus(State{Ready: true, Invisible: true}) != "不可发现" || !strings.Contains(trayStatus(State{Ready: true, Requests: []Request{{}}}), "待确认") {
		t.Fatal("tray")
	}
}

func TestShareNicknameMigrationAndEdits(t *testing.T) {
	root := t.TempDir()
	data, _ := json.Marshal(map[string]string{"Alias": "private", "Device": "MagicBook", "Folder": root})
	if err := os.WriteFile(filepath.Join(root, "profile.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	p, msg := loadProfile(root, profile{})
	if msg != "" || p.ShareNickname != "" || p.nickname() != "MagicBook" || p.Alias != "private" {
		t.Fatalf("unexpected migration: %+v", p)
	}
	n, _ := node.New(node.Config{Nickname: p.nickname(), BtName: p.Device, ReceiveDir: root})
	d := Desktop{n: n, ready: true, configDir: root, name: p.Device, alias: p.Alias, folder: root}
	id := n.Info().Summary
	for _, nick := range []string{"小林", "李", "MagicBook", ""} {
		if err := d.SaveProfile("private", " "+nick+" ", p.Device, root); err != nil {
			t.Fatal(err)
		}
		state := d.Snapshot()
		saved, warning := loadProfile(root, profile{})
		if warning != "" || saved.ShareNickname != nick || state.ShareNickname != nick || state.Name != p.Device || n.Info().Summary != id || n.Info().BtName != p.Device || n.Info().Nickname != saved.nickname() {
			t.Fatalf("failed round trip: %+v", saved)
		}
		svc := string(proto.EncodeBLESvcDataHuawei(n.Info().Nickname, n.Info().BtName))
		if strings.Contains(svc, "private") || strings.Count(svc, "MagicBook") != 1 || !strings.Contains(svc, nick) {
			t.Fatalf("unexpected broadcast: %q", svc)
		}
	}
	if d.SaveProfile("private", "bad\nnick", "MagicBook", root) == nil {
		t.Fatal("control characters accepted")
	}
	if d.SaveProfile("private", strings.Repeat("长", 41), "MagicBook", root) == nil {
		t.Fatal("long nickname accepted")
	}
}
