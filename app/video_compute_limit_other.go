//go:build !windows

package main

import "errors"

func limitWorkerMemory(uintptr) error {
	return errors.New("电脑工作端目前需要 Windows 的进程组内存限制，树莓派请运行服务器模式")
}

func workerPhysicalMemory() (int, int) { return 0, 0 }

func workerCPUTimes() (uint64, uint64) { return 0, 0 }
