// Package outgoing prepares local files for the file-only share protocols.
package outgoing

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"honshare/internal/ui"
)

type File struct {
	Path string
	fs.FileInfo
}

// Inspect never follows a selected symlink or junction.
func Inspect(path string) (File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return File{}, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return File{}, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return File{}, fmt.Errorf(ui.Text("不支持链接或特殊文件：%s", "Links and special files are unsupported: %s"), path)
	}
	if info.IsDir() && !filepath.IsLocal(filepath.Base(abs)) {
		return File{}, fmt.Errorf(ui.Text("请选择具体文件夹：%s", "Select a specific folder: %s"), path)
	}
	return File{abs, info}, nil
}

// Prepare keeps input order. Call cleanup after the transport has closed all
// files. A failed batch is cleaned up here, before any transfer can start.
func Prepare(paths []string) ([]File, func(), error) {
	files := make([]File, len(paths))
	used := make(map[string]bool)
	for i, p := range paths {
		f, err := Inspect(p)
		if err != nil {
			return nil, nil, err
		}
		files[i] = f
		if !f.IsDir() {
			used[strings.ToLower(f.Name())] = true
		}
	}
	var stage string
	cleanup := func() {
		if stage != "" {
			os.RemoveAll(stage)
		}
	}
	for i, f := range files {
		if !f.IsDir() {
			continue
		}
		if stage == "" {
			var err error
			stage, err = os.MkdirTemp("", "hshare-zip-*")
			if err != nil {
				return nil, nil, err
			}
		}
		name := f.Name() + ".zip"
		for n := 1; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s (%d).zip", f.Name(), n)
		}
		used[strings.ToLower(name)] = true
		dest := filepath.Join(stage, name)
		err := pack(f, dest)
		if err == nil {
			files[i], err = Inspect(dest)
		}
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf(ui.Text("打包 %s 失败：%w", "Could not zip %s: %w"), f.Name(), err)
		}
	}
	return files, cleanup, nil
}

func pack(root File, dest string) error {
	stage, err := os.Stat(filepath.Dir(dest))
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	z := zip.NewWriter(out)
	err = filepath.WalkDir(root.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() && os.SameFile(info, stage) {
			return filepath.SkipDir // the selection may contain the temp directory
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf(ui.Text("不支持链接或特殊文件：%s", "Links and special files are unsupported: %s"), path)
		}
		rel, err := filepath.Rel(filepath.Dir(root.Path), path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") {
			return fmt.Errorf(ui.Text("不支持的 ZIP 路径：%s", "Unsupported ZIP path: %s"), name)
		}
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name = name
		if info.IsDir() {
			h.Name += "/"
			_, err = z.CreateHeader(h)
			return err
		}
		h.Method = zip.Deflate
		w, err := z.CreateHeader(h)
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		current, err := in.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(info, current) {
			return fmt.Errorf(ui.Text("文件已替换：%s", "File replaced: %s"), path)
		}
		n, err := io.Copy(w, in)
		if err == nil && n != info.Size() {
			return fmt.Errorf(ui.Text("文件大小已改变：%s", "File size changed: %s"), path)
		}
		return err
	})
	return errors.Join(err, z.Close(), out.Close())
}
