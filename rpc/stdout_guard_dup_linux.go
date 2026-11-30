//go:build linux

package rpc

import "syscall"

func dupFD(from, to int) error {
	if from == to {
		return nil
	}
	return syscall.Dup3(from, to, 0)
}
