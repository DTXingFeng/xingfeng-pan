package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
)

func registerComputeWorker(router *mux.Router) {
	worker := router.PathPrefix(computeWorkerPath).Subrouter()
	worker.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			if !computeAvailable() {
				respondError(w, http.StatusServiceUnavailable, "电脑工作端未启用")
				return
			}
			key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(key), []byte(computeStore.token)) != 1 {
				respondError(w, http.StatusUnauthorized, "电脑任务令牌无效")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	worker.HandleFunc("/claim", handleComputeClaim).Methods("POST")
	worker.HandleFunc("/resources", handleComputeDesktopResources).Methods("POST")
	worker.HandleFunc("/jobs/{id:[0-9]+}/renew", handleComputeRenew).Methods("POST")
	worker.HandleFunc("/jobs/{id:[0-9]+}/input", handleComputeInput).Methods("GET", "HEAD")
	worker.HandleFunc("/jobs/{id:[0-9]+}/result", handleComputeResult).Methods("POST")
	worker.HandleFunc("/jobs/{id:[0-9]+}/fingerprints", handleComputeFingerprints).Methods("GET")
	worker.HandleFunc("/jobs/{id:[0-9]+}/matches", handleComputeMatches).Methods("POST")
}

func registerComputeUI(library *mux.Router) {
	ui := library.PathPrefix("/compute").Subrouter()
	ui.HandleFunc("", handleComputeStatus).Methods("GET", "OPTIONS")
	ui.HandleFunc("/run", handleComputeRun).Methods("POST", "OPTIONS")
	ui.HandleFunc("/resources", handleComputeLimits).Methods("POST", "OPTIONS")
	ui.HandleFunc("/matches", handleComputeMatchList).Methods("GET", "OPTIONS")
	ui.HandleFunc("/matches/trash", handleComputeMatchTrash).Methods("POST", "OPTIONS")
	ui.HandleFunc("/matches/trash-batch", handleComputeMatchTrashBatch).Methods("POST", "OPTIONS")
	ui.HandleFunc("/groups", handleComputeGroups).Methods("GET", "OPTIONS")
	ui.HandleFunc("/review", handleComputeReview).Methods("POST", "OPTIONS")
	ui.HandleFunc("/failures", handleComputeFailureList).Methods("GET", "OPTIONS")
	ui.HandleFunc("/preview/{uuid}", handleComputePreview).Methods("GET", "POST", "OPTIONS")
	browser := ui.PathPrefix("/browser").Subrouter()
	browser.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if needCompute(w) {
				next.ServeHTTP(w, r)
			}
		})
	})
	browser.HandleFunc("/claim", handleComputeClaim).Methods("POST")
	browser.HandleFunc("/jobs/{id:[0-9]+}/input", func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Job-Lease", r.URL.Query().Get("lease"))
		handleComputeInput(w, r)
	}).Methods("GET", "HEAD")
	browser.HandleFunc("/jobs/{id:[0-9]+}/renew", handleComputeRenew).Methods("POST")
	browser.HandleFunc("/jobs/{id:[0-9]+}/result", handleComputeResult).Methods("POST")
	browser.HandleFunc("/jobs/{id:[0-9]+}/fingerprints", handleComputeFingerprints).Methods("GET")
	browser.HandleFunc("/jobs/{id:[0-9]+}/matches", handleComputeMatches).Methods("POST")

}

func computeAvailable() bool {
	return AppConfig != nil && computeStore != nil && AppConfig.AuthToken != computeStore.token
}

func needCompute(w http.ResponseWriter) bool {
	if computeAvailable() {
		return true
	}
	respondError(w, http.StatusServiceUnavailable, "请在服务器配置独立的 worker_token")
	return false
}

func decodeComputeBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		respondError(w, http.StatusBadRequest, "请求格式或大小无效")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		respondError(w, http.StatusBadRequest, "请求格式或大小无效")
		return false
	}
	return true
}

func computeAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errComputeLease), errors.Is(err, errComputeConflict):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errComputeSpace), errors.Is(err, errComputeQuota):
		respondError(w, http.StatusInsufficientStorage, err.Error())
	default:
		videoLibraryError(w, err)
	}
}

func handleComputeStatus(w http.ResponseWriter, r *http.Request) {
	if !computeAvailable() {
		respondJSON(w, http.StatusOK, computeStatus{State: "idle", Phase: "scan"})
		return
	}
	status, err := computeStore.status(r.Context())
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, status)
}

func handleComputeRun(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	var input struct{ Action string }
	if !decodeComputeBody(w, r, &input, 1024) {
		return
	}
	var err error
	if input.Action == "start" {
		err = computeStore.newRun(r.Context())
	} else {
		err = computeStore.setRunState(r.Context(), input.Action)
	}
	if err != nil {
		computeAPIError(w, err)
		return
	}
	handleComputeStatus(w, r)
}

func handleComputeLimits(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	var input struct {
		CPU *int `json:"cpu"`
		GPU *int `json:"gpu"`
	}
	if !decodeComputeBody(w, r, &input, 1024) {
		return
	}
	if input.CPU == nil || *input.CPU < 1 || *input.CPU > maxComputeCPU ||
		input.GPU == nil || *input.GPU < 0 || *input.GPU > maxComputeGPU {
		respondError(w, http.StatusBadRequest, "CPU 并发范围为 1–16，GPU 并发范围为 0–8")
		return
	}
	limits := computeLimits{CPU: *input.CPU, GPU: *input.GPU}
	if err := computeStore.setLimits(r.Context(), limits); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, limits)
}

