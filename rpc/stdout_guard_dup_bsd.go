//go:build unix && !linux

package rpc

import "syscall"

func dupFD(from, to int) error {
	return syscall.Dup2(from, to)
}
