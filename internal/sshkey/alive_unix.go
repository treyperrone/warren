//go:build !windows

package sshkey

import (
	"os"
	"syscall"
)

// processAlive is signal 0, the POSIX existence probe (same as internal/tunnel's aliveByPID).
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
