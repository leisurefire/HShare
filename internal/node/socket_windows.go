//go:build windows

package node

import "syscall"

type socketFD = syscall.Handle
