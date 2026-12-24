//go:build windows

package main

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	workerKernel32           = windows.NewLazySystemDLL("kernel32.dll")
	workerGlobalMemoryStatus = workerKernel32.NewProc("GlobalMemoryStatusEx")
	workerGetSystemTimes     = workerKernel32.NewProc("GetSystemTimes")
)

func workerPhysicalMemory() (totalMiB, availableMiB int) {
	var status struct {
		length, load                                                                                  uint32
		total, available, pageTotal, pageAvailable, virtualTotal, virtualAvailable, extendedAvailable uint64
	}
	status.length = uint32(unsafe.Sizeof(status))
	if ok, _, _ := workerGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&status))); ok == 0 {
		return 0, 0
	}
	return int(status.total / computeMiB), int(status.available / computeMiB)
}

func workerCPUTimes() (idle, total uint64) {
	var idleTime, kernelTime, userTime windows.Filetime
	ok, _, _ := workerGetSystemTimes.Call(uintptr(unsafe.Pointer(&idleTime)), uintptr(unsafe.Pointer(&kernelTime)), uintptr(unsafe.Pointer(&userTime)))
	if ok == 0 {
		return 0, 0
	}
	ticks := func(value windows.Filetime) uint64 {
		return uint64(value.HighDateTime)<<32 | uint64(value.LowDateTime)
	}
	return ticks(idleTime), ticks(kernelTime) + ticks(userTime)
}

// Associate the worker before starting any child. Windows then accounts all
// FFmpeg/ffprobe children under the same committed-memory budget.
func limitWorkerMemory(bytes uintptr) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			windows.CloseHandle(job)
		}
	}()
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_JOB_MEMORY | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	limits.JobMemoryLimit = bytes
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	runtime.KeepAlive(&limits)
	if err != nil {
		return err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		return err
	}
	// The process owns the handle for its lifetime. Closing it on return
	// would terminate the worker itself as well as any children.
	keep = true
	return nil
}
