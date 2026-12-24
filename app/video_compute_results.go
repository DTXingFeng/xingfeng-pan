package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
)

func computeOriginal(job computeJob) (videoSource, error) {
	rec, err := GetFileByUUID(job.File)
	if err != nil || rec.IsDir || !videoExts[rec.Ext] {
		return videoSource{}, errors.New("视频不在当前文件库")
	}
	base, err := filepath.EvalSymlinks(AppConfig.MountPath)
	if err != nil {
		return videoSource{}, err
	}
	path, err := filepath.EvalSymlinks(rec.FullPath)
	if err != nil {
		return videoSource{}, err
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return videoSource{}, errors.New("视频不在网盘挂载目录内")
	}
	// Keep the catalog path for version validation and database updates.
	src, err := openVideoSource(job.File, rec.FullPath)
	if err != nil || !videoVersionMatches(job.Size, job.MTime, src) {
		return videoSource{}, errors.New("原视频已变化，下次扫描会重新处理")
	}
	return src, nil
}

func validateComputeResult(job computeJob, result computeResult) error {
	if result.DurationMS <= 0 || result.DurationMS > 7*24*60*60*1000 ||
		result.Width <= 0 || result.Width > 8192 || result.Height <= 0 || result.Height > 8192 {
		return errors.New("视频属性超出可处理范围")
	}
	if job.Kind == "scan" {
		if result.StepMS < 250 || result.StepMS > 600000 {
			return errors.New("指纹采样间隔无效")
		}
		if _, err := decodeFingerprint(result.Fingerprint, result.DurationMS); err != nil {
			return err
		}
	} else if len(result.Fingerprint) > 0 {
		return errors.New("速览任务包含额外指纹数据")
	}

	if len(result.Preview) == 0 && job.Kind == "scan" && len(result.Times) == 0 {
		return nil
	}
	if len(result.Preview) == 0 || len(result.Preview) > maxPreviewBytes || len(result.Times) != 6 {
		return errors.New("速览图或时间点无效")
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(result.Preview))
	if err != nil || ((config.Width != 720 || config.Height != 272) && (config.Width != 432 || config.Height != 448)) {
		return errors.New("速览图尺寸无效")
	}
	last := int64(-1)
	for _, time := range result.Times {
		if time == -1 {
			continue
		}
		if time < last || time > result.DurationMS {
			return errors.New("速览时间点无效")
		}
		last = time
	}
	if last < 0 {
		return errors.New("速览没有可用画面")
	}
	return nil
}

