package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestServicesElevation(t *testing.T) {
	const dir = "C:\\System Folder\\System32"
	for _, tc := range []struct {
		name               string
		startErr, shellErr error
		elevate            bool
		message            string
	}{
		{"ordinary", nil, nil, false, ""},
		{"requires elevation", windows.ERROR_ELEVATION_REQUIRED, nil, true, ""},
		{"cancelled", windows.ERROR_ELEVATION_REQUIRED, windows.ERROR_CANCELLED, true, "取消"},
		{"admin denied", windows.ERROR_ELEVATION_REQUIRED, windows.ERROR_ACCESS_DENIED, true, "权限不足"},
		{"blocked", windows.ERROR_ACCESS_DENIED, nil, false, "权限不足"},
		{"missing console", windows.ERROR_FILE_NOT_FOUND, nil, false, "services.msc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			err := openServiceManager(dir, func(cmd *exec.Cmd) error {
				if cmd.Dir != dir || cmd.Path != dir+"\\mmc.exe" || len(cmd.Args) != 2 || cmd.Args[1] != dir+"\\services.msc" {
					t.Fatal(cmd)
				}
				if tc.startErr != nil {
					return &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: tc.startErr}
				}
				return nil
			}, func(_ windows.Handle, verb, file, args, cwd *uint16, show int32) error {
				count++
				if windows.UTF16PtrToString(verb) != "runas" || windows.UTF16PtrToString(file) != dir+"\\mmc.exe" || windows.UTF16PtrToString(args) != "\""+dir+"\\services.msc\"" || windows.UTF16PtrToString(cwd) != dir || show != windows.SW_SHOWNORMAL {
					t.Fatal("unexpected elevated target")
				}
				return tc.shellErr
			})
			if count > 1 || (count == 1) != tc.elevate {
				t.Fatal("UAC call count", count)
			}
			if tc.message == "" && err != nil || tc.message != "" && (err == nil || !strings.Contains(err.Error(), tc.message)) {
				t.Fatal(err)
			}
		})
	}
}
