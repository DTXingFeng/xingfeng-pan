package main

import (
	"context"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const workerSlotMiB = 512

type workerResources struct {
	cpuLoad    int
	totalRAM   int
	freeRAM    int
	freeVRAM   int
	decoderUse int
}

// Admission changes affect the next lease. In-flight work drains at its own pace.
func (r workerResources) blocked(desktop computeDesktopStatus, gpuReserve int) (cpu, gpu string) {
	switch {
	case r.totalRAM == 0:
		return "memory_monitor", "memory_monitor"
	case r.freeRAM < max(1024, r.totalRAM/8)+workerSlotMiB:
		return "memory_pressure", "memory_pressure"
	case desktop.CPUActive+desktop.GPUActive >= desktop.MemorySlots:
		return "memory_budget", "memory_budget"
	}
	if r.cpuLoad >= 85 || (r.cpuLoad < 0 && desktop.CPUActive > 0) {
		cpu = "cpu_pressure"
	}
	switch {
	case !desktop.GPUAvailable:
		gpu = "gpu_unavailable"
	case r.freeVRAM < 0:
		gpu = "gpu_monitor"
	case r.freeVRAM < gpuReserve || r.freeVRAM-gpuReserve < 512:
		gpu = "vram_pressure"
	case r.decoderUse >= 85:
		gpu = "gpu_pressure"
	case r.cpuLoad >= 95:
		gpu = "cpu_pressure"
	}
	return cpu, gpu
}

func (worker *computerWorker) schedule(ctx context.Context, memory int, gpuAvailable bool) {
	var jobs sync.WaitGroup
	defer jobs.Wait()
	var cpuActive, gpuActive atomic.Int32
	var lastError string
	claim := func(executor string, active *atomic.Int32) (bool, error) {
		claimCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var job *computeJob
		err := worker.request(claimCtx, http.MethodPost, "/claim", "", map[string]string{"executor": executor}, &job)
		if err != nil || job == nil {
			return false, err
		}
		active.Add(1)
		jobs.Go(func() {
			defer active.Add(-1)
			worker.doJob(ctx, *job, executor)
		})
		return true, nil
	}

	var previousIdle, previousTotal uint64
	for ctx.Err() == nil {
		resources := workerResources{cpuLoad: -1, freeVRAM: -1, decoderUse: -1}
		if idle, total := workerCPUTimes(); idle >= previousIdle && total > previousTotal {
			if previousTotal != 0 {
				resources.cpuLoad = 100 - int(min(100, (idle-previousIdle)*100/(total-previousTotal)))
			}
			previousIdle, previousTotal = idle, total
		}
		resources.totalRAM, resources.freeRAM = workerPhysicalMemory()
		if gpuAvailable {
			resources.freeVRAM, resources.decoderUse = workerGPUResources(ctx)
		}
		desktop := computeDesktopStatus{
			CPUActive: int(cpuActive.Load()), GPUActive: int(gpuActive.Load()),
			CPUCeiling: min(maxComputeCPU, runtime.NumCPU()), GPUAvailable: gpuAvailable,
			MemoryLimit: memory, MemorySlots: max(1, (memory-128)/workerSlotMiB),
		}
		desktop.CPUBlocked, desktop.GPUBlocked = resources.blocked(desktop, worker.gpuReserve)
		var limits computeLimits
		reportCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := worker.request(reportCtx, http.MethodPost, "/resources", "", desktop, &limits)
		cancel()
		delay := 2 * time.Second
		if err == nil && desktop.CPUBlocked == "" && desktop.CPUActive < min(limits.CPU, desktop.CPUCeiling) {
			var started bool
			started, err = claim("cpu", &cpuActive)
			if started {
				desktop.CPUActive++
				resources.freeRAM -= workerSlotMiB
				delay = 500 * time.Millisecond
			}
		}
		_, gpuBlocked := resources.blocked(desktop, worker.gpuReserve)
		if err == nil && gpuBlocked == "" && desktop.GPUActive < min(limits.GPU, maxComputeGPU) {
			var started bool
			started, err = claim("gpu", &gpuActive)
			if started {
				delay = 500 * time.Millisecond
			}
		}
		if err != nil && ctx.Err() == nil && err.Error() != lastError {
			log.Printf("[电脑算力] 暂不能领取新任务: %v", err)
			lastError = err.Error()
		} else if err == nil && lastError != "" {
			log.Println("[电脑算力] 已恢复连接")
			lastError = ""
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func workerGPUResources(ctx context.Context) (freeMiB, decoderUse int) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	out, err := workerCommand(ctx, "nvidia-smi", "-i", "0", "--query-gpu=memory.free,utilization.decoder,utilization.gpu", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return -1, -1
	}
	fields := strings.Split(strings.TrimSpace(string(out)), ",")
	freeMiB, err = strconv.Atoi(strings.TrimSpace(fields[0]))
	if err != nil {
		return -1, -1
	}
	decoderUse = -1
	for _, field := range fields[1:] {
		if usage, err := strconv.Atoi(strings.TrimSpace(field)); err == nil {
			decoderUse = max(decoderUse, usage)
		}
	}
	return freeMiB, decoderUse
}
