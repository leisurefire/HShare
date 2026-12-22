package main

import (
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed folder.ico
var folderIcon []byte

// Only decorate the dedicated default inbox. A custom folder may be shared
// with other apps. Never replace an existing icon or Explorer configuration.
func decorateInbox(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil || !strings.EqualFold(filepath.Clean(dir), filepath.Join(home, "Downloads", "HShare")) {
		return err
	}
	dir = filepath.Clean(dir)
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
		if err != nil {
			return err
		}
		if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return nil
		}
	}
	ini := filepath.Join(dir, "desktop.ini")
	if _, err := os.Lstat(ini); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeShellFile(filepath.Join(dir, "HShare-folder.ico"), folderIcon); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	if err := writeShellFile(ini, []byte("[.ShellClassInfo]\r\nIconResource=HShare-folder.ico,0\r\n")); err != nil {
		return err
	}
	path := windows.StringToUTF16Ptr(dir)
	attrs, err := windows.GetFileAttributes(path)
	if err != nil {
		return err
	}
	// Explorer reads desktop.ini for folders marked read-only or system.
	if err := windows.SetFileAttributes(path, attrs|windows.FILE_ATTRIBUTE_READONLY); err != nil {
		return err
	}
	windows.NewLazySystemDLL("shell32.dll").NewProc("SHChangeNotify").Call(
		0x2000, 0x5, uintptr(unsafe.Pointer(path)), 0) // SHCNE_UPDATEITEM, SHCNF_PATHW
	return nil
}

func writeShellFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return windows.SetFileAttributes(windows.StringToUTF16Ptr(path), windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM)
}
