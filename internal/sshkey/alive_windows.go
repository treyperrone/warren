//go:build windows

package sshkey

import (
	"errors"

	"golang.org/x/sys/windows"
)

// processAlive: OpenProcess alone also succeeds for a process that has exited while anyone still
// holds a handle to it, so the process must also not be signalled (exited). Access denied means
// it exists but isn't ours to open (an elevated shell, say): alive, like EPERM on Unix.
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}
