//go:build windows

package sshkey

import "os"

// processAlive: on Windows FindProcess opens a real handle and fails once the pid is gone
// (same as internal/tunnel's aliveByPID).
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = proc.Release()
	return true
}
