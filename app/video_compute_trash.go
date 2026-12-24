package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
)

type computeTrashSelection struct {
	A       string `json:"a"`
	B       string `json:"b"`
	UUID    string `json:"uuid"`
	Path    string `json:"path"`
	Version string `json:"version"`
}

type computeTrashResult struct {
	UUID    string `json:"uuid"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

func handleComputeMatchTrashBatch(w http.ResponseWriter, r *http.Request) {
	if !needCompute(w) {
		return
	}
	var input struct {
		Items []computeTrashSelection `json:"items"`
	}
	if !decodeComputeBody(w, r, &input, 256*1024) {
		return
	}
	if len(input.Items) == 0 || len(input.Items) > 128 {
		respondError(w, http.StatusBadRequest, "请勾选 1–128 个要回收的视频")
		return
	}
	seen := make(map[string]bool, len(input.Items))
	for _, item := range input.Items {
		if item.A == "" || item.B == "" || item.A == item.B || item.Path == "" || item.Version == "" ||
			(item.UUID != item.A && item.UUID != item.B) || seen[item.UUID] {
			respondError(w, http.StatusBadRequest, "请勾选候选中的视频，每个视频只能选择一次")
			return
		}
		seen[item.UUID] = true
	}
	results, err := computeStore.trashMatchVideos(r.Context(), input.Items)
	if err != nil {
		computeAPIError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (s *videoComputeStore) trashMatchVideos(ctx context.Context, items []computeTrashSelection) ([]computeTrashResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type selectionRecord struct {
		file           *FileRecord
		size, modified int64
	}
	records := make([]selectionRecord, len(items))
	// Validate the entire request while all references are still active. Moving
	// the reference first must not invalidate later selections in the same batch.
	for i, item := range items {
		var sizeA, timeA, sizeB, timeB int64
		err := s.db.QueryRowContext(ctx, `SELECT a.size,a.mtime,b.size,b.mtime FROM compute_matches m
			JOIN compute_fingerprints a ON a.file=m.a JOIN compute_fingerprints b ON b.file=m.b
			WHERE m.a=? AND m.b=?`, item.A, item.B).Scan(&sizeA, &timeA, &sizeB, &timeB)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errComputeConflict
		}
		if err != nil {
			return nil, err
		}
		left, _, err := matchedRecord(item.A, sizeA, timeA)
		if err != nil {
			return nil, err
		}
		right, _, err := matchedRecord(item.B, sizeB, timeB)
		if err != nil {
			return nil, err
		}
		rec, size, modified := left, sizeA, timeA
		if item.UUID == item.B {
			rec, size, modified = right, sizeB, timeB
		}
		if toRelPath(rec.FullPath) != item.Path || matchVersionKey(size, modified) != item.Version {
			return nil, errComputeConflict
		}
		records[i] = selectionRecord{rec, size, modified}
	}
	results := make([]computeTrashResult, 0, len(items))
	for i, rec := range records {
		result := computeTrashResult{UUID: items[i].UUID}
		// Other processes can change a selected file after preflight. Recheck
		// only that file here; a reference moved earlier is no longer needed.
		current, _, versionErr := matchedRecord(items[i].UUID, rec.size, rec.modified)
		if err := ctx.Err(); err != nil {
			result.Error = "请求已中断，请刷新后确认文件状态"
		} else if versionErr != nil || current.FullPath != rec.file.FullPath {
			result.Error = "视频已变化，请刷新后重新选择"
		} else if err := TrashMove(rec.file.FullPath); err != nil {
			result.Error = err.Error()
		} else {
			result.Success = true
			InvalidateDirSizeCache(rec.file.ParentPath)
		}
		results = append(results, result)
	}
	return results, nil
}
