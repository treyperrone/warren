//go:build !windows

package sshkey

import "syscall"

// processAlive is signal 0, the POSIX existence probe. syscall.Kill directly rather than
// os.FindProcess, which on Linux opens a pidfd that would stay open until a GC.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM // EPERM: alive, someone else's
}
