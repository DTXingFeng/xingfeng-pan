package main

import (
	"crypto/rand"
	"encoding/base64"
	"strconv"
	"time"
)

const (
	computeMiB            = 1024 * 1024
	maxFingerprintFrames  = 2048
	fingerprintFrameBytes = 12
	maxFingerprintBytes   = maxFingerprintFrames * fingerprintFrameBytes
	maxPreviewBytes       = 128 * 1024
	maxCorpusBytes        = 48 * computeMiB
	computeDBBytes        = 128 * computeMiB
	computeLease          = 45 * time.Second
	computeWorkerRecent   = 25 * time.Second
	maxComputeMatches     = 20000
	maxMatchesPerVideo    = 12
	computeWorkerPath     = "/api/compute-worker/v1"
	computeUIPath         = "/api/video-library/compute"
	maxComputeCPU         = 16
	maxComputeGPU         = 8
)

type computeLimits struct {
	CPU int `json:"cpu"`
	GPU int `json:"gpu"`
}

type computeDesktopStatus struct {
	CPUActive    int    `json:"cpu_active"`
	GPUActive    int    `json:"gpu_active"`
	CPUCeiling   int    `json:"cpu_ceiling"`
	GPUAvailable bool   `json:"gpu_available"`
	MemoryLimit  int    `json:"memory_mib"`
	MemorySlots  int    `json:"memory_slots"`
	CPUBlocked   string `json:"cpu_blocked,omitempty"`
	GPUBlocked   string `json:"gpu_blocked,omitempty"`
}

func computeToken() (string, error) {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes[:]), nil
}

type computeJob struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	File    string `json:"file,omitempty"`
	Size    int64  `json:"size,omitempty"`
	MTime   int64  `json:"mtime"`
	Lease   string `json:"lease,omitempty"`
	Cursor  int64  `json:"cursor,omitempty"`
	Attempt int    `json:"attempt"`
}

type computeResult struct {
	DurationMS  int64   `json:"duration_ms,omitempty"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	StepMS      int64   `json:"step_ms,omitempty"`
	Fingerprint []byte  `json:"fingerprint,omitempty"`
	Times       []int64 `json:"times,omitempty"`
	Preview     []byte  `json:"preview,omitempty"`
	Error       string  `json:"error,omitempty"`
	RetryCPU    bool    `json:"retry_cpu,omitempty"`
}

type videoFingerprint struct {
	Cursor     int64  `json:"cursor"`
	File       string `json:"file"`
	Size       int64  `json:"size"`
	MTime      int64  `json:"mtime"`
	DurationMS int64  `json:"duration_ms"`
	StepMS     int64  `json:"step_ms"`
	Data       []byte `json:"data"`
}

type computeMatch struct {
	A      string `json:"a"`
	B      string `json:"b"`
	Kind   string `json:"kind"`
	StartA int64  `json:"start_a"`
	EndA   int64  `json:"end_a"`
	StartB int64  `json:"start_b"`
	EndB   int64  `json:"end_b"`
	Frames int    `json:"frames"`
}

type computeMatchBatch struct {
	Cursor  int64          `json:"cursor"`
	Through int64          `json:"through"`
	Matches []computeMatch `json:"matches"`
}

func (job computeJob) endpoint(action string) string {
	return "/jobs/" + strconv.FormatInt(job.ID, 10) + "/" + action
}
