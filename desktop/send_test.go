package main

import (
	"archive/zip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDesktopFolderLANRetry(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	w := &lanSession{commands: writer, peers: map[string]Peer{"hw:p": {Key: "hw:p"}}}
	d := &Desktop{ready: true, lan: w, paths: map[uint64]string{}, stop: make(chan struct{})}
	defer close(d.stop)
	dir := filepath.Join(t.TempDir(), "相册")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.add([]string{dir, dir}); err != nil || len(d.files) != 1 || !d.files[0].Directory {
		t.Fatal(d.files, err)
	}
	decoder := json.NewDecoder(reader)
	for _, state := range []string{"declined", "sent"} {
		finished := make(chan error, 1)
		go func() { finished <- d.Send("hw:p", false, "") }()
		var cmd struct {
			ID    string
			Files []string
		}
		received := make(chan error, 1)
		go func() { received <- decoder.Decode(&cmd) }()
		select {
		case err := <-received:
			if err != nil || len(cmd.Files) != 1 || filepath.Base(cmd.Files[0]) != "相册.zip" {
				t.Fatal(cmd, err)
			}
		case err := <-finished:
			t.Fatal("early return", err)
		case <-time.After(5 * time.Second):
			t.Fatal("no LAN command")
		}
		path := cmd.Files[0]
		z, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		z.Close()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		d.lanEvent(w, lanEvent{ID: cmd.ID, Event: "send", State: state, AllFilesSent: true, Done: st.Size(), Total: st.Size()})
		if err := <-finished; (err == nil) != (state == "sent") {
			t.Fatal(state, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("ZIP still present", err)
		}
		if state == "declined" && len(d.files) != 1 {
			t.Fatal("selection lost on rejection")
		}
	}
	job := d.lanJobs[1]
	if len(d.files) != 0 || job.Files[0] != "相册.zip" || job.Bytes == 0 || job.SHA256 == "" {
		t.Fatal(d.files, job)
	}
}
