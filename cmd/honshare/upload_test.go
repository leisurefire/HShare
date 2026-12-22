package main

import (
	"bytes"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"
)

func TestUploadPaths(t *testing.T) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, value := range []string{"one", "two"} {
		part, err := w.CreateFormFile("files", "same.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&b, w.Boundary()).ReadForm(1024)
	if err != nil {
		t.Fatal(err)
	}
	defer form.RemoveAll()
	files := form.File["files"]
	dir := t.TempDir()
	paths, err := stageUpload(dir, files, `["资料/a/same.txt","资料/b/same.txt","空/"]`)
	if err != nil || len(paths) != 2 || filepath.Base(paths[1]) != "空" {
		t.Fatal(paths, err)
	}
	for k, want := range map[string]string{"a": "one", "b": "two"} {
		if got, err := os.ReadFile(filepath.Join(paths[0], k, "same.txt")); err != nil || string(got) != want {
			t.Fatal(k, string(got), err)
		}
	}
	for _, bad := range []string{`["../escape/"]`, `["/abs/"]`, `["C:/abs/"]`, `["a\\..\\x/"]`, `["./"]`} {
		if _, err := stageUpload(dir, nil, bad); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := stageUpload(dir, files, `["dup","dup"]`); err == nil {
		t.Fatal("duplicate file overwritten")
	}
	if _, err := stageUpload(dir, files[:1], ""); err != nil {
		t.Fatal("legacy upload failed", err)
	}
}
