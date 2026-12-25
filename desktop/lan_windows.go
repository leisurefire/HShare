package main

import (
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"honshare/internal/ui"
)

// Pin the native library for the process lifetime. The Rust session releases
// its sockets, tasks and runtime before hs_lan_read reports EOF.
type lanLibrary struct{ command, read *windows.Proc }

var libraryMu sync.Mutex
var loadedLibrary *lanLibrary

func loadLAN(path string) (*lanLibrary, error) {
	libraryMu.Lock()
	defer libraryMu.Unlock()
	if loadedLibrary != nil {
		return loadedLibrary, nil
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New(ui.Text("需要绝对路径", "An absolute path is required."))
	}
	dll, err := windows.LoadDLL(path)
	if err != nil {
		return nil, err
	}
	command, err := dll.FindProc("hs_lan_command")
	if err != nil {
		dll.Release()
		return nil, err
	}
	read, err := dll.FindProc("hs_lan_read")
	if err != nil {
		dll.Release()
		return nil, err
	}
	loadedLibrary = &lanLibrary{command, read}
	return loadedLibrary, nil
}

type nativePort struct {
	*lanLibrary
	buf []byte
}

func openLANPort(path string, config []byte) (lanPort, error) {
	lib, err := loadLAN(path)
	if err != nil {
		return nil, err
	}
	p := &nativePort{lib, make([]byte, 64*1024)}
	if !p.call(1, config) {
		return nil, errors.New(ui.Text("局域网会话正在使用中", "Network session in use."))
	}
	return p, nil
}
func (p *nativePort) call(op uintptr, b []byte) bool {
	ok, _, _ := p.command.Call(op, uintptr(unsafe.Pointer(unsafe.SliceData(b))), uintptr(len(b)))
	runtime.KeepAlive(b)
	return ok == 1
}
func (p *nativePort) Write(b []byte) (int, error) {
	if !p.call(2, b) {
		return 0, errors.New(ui.Text("局域网会话忙或已关闭", "Network session busy or closed."))
	}
	return len(b), nil
}
func (p *nativePort) Close() error { p.call(3, nil); return nil }
func (p *nativePort) Next() []byte {
	for {
		n, _, _ := p.read.Call(uintptr(unsafe.Pointer(&p.buf[0])), uintptr(len(p.buf)))
		runtime.KeepAlive(p.buf)
		if n == 0 {
			return nil
		}
		if n <= uintptr(len(p.buf)) {
			return p.buf[:n]
		}
		p.buf = make([]byte, n)
	}
}