func (s *videoComputeStore) finish(ctx context.Context, id int64, lease string, result computeResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, executor, err := s.jobByLease(ctx, id, lease)
	if err != nil {
		return err
	}
	s.seeWorker(executor)
	if result.Error != "" {
		return s.markFailed(ctx, job, result.Error, result.RetryCPU && executor == "gpu" && job.Kind == "scan")
	}
	if err := s.checkSpace(); err != nil {
		return err
	}
	if job.Kind == "match" {
		return s.finishMatch(ctx, job)
	}
	if err := validateComputeResult(job, result); err != nil {
		return err
	}
	src, err := computeOriginal(job)
	if err != nil {
		return s.markFailed(ctx, job, err.Error(), false)
	}
	if job.Kind == "scan" {
		var used int64
		err := s.db.QueryRowContext(ctx, "SELECT coalesce(sum(length(data)),0) FROM compute_fingerprints WHERE file<>?", job.File).Scan(&used)
		if err != nil {
			return err
		}
		if used+int64(len(result.Fingerprint)) > maxCorpusBytes {
			return s.markFailed(ctx, job, errComputeQuota.Error(), false)
		}
	}
	details := videoDetails{durationMS: &result.DurationMS, width: result.Width, height: result.Height}
	if err := src.saveDetails(ctx, details); err != nil {
		return err
	}
	if len(result.Preview) > 0 {
		if err := src.savePreview(ctx, result.Times, result.Preview); err != nil {
			return err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if job.Kind == "scan" {
		_, err = tx.ExecContext(ctx, `INSERT INTO compute_fingerprints VALUES(?,?,?,?,?,coalesce(?,X''))
			ON CONFLICT(file) DO UPDATE SET size=excluded.size,mtime=excluded.mtime,
			duration_ms=excluded.duration_ms,step_ms=excluded.step_ms,data=excluded.data`,
			job.File, job.Size, job.MTime, result.DurationMS, result.StepMS, result.Fingerprint)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE compute_jobs SET state='done',lease='',expires=0,error='' WHERE id=?", job.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *videoComputeStore) finishMatch(ctx context.Context, job computeJob) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM compute_jobs WHERE kind='scan' AND (state IN ('queued','running') OR (state='done' AND id>?))",
		job.Cursor).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return errComputeConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE compute_jobs SET state='done',lease='',expires=0,error='' WHERE id=?; UPDATE compute_state SET state='done' WHERE id=1", job.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *videoComputeStore) fingerprints(ctx context.Context, after int64) ([]videoFingerprint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.id,p.file,p.size,p.mtime,p.duration_ms,p.step_ms,p.data
		FROM compute_jobs j JOIN compute_fingerprints p ON p.file=j.file AND p.size=j.size AND p.mtime=j.mtime
		WHERE j.kind='scan' AND j.state='done' AND j.id>? ORDER BY j.id LIMIT 12`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []videoFingerprint{}
	for rows.Next() {
		var item videoFingerprint
		if err := rows.Scan(&item.Cursor, &item.File, &item.Size, &item.MTime, &item.DurationMS, &item.StepMS, &item.Data); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *videoComputeStore) saveMatches(ctx context.Context, id int64, lease string, batch computeMatchBatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, _, err := s.jobByLease(ctx, id, lease)
	if err != nil {
		return err
	}
	if job.Kind != "match" || job.Cursor != batch.Cursor || batch.Through <= batch.Cursor ||
		len(batch.Matches) > 12*maxMatchesPerVideo {
		return errComputeConflict
	}
	if err := s.checkSpace(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	covered, err := compareCovered(ctx, tx, batch)
	if err != nil {
		return err
	}
	var existing int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM compute_matches").Scan(&existing); err != nil {
		return err
	}
	for _, match := range batch.Matches {
		if !covered[match.A] && !covered[match.B] {
			return errors.New("候选不属于此次比较范围")
		}
		inserted, err := saveOneComputeMatch(ctx, tx, match, existing < maxComputeMatches)
		if err != nil {
			return err
		}
		if inserted {
			existing++
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE compute_jobs SET cursor=? WHERE id=?", batch.Through, job.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func compareCovered(ctx context.Context, tx *sql.Tx, batch computeMatchBatch) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,file FROM compute_jobs WHERE kind='scan' AND state='done'
		AND id>? AND id<=? ORDER BY id LIMIT 13`, batch.Cursor, batch.Through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]bool{}
	var last int64
	for rows.Next() {
		var id int64
		var file string
		if err := rows.Scan(&id, &file); err != nil {
			return nil, err
		}
		files[file], last = true, id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if last != batch.Through || len(files) > 12 {
		return nil, errComputeConflict
	}
	return files, nil
}

func saveOneComputeMatch(ctx context.Context, tx *sql.Tx, match computeMatch, allowInsert bool) (bool, error) {
	if match.A >= match.B || (match.Kind != "same" && match.Kind != "overlap" && match.Kind != "scene") ||
		match.Frames < 3 || match.Frames > maxFingerprintFrames {
		return false, errors.New("匹配结果无效")
	}
	var lengthA, lengthB int64
	err := tx.QueryRowContext(ctx, `SELECT a.duration_ms,b.duration_ms FROM compute_fingerprints a
		JOIN compute_fingerprints b ON b.file=? WHERE a.file=?`, match.B, match.A).Scan(&lengthA, &lengthB)
	if err != nil {
		return false, err
	}
	if match.StartA < 0 || match.EndA <= match.StartA || match.EndA > lengthA ||
		match.StartB < 0 || match.EndB <= match.StartB || match.EndB > lengthB {
		return false, errors.New("匹配时间段无效")
	}
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO compute_matches
		SELECT ?,?,?,?,?,?,?,? WHERE ?`, match.A, match.B, match.Kind, match.StartA, match.EndA, match.StartB, match.EndB, match.Frames, allowInsert)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil || count > 0 {
		return count > 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE compute_matches SET kind=?,start_a=?,end_a=?,start_b=?,end_b=?,frames=?
		WHERE a=? AND b=? AND
		frames+(CASE kind WHEN 'same' THEN 2*? WHEN 'overlap' THEN ? ELSE 0 END)<?`,
		match.Kind, match.StartA, match.EndA, match.StartB, match.EndB, match.Frames,
		match.A, match.B, maxFingerprintFrames, maxFingerprintFrames, rankMatch(match))
	return false, err
}

type matchedFile struct {
	UUID     string `json:"uuid"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Duration int64  `json:"duration_ms"`
	Size     int64  `json:"size"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Version  string `json:"version"`
	Review   string `json:"review"`
	Cover    string `json:"cover,omitempty"`
}

type matchedVideoPair struct {
	computeMatch
	Left  matchedFile `json:"left"`
	Right matchedFile `json:"right"`
}

type matchPageEntry struct {
	computeMatch
	sizeA, timeA, sizeB, timeB int64
	durationA, durationB       int64
	reviewA, reviewB           string
}

func (s *videoComputeStore) matchPage(ctx context.Context, kind string, offset, limit int) ([]matchedVideoPair, int, error) {
	var trashed string
	if err := DB.QueryRowContext(ctx, `SELECT json_group_array(uuid) FROM files WHERE status='trashed' AND is_dir=0`).Scan(&trashed); err != nil {
		return nil, 0, err
	}
	const visible = `(?='' OR m.kind=?)
		AND m.a NOT IN (SELECT value FROM json_each(?)) AND m.b NOT IN (SELECT value FROM json_each(?))`
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM compute_matches m WHERE `+visible, kind, kind, trashed, trashed).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.a,m.b,m.kind,m.start_a,m.end_a,m.start_b,m.end_b,m.frames,
		a.size,a.mtime,b.size,b.mtime,a.duration_ms,b.duration_ms,coalesce(ra.review,'pending'),coalesce(rb.review,'pending') FROM compute_matches m
		JOIN compute_fingerprints a ON a.file=m.a JOIN compute_fingerprints b ON b.file=m.b
		LEFT JOIN compute_reviews ra ON ra.file=a.file AND ra.size=a.size AND ra.mtime=a.mtime
		LEFT JOIN compute_reviews rb ON rb.file=b.file AND rb.size=b.size AND rb.mtime=b.mtime
		WHERE `+visible+` ORDER BY CASE m.kind WHEN 'same' THEN 0 WHEN 'overlap' THEN 1 ELSE 2 END,
		m.frames DESC,m.a,m.b LIMIT ? OFFSET ?`, kind, kind, trashed, trashed, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	var entries []matchPageEntry
	for rows.Next() {
		var row matchPageEntry
		if err := rows.Scan(&row.A, &row.B, &row.Kind, &row.StartA, &row.EndA, &row.StartB, &row.EndB, &row.Frames,
			&row.sizeA, &row.timeA, &row.sizeB, &row.timeB, &row.durationA, &row.durationB, &row.reviewA, &row.reviewB); err != nil {
			rows.Close()
			return nil, 0, err
		}
		entries = append(entries, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()

	result := []matchedVideoPair{}
	for _, entry := range entries {
		a, okA := findMatchedFile(ctx, entry.A, entry.sizeA, entry.timeA, entry.durationA, entry.reviewA)
		b, okB := findMatchedFile(ctx, entry.B, entry.sizeB, entry.timeB, entry.durationB, entry.reviewB)
		if okA && okB {
			result = append(result, matchedVideoPair{computeMatch: entry.computeMatch, Left: a, Right: b})
		}
	}
	return result, total, nil
}

func (s *videoComputeStore) trashMatchVideo(ctx context.Context, a, b, selected, expectedPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sizeA, timeA, sizeB, timeB int64
	err := s.db.QueryRowContext(ctx, `SELECT a.size,a.mtime,b.size,b.mtime FROM compute_matches m
		JOIN compute_fingerprints a ON a.file=m.a JOIN compute_fingerprints b ON b.file=m.b
		WHERE m.a=? AND m.b=?`, a, b).Scan(&sizeA, &timeA, &sizeB, &timeB)
	if errors.Is(err, sql.ErrNoRows) {
		return errComputeConflict
	}
	if err != nil {
		return err
	}
	left, _, err := matchedRecord(a, sizeA, timeA)
	if err != nil {
		return err
	}
	right, _, err := matchedRecord(b, sizeB, timeB)
	if err != nil {
		return err
	}
	rec := left
	if selected == b {
		rec = right
	}
	if toRelPath(rec.FullPath) != expectedPath {
		return errComputeConflict
	}
	if err := TrashMove(rec.FullPath); err != nil {
		return err
	}
	InvalidateDirSizeCache(rec.ParentPath)
	return nil
}

func findMatchedFile(ctx context.Context, id string, size, modified, duration int64, review string) (matchedFile, bool) {
	rec, src, err := matchedRecord(id, size, modified)
	if err != nil {
		return matchedFile{}, false
	}
	file := matchedFile{UUID: id, Name: rec.Name, Path: toRelPath(rec.FullPath), Duration: duration,
		Size: size, Version: matchVersionKey(size, modified), Review: review}
	_ = DB.QueryRowContext(ctx, `SELECT width,height FROM video_details WHERE file_uuid=? AND size=? AND modified_ns=?`,
		id, size, modified).Scan(&file.Width, &file.Height)
	if cached, err := src.cachedPreview(ctx); err == nil {
		file.Cover = cached.URL
	} else if rec.HasThumbnail {
		if _, err := os.Stat(GetThumbnailPath(id)); err == nil {
			file.Cover = "/api/thumb?uuid=" + id
		}
	}
	return file, true
}

func matchedRecord(id string, size, modified int64) (*FileRecord, videoSource, error) {
	rec, err := GetFileByUUID(id)
	if err != nil || rec.IsDir || !videoExts[rec.Ext] {
		return nil, videoSource{}, errComputeConflict
	}
	src, err := openVideoSource(id, rec.FullPath)
	if err != nil || !videoVersionMatches(size, modified, src) {
		return nil, videoSource{}, errComputeConflict
	}
	return rec, src, nil
}

func (s *videoComputeStore) failures(ctx context.Context) ([]map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT file,error FROM compute_jobs WHERE kind='scan' AND state='failed' ORDER BY id LIMIT 100")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]string{}
	for rows.Next() {
		var id, reason string
		if err := rows.Scan(&id, &reason); err != nil {
			return nil, err
		}
		name := "视频已移除"
		if rec, err := GetFileByUUID(id); err == nil {
			name = rec.Name
		}
		result = append(result, map[string]string{"file": id, "name": name, "error": strings.TrimSpace(reason)})
	}
	return result, rows.Err()
}

func videoVersionMatches(size, modified int64, src videoSource) bool {
	return size == src.info.Size() && modified == src.modNS()
}
