package outgoing

import (
	"archive/zip"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestFoldersAndFiles(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "项目")
	b := filepath.Join(base, "other", "项目")
	for _, dir := range []string{filepath.Join(a, "空目录"), b} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	original := filepath.Join(base, "项目.ZIP")
	if err := os.WriteFile(original, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise the case where the selected tree contains the staging area.
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, a)
	}
	files, cleanup, err := Prepare([]string{a, original, b})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(files) != 3 || files[1].Path != original || files[0].Name() != "项目 (1).zip" || files[2].Name() != "项目 (2).zip" {
		t.Fatal(files)
	}
	for i, count := range map[int]int{0: 2, 2: 1} {
		r, err := zip.OpenReader(files[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if len(r.File) != count || r.File[0].Name != "项目/" || (count == 2 && r.File[1].Name != "项目/空目录/") {
			t.Fatal(r.File)
		}
	}
	cleanup()
	if _, err := os.Stat(files[0].Path); !os.IsNotExist(err) {
		t.Fatal("temporary archive survived cleanup", err)
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "original" {
		t.Fatal("original changed", err)
	}
}

func TestRejectLinkAndCleanFailedBatch(t *testing.T) {
	stage := t.TempDir()
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, stage)
	}
	a, b := t.TempDir(), t.TempDir()
	if err := os.Symlink(a, filepath.Join(b, "link")); err != nil {
		t.Skip(err)
	}
	if _, cleanup, err := Prepare([]string{a, b}); err == nil {
		cleanup()
		t.Fatal("link accepted")
	}
	if entries, err := fs.ReadDir(os.DirFS(stage), "."); err != nil || len(entries) != 0 {
		t.Fatal("partial batch left behind", entries, err)
	}
}
