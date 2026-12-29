//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// bindChildrenToThisProcess puts this process in a job object that kills its members when its
// last handle closes, so every child started afterwards is in it from the start. The handle is
// deliberately never closed: it closes when this process exits, however it exits, which is when
// the children must go. Best effort; on failure children are left as before.
func bindChildrenToThisProcess() {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
	}
}
