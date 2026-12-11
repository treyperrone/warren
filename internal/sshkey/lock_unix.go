//go:build !windows

package sshkey

import (
	"os"
	"syscall"
)

// tryLock takes an exclusive advisory lock without blocking. The kernel drops it when the process
// exits, however it exits, so a killed holder can never leave a stale lock behind.
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == syscall.EWOULDBLOCK {
		return false, nil
	}
	return err == nil, err
}

func unlock(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
