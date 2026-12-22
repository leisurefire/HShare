package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"honshare/internal/node"
)

type capturePipe struct{ bytes.Buffer }

func (*capturePipe) Close() error { return nil }

func TestAlwaysAllowReceive(t *testing.T) {
	var pipe capturePipe
	w := &lanSession{commands: &pipe}
	dir := t.TempDir()
	n, err := node.New(node.Config{ReceiveDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	d := &Desktop{n: n, ready: true, lan: w, configDir: dir}
	if alwaysAllowAtStartup(dir) {
		t.Fatal("new profiles must default to manual consent")
	}
	files := []struct{ Name string }{{Name: "sample.txt"}}
	d.lanEvent(w, lanEvent{Event: "asked", ID: "hr:1", Files: files})
	if s := d.receiveState(); len(s.Requests) != 1 || pipe.Len() != 0 {
		t.Fatal("manual consent was skipped")
	}
	if err := d.SetAlwaysAllow(true); err != nil || !alwaysAllowAtStartup(dir) {
		t.Fatalf("could not persist automatic consent: %v", err)
	}
	if s := d.receiveState(); len(s.Requests) != 0 || d.lanJobs[0].State != "accepted" {
		t.Fatal("automatic consent did not answer the request")
	}
	var reply struct {
		ID     string
		Accept bool
	}
	if err := json.Unmarshal(pipe.Bytes(), &reply); err != nil || reply.ID != "hr:1" || !reply.Accept {
		t.Fatalf("wrong reply: %s", &pipe.Buffer)
	}
	if err := d.SetAlwaysAllow(false); err != nil || alwaysAllowAtStartup(dir) {
		t.Fatalf("could not restore manual consent: %v", err)
	}
	d.lanEvent(w, lanEvent{Event: "lost", ID: "hr:1", Reason: "cancelled"})
	d.lanEvent(w, lanEvent{Event: "asked", ID: "hr:2", Files: files})
	if s := d.receiveState(); len(s.Requests) != 1 || s.Requests[0].ID != "hr:2" {
		t.Fatal("manual consent was not restored")
	}
}

func TestLANManualConsent(t *testing.T) {
	for _, yes := range []bool{false, true} {
		var pipe capturePipe
		w := &lanSession{commands: &pipe, peers: map[string]Peer{}}
		d := &Desktop{lan: w, folder: t.TempDir()}
		var e lanEvent
		if err := json.Unmarshal([]byte(`{"id":"hr:1","event":"asked","sender":"phone","total":3,"files":[{"name":""},{"name":""}]}`), &e); err != nil {
			t.Fatal(err)
		}
		d.lanEvent(w, e)
		if w.request == nil || pipe.Len() != 0 {
			t.Fatal("request must wait for user")
		}
		if d.Decide("hr:unknown", true) == nil || pipe.Len() != 0 {
			t.Fatal("stale answer")
		}
		if err := d.Decide("hr:1", yes); err != nil {
			t.Fatal(err)
		}
		var cmd map[string]any
		if json.Unmarshal(pipe.Bytes(), &cmd) != nil || cmd["do"] != "answer" || cmd["id"] != "hr:1" || cmd["accept"] != yes {
			t.Fatal(cmd)
		}
		if yes {
			d.lanEvent(w, lanEvent{Event: "incoming", ID: "hr:1", Done: 3})
			d.lanEvent(w, lanEvent{Event: "stored", ID: "hr:1", Names: []string{"a", "b"}})
			if d.lanJobs[0].State != "done" || d.lanJobs[0].Done != 3 {
				t.Fatal(d.lanJobs)
			}
		} else {
			d.lanEvent(w, lanEvent{Event: "lost", ID: "hr:1", Reason: "cancelled"})
			if d.lanJobs[0].State != "rejected" {
				t.Fatal(d.lanJobs)
			}
		}
		if w.request != nil || w.active != "" {
			t.Fatal("stale request")
		}
	}
}

func TestLANStatus(t *testing.T) {
	w := &lanSession{peers: map[string]Peer{}}
	d := &Desktop{lan: w}
	d.lanEvent(w, lanEvent{Event: "peer", ID: "hw:p", Name: "phone"})
	if w.peers["hw:p"].Nickname != "phone" {
		t.Fatal(w.peers)
	}
	d.lanEvent(w, lanEvent{Event: "peer", ID: "hw:p", Name: "phone", Uncertain: true, Local: "10.0.0.1"})
	if p := w.peers["hw:p"]; !p.Uncertain || p.Waiting || p.Local != "10.0.0.1" {
		t.Fatal(p)
	}
	for _, ev := range []lanEvent{{Event: "send", ID: "hs:1", State: "sent", AllFilesSent: true, Done: 3, Total: 3}, {Event: "send", ID: "hs:1", State: "sent", Done: 1, Total: 3}, {Event: "exit"}} {
		ch := make(chan error, 1)
		w.result = ch
		d.newLANJob(w, node.TaskInfo{ID: "hs:1", Dir: "send", State: "pending", Bytes: 3})
		d.lanEvent(w, ev)
		select {
		case err := <-ch:
			if (err == nil) != ev.AllFilesSent {
				t.Fatal(err)
			}
		default:
			t.Fatal("send never finished")
		}
	}
	if len(w.peers) != 0 || !w.failed {
		t.Fatal("stale peers")
	}
}

func TestLANAdapterSelection(t *testing.T) {
	names := []string{"wifi", "ethernet"}
	available := []LANNetwork{{"vpn", "10.1.2.3", 16}, {"ethernet", "192.168.1.3", 23}, {"wifi", "192.168.3.5", 24}}
	selected := selectedLAN(names, available)
	if len(selected) != 2 || selected[0] != available[2] || selected[1] != available[1] {
		t.Fatal(selected)
	}
	if len(selectedLAN(names, available[:1])) != 0 {
		t.Fatal("must not fall back to VPN")
	}
	available[2].Address = "192.168.6.5"
	if selectedLAN(names, available)[0].Address != "192.168.6.5" {
		t.Fatal("stale IP")
	}
}

func TestLANHashMatchesOnlyOppositeDirection(t *testing.T) {
	d := &Desktop{}
	dst := t.TempDir()
	for i, content := range []string{"abc", "abc", "abd", "abc"} {
		id := string(rune('a' + i))
		dir := "send"
		if i >= 2 {
			dir = "recv"
		}
		d.lanJobs = append(d.lanJobs, node.TaskInfo{ID: id, Dir: dir, State: "done"})
		p := filepath.Join(dst, id)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		d.hashLANFile(id, p, 3)
		if d.lanJobs[i].ContentMatch != (i == 3) {
			t.Fatal(d.lanJobs)
		}
	}
	if !d.lanJobs[0].ContentMatch || !strings.HasPrefix(d.lanJobs[0].SHA256, "ba7816bf") {
		t.Fatal(d.lanJobs)
	}
}

// Optional in-process smoke test. Leave discovery off, send a nonexistent peer ID
// and use only disposable temporary profiles. No files go out on the LAN.
func TestEmbeddedLAN(t *testing.T) {
	exe := os.Getenv("HSHARE_LAN_LIBRARY")
	if exe == "" {
		t.Skip("no library")
	}
	d := &Desktop{folder: t.TempDir()}
	nets := d.LANNetworks()
	if len(nets) == 0 {
		t.Fatal("no private network")
	}
	for i := 0; i < 2; i++ {
		w, err := startLAN(exe, "local-check", d.folder, t.TempDir(), []string{nets[0].Name}, d.lanEvent)
		if err != nil {
			t.Fatal(err)
		}
		d.mu.Lock()
		d.lan = w
		d.mu.Unlock()
		for _, enabled := range []bool{true, false, true} {
			var available []LANNetwork
			if enabled {
				available = nets
			}
			if err := w.syncNetworks(available); err != nil {
				d.shutdownLAN()
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				d.mu.Lock()
				online := len(w.addresses) == 1 && w.addresses[0] == nets[0].Address
				offline := len(w.addresses) == 0
				d.mu.Unlock()
				if (enabled && online) || (!enabled && offline) {
					break
				}
				if time.Now().After(deadline) {
					d.shutdownLAN()
					t.Fatal("network transition failed", enabled)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		d.lanEvent(w, lanEvent{Event: "peer", ID: "hw:missing", Name: "test"})
		finished := make(chan error, 1)
		go func() { finished <- d.sendLAN("hw:missing", []File{{Name: "missing"}}, []string{"missing"}) }()
		select {
		case err := <-finished:
			if err == nil || !strings.Contains(err.Error(), "离线") {
				w.stop()
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			w.stop()
			t.Fatal("no reply")
		}
		d.shutdownLAN()
		select {
		case <-w.done:
		default:
			t.Fatal(io.ErrClosedPipe)
		}
	}
}
