//go:build !windows

package winrt

import "os/exec"

func hideConsole(*exec.Cmd) {}
