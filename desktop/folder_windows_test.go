package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestInboxOnlyDecoratesDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	if h, err := os.UserHomeDir(); err != nil || h != home {
		t.Fatal("profile not isolated")
	}
	custom := filepath.Join(home, "Custom")
	if err := decorateInbox(custom); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(custom); !os.IsNotExist(err) {
		t.Fatal("custom folder changed")
	}
	dir := filepath.Join(home, "Downloads", "HShare")
	if err := decorateInbox(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "HShare-folder.ico")
	b, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(b, folderIcon) {
		t.Fatal("missing folder artwork")
	}
	ini := filepath.Join(dir, "desktop.ini")
	if err := os.WriteFile(ini, []byte("my settings"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := decorateInbox(dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(ini); err != nil || string(b) != "my settings" {
		t.Fatal("desktop.ini overwritten")
	}
}