func handleComputeDesktopResources(w http.ResponseWriter, r *http.Request) {
	var desktop computeDesktopStatus
	if !decodeComputeBody(w, r, &desktop, 1024) {
		return
	}
	respondJSON(w, http.StatusOK, computeStore.reportDesktop(desktop))
}

func handleComputeMatchList(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, min(page, 1000))
	kind := r.URL.Query().Get("kind")
	const size = 24
	pairs, total, err := computeStore.matchPage(r.Context(), kind, (page-1)*size, size)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"pairs": pairs, "total": total, "page_size": size})
}

func handleComputeMatchTrash(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	var input struct {
		A    string `json:"a"`
		B    string `json:"b"`
		UUID string `json:"uuid"`
		Path string `json:"path"`
	}
	if !decodeComputeBody(w, r, &input, 16*1024) {
		return
	}
	if input.A == "" || input.B == "" || input.A == input.B || input.Path == "" ||
		(input.UUID != input.A && input.UUID != input.B) {
		respondError(w, http.StatusBadRequest, "请选择这一对候选中的一个视频")
		return
	}
	if err := computeStore.trashMatchVideo(r.Context(), input.A, input.B, input.UUID, input.Path); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func handleComputeGroups(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(2000, max(1, page))
	review := r.URL.Query().Get("review")
	if review != "" && review != "pending" && review != "reviewed" {
		respondError(w, http.StatusBadRequest, "整理状态无效")
		return
	}
	const pageSize = 24
	groups, total, err := computeStore.groupPage(r.Context(), review, (page-1)*pageSize, pageSize)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"groups": groups, "total": total, "page_size": pageSize})
}

func handleComputeReview(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	var input struct {
		UUID    string `json:"uuid"`
		Version string `json:"version"`
		Review  string `json:"review"`
	}
	if !decodeComputeBody(w, r, &input, 1024) {
		return
	}
	if input.UUID == "" || input.Version == "" || (input.Review != "pending" && input.Review != "keep" && input.Review != "ignore") {
		respondError(w, http.StatusBadRequest, "整理标记无效")
		return
	}
	if err := computeStore.setReview(r.Context(), input.UUID, input.Version, input.Review); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func handleComputeFailureList(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	failures, err := computeStore.failures(r.Context())
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, failures)
}

func handleComputePreview(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	src, ok := requestedVideo(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if preview, err := src.cachedPreview(ctx); err == nil {
		respondJSON(w, http.StatusOK, map[string]any{"state": "done", "preview": preview})
		return
	}
	if r.Method == "POST" {
		if err := computeStore.queuePreview(ctx, src); err != nil {
			respondError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	state, reason, err := computeStore.previewState(ctx, src)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	if state == "done" {
		state, reason = "failed", "速览缓存已失效，请重新生成"
	}
	respondJSON(w, http.StatusOK, map[string]string{"state": state, "error": reason})
}

func handleComputeClaim(w http.ResponseWriter, r *http.Request) {
	var input struct{ Executor string }
	if !decodeComputeBody(w, r, &input, 1024) {
		return
	}
	if input.Executor != "cpu" && input.Executor != "gpu" {
		respondError(w, http.StatusBadRequest, "工作槽类型无效")
		return
	}
	job, err := computeStore.claim(r.Context(), input.Executor)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, job)
}

func requestLease(r *http.Request) (int64, string) {
	id, _ := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	return id, r.Header.Get("X-Job-Lease")
}

func handleComputeRenew(w http.ResponseWriter, r *http.Request) {
	id, lease := requestLease(r)
	if err := computeStore.renew(r.Context(), id, lease); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func handleComputeResult(w http.ResponseWriter, r *http.Request) {
	var result computeResult
	if !decodeComputeBody(w, r, &result, 224*1024) {
		return
	}
	id, lease := requestLease(r)
	if err := computeStore.finish(r.Context(), id, lease, result); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func verifyMatchLease(w http.ResponseWriter, r *http.Request) bool {
	id, lease := requestLease(r)
	job, _, err := computeStore.jobByLease(r.Context(), id, lease)
	if err != nil {
		computeAPIError(w, err)
		return false
	}
	if job.Kind != "match" {
		respondError(w, http.StatusForbidden, "此任务没有指纹读取权限")
		return false
	}
	return true
}

func handleComputeFingerprints(w http.ResponseWriter, r *http.Request) {
	if !verifyMatchLease(w, r) {
		return
	}
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	items, err := computeStore.fingerprints(r.Context(), cursor)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, items)
}

func handleComputeMatches(w http.ResponseWriter, r *http.Request) {
	var batch computeMatchBatch
	if !decodeComputeBody(w, r, &batch, 128*1024) {
		return
	}
	id, lease := requestLease(r)
	if err := computeStore.saveMatches(r.Context(), id, lease, batch); err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func handleComputeInput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, lease := requestLease(r)
	job, _, err := computeStore.jobByLease(ctx, id, lease)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	if job.Kind != "scan" && job.Kind != "preview" {
		respondError(w, http.StatusForbidden, "此任务没有原片读取权限")
		return
	}
	if strings.Contains(r.Header.Get("Range"), ",") {
		respondError(w, http.StatusRequestedRangeNotSatisfiable, "只支持单个读取范围")
		return
	}
	src, err := computeOriginal(job)
	if err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}

	root, err := os.OpenRoot(AppConfig.MountPath)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	defer root.Close()
	file, err := root.Open(filepath.FromSlash(toRelPath(src.path)))
	if err != nil {
		computeAPIError(w, err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, src.info) || info.Size() != job.Size || info.ModTime().UnixNano() != job.MTime {
		respondError(w, http.StatusConflict, "原视频已变化")
		return
	}

	http.ServeContent(w, r, filepath.Base(src.path), info.ModTime(), file)
}
