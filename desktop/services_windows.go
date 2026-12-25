package main

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"

	"honshare/internal/ui"
)

var useMica = w32.SupportsBackdropTypes()

func serviceNames() (map[uint32][]string, error) {
	mgr, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_ENUMERATE_SERVICE)
	if err != nil {
		return nil, err
	}
	defer windows.CloseServiceHandle(mgr)
	names := map[uint32][]string{}
	buf := make([]byte, 256*1024)
	var resume uint32
	for {
		var need, num uint32
		err = windows.EnumServicesStatusEx(mgr, windows.SC_ENUM_PROCESS_INFO, windows.SERVICE_WIN32, windows.SERVICE_ACTIVE, &buf[0], uint32(len(buf)), &need, &num, &resume, nil)
		if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
			return nil, err
		}
		for _, s := range unsafe.Slice((*windows.ENUM_SERVICE_STATUS_PROCESS)(unsafe.Pointer(&buf[0])), int(num)) {
			if pid := s.ServiceStatusProcess.ProcessId; pid != 0 {
				names[pid] = append(names[pid], windows.UTF16PtrToString(s.DisplayName)+" ("+windows.UTF16PtrToString(s.ServiceName)+")")
			}
		}
		if err == nil || num == 0 {
			return names, err
		}
	}
}

func inspectServices() Check {
	c := Check{Windows: true}
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		c.Warning = ui.Text("无法读取进程列表，请手动检查", "Could not read the process list. Check manually.")
		return c
	}
	defer windows.CloseHandle(h)
	names, err := serviceNames()
	if err != nil {
		c.Warning = ui.Text("未能读取服务名称，仅显示已知进程", "Service names unavailable. Showing known processes only.")
	}
	var p windows.ProcessEntry32
	p.Size = uint32(unsafe.Sizeof(p))
	for err = windows.Process32First(h, &p); err == nil; err = windows.Process32Next(h, &p) {
		exe := windows.UTF16ToString(p.ExeFile[:])
		if services := names[p.ProcessID]; len(services) > 0 {
			for _, service := range services {
				c.observe(exe, service)
			}
		} else {
			c.observe(exe, "")
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		c.Warning = ui.Text("进程检查未完成，请手动确认", "Process check incomplete. Check manually.")
	}
	return c
}

// The UI never supplies a path, arguments, or a verb to the elevated process.
func (d *Desktop) OpenServices() error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf(ui.Text("无法定位 Windows 系统目录：%w", "Cannot locate the Windows system folder: %w"), err)
	}
	return openServiceManager(dir, func(cmd *exec.Cmd) error {
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}, windows.ShellExecute)
}

type shellExecuteFunc func(windows.Handle, *uint16, *uint16, *uint16, *uint16, int32) error

func openServiceManager(dir string, start func(*exec.Cmd) error, execute shellExecuteFunc) error {
	mmc, msc := filepath.Join(dir, "mmc.exe"), filepath.Join(dir, "services.msc")
	cmd := exec.Command(mmc, msc)
	cmd.Dir = dir
	err := start(cmd)
	if errors.Is(err, windows.ERROR_ELEVATION_REQUIRED) {
		// Only the fixed, system-provided MMC console needs administrator rights.
		err = execute(0, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(mmc), windows.StringToUTF16Ptr(windows.EscapeArg(msc)), windows.StringToUTF16Ptr(dir), windows.SW_SHOWNORMAL)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_CANCELLED):
		return errors.New(ui.Text("已取消管理员授权，未打开 Windows 服务", "Administrator prompt cancelled. Services did not open."))
	case errors.Is(err, windows.ERROR_ACCESS_DENIED), errors.Is(err, windows.ERROR_ELEVATION_REQUIRED):
		return errors.New(ui.Text("权限不足，无法打开 Windows 服务。请联系电脑管理员", "Access denied. Contact your administrator to open Services."))
	default:
		return fmt.Errorf(ui.Text("无法打开 Windows 服务，可按 Win + R 输入 services.msc。%w", "Could not open Services. Press Win + R and enter services.msc. %w"), err)
	}
}
