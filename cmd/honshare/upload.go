package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
)

// Browsers strip directories from multipart filenames. The optional ordered
// manifest carries relative paths, with a trailing slash for empty directories.
func stageUpload(stage string, files []*multipart.FileHeader, manifest string) ([]string, error) {
	var entries []string
	if manifest == "" {
		for _, f := range files {
			entries = append(entries, f.Filename)
		}
	} else if err := json.Unmarshal([]byte(manifest), &entries); err != nil {
		return nil, err
	}
	var paths []string
	seen := make(map[string]bool)
	for _, entry := range entries {
		name, dir := strings.CutSuffix(entry, "/")
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") || !filepath.IsLocal(name) {
			return nil, errors.New("invalid upload path")
		}
		root, _, _ := strings.Cut(name, "/")
		if !seen[root] {
			paths = append(paths, filepath.Join(stage, root))
			seen[root] = true
		}
		path := filepath.Join(stage, filepath.FromSlash(name))
		if dir {
			if err := os.MkdirAll(path, 0700); err != nil {
				return nil, err
			}
			continue
		}
		if len(files) == 0 {
			return nil, errors.New("missing upload file")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		if err := saveUpload(path, files[0]); err != nil {
			return nil, err
		}
		files = files[1:]
	}
	if len(paths) == 0 || len(files) != 0 {
		return nil, errors.New("invalid upload manifest")
	}
	return paths, nil
}

func saveUpload(path string, file *multipart.FileHeader) error {
	src, err := file.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}
