//go:build !windows

package main

import (
	"errors"
)

func openLANPort(string, []byte) (lanPort, error) {
	return nil, errors.New("此平台还未接入同 Wi-Fi 分享")
}

const useMica = false

func inspectServices() Check           { return Check{} }
func (d *Desktop) OpenServices() error { return errors.New("此功能仅适用于 Windows") }

func decorateInbox(string) error { return nil }

func (d *Desktop) nativeFrame(uintptr, uint32, uintptr, uintptr) (uintptr, bool) { return 0, false }
