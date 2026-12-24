package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// Metadata probes and contact sheets share one slot. Preview requests get
// opportunities between files during an explicitly started library scan.
var videoWork = make(chan struct{}, 1)

func acquireVideoWork(ctx context.Context) bool {
	select {
	case videoWork <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

type videoSource struct {
	id   string
	path string
	info os.FileInfo
}

func openVideoSource(id, path string) (videoSource, error) {
	info, err := os.Stat(path)
	if err != nil {
		return videoSource{}, err
	}
	if !info.Mode().IsRegular() {
		return videoSource{}, fmt.Errorf("not a regular file")
	}
	return videoSource{id: id, path: path, info: info}, nil
}

func (src videoSource) modNS() int64 { return src.info.ModTime().UnixNano() }

func (src videoSource) unchanged() bool {
	now, err := os.Stat(src.path)
	return err == nil && os.SameFile(src.info, now) &&
		now.Size() == src.info.Size() && now.ModTime().Equal(src.info.ModTime())
}

type videoDetails struct {
	durationMS *int64
	width      int
	height     int
}

func probeVideoDetails(ctx context.Context, exe, path string) (videoDetails, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-v", "error", "-protocol_whitelist", "file,pipe",
		"-threads", "1", "-select_streams", "V:0",
		"-show_entries", "stream=width,height,duration:stream_side_data=rotation:format=duration", "-of", "json", path)
	output, err := cmd.Output()
	if err != nil {
		return videoDetails{}, err
	}
	return parseVideoDetails(output)
}

func parseVideoDetails(output []byte) (videoDetails, error) {
	var data struct {
		Streams []struct {
			Width    int
			Height   int
			Duration string
			SideData []struct{ Rotation int } `json:"side_data_list"`
		}
		Format struct{ Duration string }
	}
	if err := json.Unmarshal(output, &data); err != nil {
		return videoDetails{}, err
	}
	if len(data.Streams) == 0 {
		return videoDetails{}, errors.New("no video stream")
	}
	stream := data.Streams[0]
	details := videoDetails{width: stream.Width, height: stream.Height}
	for _, side := range stream.SideData {
		if side.Rotation%180 != 0 {
			details.width, details.height = details.height, details.width
			break
		}
	}
	for _, value := range []string{stream.Duration, data.Format.Duration} {
		seconds, err := strconv.ParseFloat(value, 64)
		if err == nil && seconds > 0 && seconds < float64(math.MaxInt64/1000) {
			duration := max(int64(1), int64(math.Round(seconds*1000)))
			details.durationMS = &duration
			break
		}
	}
	if details.durationMS == nil {
		return details, errors.New("unknown duration")
	}
	return details, nil
}

func (src videoSource) saveDetails(ctx context.Context, details videoDetails) error {
	if !src.unchanged() {
		return errors.New("video changed during probing")
	}
	tx, err := DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE files SET size=?, modified_ns=?
		WHERE uuid=? AND full_path=? AND is_dir=0 AND status='active'`,
		src.info.Size(), src.modNS(), src.id, src.path)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO video_details VALUES (?,?,?,?,?,?)
		ON CONFLICT(file_uuid) DO UPDATE SET modified_ns=excluded.modified_ns, size=excluded.size,
		duration_ms=excluded.duration_ms, width=excluded.width, height=excluded.height`,
		src.id, src.modNS(), src.info.Size(), details.durationMS, details.width, details.height)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type videoIndexStatus struct {
	Running bool   `json:"running"`
	Total   int    `json:"total"`
	Done    int    `json:"done"`
	Failed  int    `json:"failed"`
	Stopped bool   `json:"stopped"`
	Error   string `json:"error,omitempty"`
}

var videoIndex = struct {
	sync.Mutex
	videoIndexStatus
	cancel context.CancelFunc
	done   chan struct{}
}{}

func handleVideoIndex(w http.ResponseWriter, r *http.Request) {
	videoIndex.Lock()
	switch r.Method {
	case http.MethodPost:
		if !videoIndex.Running {
			probe := ffprobeExe()
			if probe == "" {
				videoIndex.Unlock()
				respondError(w, http.StatusServiceUnavailable, "未找到 ffprobe，请检查 ffmpeg 配置")
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			videoIndex.videoIndexStatus = videoIndexStatus{Running: true}
			videoIndex.cancel = cancel
			videoIndex.done = make(chan struct{})
			go runVideoIndex(ctx, probe)
		}
	case http.MethodDelete:
		if videoIndex.cancel != nil {
			videoIndex.cancel()
		}
	}
	status := videoIndex.videoIndexStatus
	videoIndex.Unlock()
	respondJSON(w, http.StatusOK, status)
}

func stopVideoIndexAndWait() {
	videoIndex.Lock()
	if videoIndex.cancel != nil {
		videoIndex.cancel()
	}
	done := videoIndex.done
	videoIndex.Unlock()
	if done != nil {
		<-done
	}
}

func runVideoIndex(ctx context.Context, probe string) {
	err := indexMissingVideoDetails(ctx, probe)
	videoIndex.Lock()
	defer videoIndex.Unlock()
	videoIndex.cancel()
	videoIndex.cancel = nil
	videoIndex.Running = false
	videoIndex.Stopped = errors.Is(err, context.Canceled)
	if err != nil && !videoIndex.Stopped {
		log.Printf("[视频库] 索引中断: %v", err)
		videoIndex.Error = "读取视频信息中断，可重新开始"
	}
	close(videoIndex.done)
}

func indexMissingVideoDetails(ctx context.Context, probe string) error {
	from := " FROM files f " + currentVideoDetailsJoin + " WHERE " + activeVideoCondition + " AND d.duration_ms IS NULL"
	var total int
	if err := DB.QueryRowContext(ctx, "SELECT count(*)"+from).Scan(&total); err != nil {
		return err
	}
	videoIndex.Lock()
	videoIndex.Total = total
	videoIndex.Unlock()

	var cursor int64
	for ctx.Err() == nil {
		batch, err := pendingVideoSources(ctx, from, cursor)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, row := range batch {
			if !acquireVideoWork(ctx) {
				return ctx.Err()
			}
			err := indexVideoFile(ctx, probe, row.uuid, row.path)
			<-videoWork
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cursor = row.id
			videoIndex.Lock()
			videoIndex.Done++
			if err != nil {
				videoIndex.Failed++
			}
			videoIndex.Unlock()
		}
	}
	return ctx.Err()
}

type pendingVideo struct {
	id   int64
	uuid string
	path string
}

func pendingVideoSources(ctx context.Context, from string, cursor int64) ([]pendingVideo, error) {
	rows, err := DB.QueryContext(ctx, "SELECT f.id,f.uuid,f.full_path"+from+" AND f.id>? ORDER BY f.id LIMIT 32", cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []pendingVideo
	for rows.Next() {
		var row pendingVideo
		if err := rows.Scan(&row.id, &row.uuid, &row.path); err != nil {
			return nil, err
		}
		batch = append(batch, row)
	}
	return batch, rows.Err()
}

func indexVideoFile(ctx context.Context, probe, id, path string) error {
	src, err := openVideoSource(id, path)
	if err != nil {
		return err
	}
	details, probeErr := probeVideoDetails(ctx, probe, path)
	return errors.Join(probeErr, src.saveDetails(ctx, details))
}

func requestedVideo(w http.ResponseWriter, r *http.Request) (videoSource, bool) {
	id := mux.Vars(r)["uuid"]
	rec, err := GetFileByUUID(id)
	if err != nil || rec.IsDir || !videoExts[rec.Ext] {
		respondError(w, http.StatusNotFound, "视频不存在")
		return videoSource{}, false
	}
	src, err := openVideoSource(id, rec.FullPath)
	if err != nil {
		respondError(w, http.StatusNotFound, "无法读取原视频")
		return videoSource{}, false
	}
	return src, true
}

type contactSheet struct {
	URL      string  `json:"url"`
	Times    []int64 `json:"times_ms"`
	Portrait bool    `json:"portrait"`
}

func (src videoSource) previewURL() string {
	return fmt.Sprintf("/api/video-library/%s/preview.jpg?v=%d-%d", src.id, src.modNS(), src.info.Size())
}

func (src videoSource) cachedPreview(ctx context.Context) (contactSheet, error) {
	result := contactSheet{URL: src.previewURL()}
	var times string
	err := DB.QueryRowContext(ctx, `SELECT p.times, coalesce(d.height>d.width,0)
		FROM video_previews p LEFT JOIN video_details d ON d.file_uuid=p.file_uuid
			AND d.modified_ns=p.modified_ns AND d.size=p.size
		WHERE p.file_uuid=? AND p.modified_ns=? AND p.size=?`,
		src.id, src.modNS(), src.info.Size()).Scan(&times, &result.Portrait)
	if err == nil {
		err = json.Unmarshal([]byte(times), &result.Times)
	}
	return result, err
}

func handleMakeVideoPreview(w http.ResponseWriter, r *http.Request) {
	src, ok := requestedVideo(w, r)
	if !ok {
		return
	}
	if preview, err := src.cachedPreview(r.Context()); err == nil {
		respondJSON(w, http.StatusOK, preview)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if !acquireVideoWork(ctx) {
		respondError(w, http.StatusServiceUnavailable, "视频任务繁忙，请稍后重试")
		return
	}
	defer func() { <-videoWork }()
	if preview, err := src.cachedPreview(ctx); err == nil {
		respondJSON(w, http.StatusOK, preview)
		return
	}

	probe := ffprobeExe()
	if AppConfig.FFmpegPath == "" || probe == "" {
		respondError(w, http.StatusServiceUnavailable, "生成速览需要本机 ffmpeg 和 ffprobe")
		return
	}
	var details videoDetails
	err := DB.QueryRowContext(ctx, `SELECT duration_ms,width,height FROM video_details WHERE
		file_uuid=? AND modified_ns=? AND size=?`, src.id, src.modNS(), src.info.Size()).
		Scan(&details.durationMS, &details.width, &details.height)
	if err != nil || details.durationMS == nil {
		details, err = probeVideoDetails(ctx, probe, src.path)
		if err != nil {
			respondError(w, http.StatusUnprocessableEntity, "无法读取视频时长")
			return
		}
		if err := src.saveDetails(ctx, details); err != nil {
			videoLibraryError(w, err)
			return
		}
	}

	portrait := details.height > details.width
	times, data, err := makeContactSheet(ctx, src.path, *details.durationMS, portrait)
	if err != nil {
		log.Printf("[视频库] 生成速览失败: %v", err)
		respondError(w, http.StatusUnprocessableEntity, "无法生成多帧速览，可重试或直接播放")
		return
	}
	if !src.unchanged() {
		respondError(w, http.StatusConflict, "生成期间视频发生变化，请重试")
		return
	}
	if err := src.savePreview(ctx, times, data); err != nil {
		videoLibraryError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, contactSheet{URL: src.previewURL(), Times: times, Portrait: portrait})
}

func makeContactSheet(ctx context.Context, path string, duration int64, portrait bool) ([]int64, []byte, error) {
	const sheetCols = 3
	tileWidth, tileHeight := 240, 136
	if portrait {
		tileWidth, tileHeight = 144, 224
	}
	offsets := []int64{8, 24, 40, 56, 72, 88}
	times := make([]int64, len(offsets))
	sheet := image.NewRGBA(image.Rect(0, 0, sheetCols*tileWidth, 2*tileHeight))
	draw.Draw(sheet, sheet.Bounds(), image.NewUniform(color.Black), image.Point{}, draw.Src)
	success := 0
	for i, percent := range offsets {
		ms := duration/100*percent + duration%100*percent/100
		times[i] = ms
		frame, err := captureVideoFrame(ctx, path, ms, tileWidth, tileHeight)
		if err != nil {
			times[i] = -1
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			continue
		}
		top := image.Pt((i%sheetCols)*tileWidth, (i/sheetCols)*tileHeight)
		draw.Draw(sheet, image.Rectangle{Min: top, Max: top.Add(image.Pt(tileWidth, tileHeight))}, frame, frame.Bounds().Min, draw.Src)
		success++
	}
	if success == 0 {
		return nil, nil, errors.New("no preview frame extracted")
	}
	var output bytes.Buffer
	err := jpeg.Encode(&output, sheet, &jpeg.Options{Quality: 82})
	return times, output.Bytes(), err
}

func captureVideoFrame(ctx context.Context, path string, ms int64, width, height int) (image.Image, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	scale := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1", width, height, width, height)
	cmd := exec.CommandContext(ctx, AppConfig.FFmpegPath, "-v", "error", "-nostdin", "-filter_threads", "1",
		"-threads", "1", "-protocol_whitelist", "file,pipe", "-ss", fmt.Sprintf("%d.%03d", ms/1000, ms%1000),
		"-i", path, "-map", "0:V:0", "-frames:v", "1", "-an", "-vf", scale,
		"-c:v", "mjpeg", "-threads", "1", "-q:v", "5", "-f", "image2pipe", "pipe:1")
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return jpeg.Decode(bytes.NewReader(data))
}

func (src videoSource) savePreview(ctx context.Context, times []int64, data []byte) error {
	encoded, err := json.Marshal(times)
	if err != nil {
		return err
	}
	tx, err := DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO video_previews
		SELECT uuid,?,?,?,?,? FROM files WHERE uuid=? AND full_path=? AND status='active'
		ON CONFLICT(file_uuid) DO UPDATE SET modified_ns=excluded.modified_ns, size=excluded.size,
		times=excluded.times,jpeg=excluded.jpeg,generated_at=excluded.generated_at`,
		src.modNS(), src.info.Size(), string(encoded), data, time.Now().UnixNano(), src.id, src.path)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return sql.ErrNoRows
	}
	// Bound cached sheets independently of the number of indexed videos.
	if _, err := tx.ExecContext(ctx, `DELETE FROM video_previews WHERE file_uuid IN (
		SELECT file_uuid FROM (SELECT file_uuid, row_number() OVER (ORDER BY generated_at DESC) AS position,
		sum(length(jpeg)) OVER (ORDER BY generated_at DESC ROWS UNBOUNDED PRECEDING) AS bytes
		FROM video_previews) WHERE position>256 OR bytes>?)`, 32*computeMiB); err != nil {
		return err
	}
	return tx.Commit()
}

func handleReadVideoPreview(w http.ResponseWriter, r *http.Request) {
	src, ok := requestedVideo(w, r)
	if !ok {
		return
	}
	var data []byte
	err := DB.QueryRowContext(r.Context(), `SELECT jpeg FROM video_previews
		WHERE file_uuid=? AND modified_ns=? AND size=?`, src.id, src.modNS(), src.info.Size()).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "速览已失效，请重新生成")
		return
	}
	if err != nil {
		videoLibraryError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
