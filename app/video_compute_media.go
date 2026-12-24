package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"time"
)

// This whitelist accepts ordinary video containers. Playlist demuxers (which
// could make the decoder open another URL) and local file access are excluded.
var workerInputOptions = []string{
	"-protocol_whitelist", "http,tcp,pipe",
	"-format_whitelist", "mov,matroska,avi,asf,flv,mpeg,mpegts,mpegvideo,3gp,webm,mp4,m4v",
	"-rw_timeout", "15000000",
}

func (worker *computerWorker) workerVideoDetails(ctx context.Context, input string) (videoDetails, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	args := append([]string{"-v", "error"}, workerInputOptions...)
	args = append(args, "-threads", "1", "-select_streams", "V:0",
		"-show_entries", "stream=width,height,duration:stream_side_data=rotation:format=duration",
		"-of", "json", input)
	data, err := workerCommand(ctx, worker.ffprobe, args...).Output()
	if err != nil {
		return videoDetails{}, errors.New("电脑无法探测视频或读取超时")
	}
	result, err := parseVideoDetails(data)
	if err != nil || result.durationMS == nil || result.width <= 0 || result.height <= 0 {
		return videoDetails{}, errors.New("无法读取视频基本信息")
	}
	if result.width > 8192 || result.height > 8192 || int64(result.width)*int64(result.height) > 7680*4320 ||
		*result.durationMS > 7*24*60*60*1000 {
		return videoDetails{}, errors.New("视频像素数或时长超出当前处理范围")
	}
	return result, nil
}

func (worker *computerWorker) processMedia(ctx context.Context, job computeJob, executor string) (computeResult, error) {
	src, err := worker.sourceProxy(ctx, job)
	if err != nil {
		return computeResult{}, err
	}
	defer src.close()
	details, err := worker.workerVideoDetails(ctx, src.url)
	if err != nil {
		if src.transient.Load() {
			err = errWorkerConnection
		}
		return computeResult{}, err
	}
	result := computeResult{DurationMS: *details.durationMS, Width: details.width, Height: details.height}
	sheet := newWorkerSheet(result.Width, result.Height, result.DurationMS)
	if job.Kind == "preview" {
		err = worker.seekPreview(ctx, src.url, sheet)
	} else if job.Kind == "scan" {
		result.StepMS = max(2000, ((result.DurationMS+maxFingerprintFrames*1000-1)/(maxFingerprintFrames*1000))*1000)
		if result.DurationMS < 12000 {
			result.StepMS = max(250, result.DurationMS/8)
		}
		if executor == "gpu" && int64(result.Width)*int64(result.Height) > 3840*2160 {
			return result, errors.New("超过电脑 GPU 工作槽的分辨率预算，转交 CPU")
		}
		result.Fingerprint, err = worker.scanFrames(ctx, src.url, result.StepMS, sheet, executor)
	} else {
		return computeResult{}, errors.New("工作端不支持此任务")
	}
	if src.transient.Load() {
		return computeResult{}, errWorkerConnection
	}
	if err != nil {
		return computeResult{}, err
	}
	result.Preview, result.Times, err = sheet.finish()
	return result, err
}

type workerSheet struct {
	output   *image.RGBA
	width    int
	height   int
	duration int64
	targets  [6]int64
	times    [6]int64
}

func newWorkerSheet(width, height int, duration int64) *workerSheet {
	tileWidth, tileHeight := 240, 136
	if height > width {
		tileWidth, tileHeight = 144, 224
	}
	sheet := &workerSheet{
		width: tileWidth, height: tileHeight, duration: duration,
		output: image.NewRGBA(image.Rect(0, 0, tileWidth*3, tileHeight*2)),
	}
	draw.Draw(sheet.output, sheet.output.Bounds(), image.NewUniform(color.Black), image.Point{}, draw.Src)
	for i, percent := range [...]int64{8, 24, 40, 56, 72, 88} {
		sheet.targets[i], sheet.times[i] = duration*percent/100, -1
	}
	return sheet
}

func (sheet *workerSheet) box(index int) image.Rectangle {
	x, y := (index%3)*sheet.width, (index/3)*sheet.height
	return image.Rect(x, y, x+sheet.width, y+sheet.height)
}

func (sheet *workerSheet) take(rgb []byte, at int64) {
	for i, target := range sheet.targets {
		if sheet.times[i] >= 0 && distanceMS(sheet.times[i], target) <= distanceMS(at, target) {
			continue
		}
		box := sheet.box(i)
		for y := 0; y < sheet.height; y++ {
			offset := sheet.output.PixOffset(box.Min.X, box.Min.Y+y)
			for x := 0; x < sheet.width; x++ {
				j := (y*sheet.width + x) * 3
				index := offset + x*4
				sheet.output.Pix[index] = rgb[j]
				sheet.output.Pix[index+1] = rgb[j+1]
				sheet.output.Pix[index+2] = rgb[j+2]
				sheet.output.Pix[index+3] = 255
			}
		}
		sheet.times[i] = at
	}
}

func (sheet *workerSheet) finish() ([]byte, []int64, error) {
	hasFrame := false
	for _, at := range sheet.times {
		hasFrame = hasFrame || at >= 0
	}
	if !hasFrame {
		return nil, nil, errors.New("无法抽取任何视频画面")
	}
	var buf bytes.Buffer
	for _, quality := range []int{80, 65, 45, 30} {
		buf.Reset()
		if err := jpeg.Encode(&buf, sheet.output, &jpeg.Options{Quality: quality}); err != nil {
			return nil, nil, err
		}
		if buf.Len() <= maxPreviewBytes {
			return buf.Bytes(), sheet.times[:], nil
		}
	}
	return nil, nil, errors.New("预览图超出单图缓存配额")
}

func workerScale(width, height int) string {
	return fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1",
		width, height, width, height)
}

func (worker *computerWorker) seekPreview(ctx context.Context, input string, sheet *workerSheet) error {
	for i, at := range sheet.targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		frameCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		args := append([]string{"-v", "error", "-nostdin", "-filter_threads", "1", "-threads", "1"}, workerInputOptions...)
		args = append(args, "-ss", fmt.Sprintf("%d.%03d", at/1000, at%1000), "-i", input, "-map", "0:V:0",
			"-frames:v", "1", "-an", "-vf", workerScale(sheet.width, sheet.height),
			"-c:v", "mjpeg", "-threads", "1", "-q:v", "5", "-f", "image2pipe", "pipe:1")
		data, err := workerCommand(frameCtx, worker.ffmpeg, args...).Output()
		cancel()
		if err != nil {
			continue
		}
		frame, err := jpeg.Decode(bytes.NewReader(data))
		if err == nil {
			draw.Draw(sheet.output, sheet.box(i), frame, frame.Bounds().Min, draw.Src)
			sheet.times[i] = at
		}
	}
	return ctx.Err()
}

func (worker *computerWorker) scanFrames(ctx context.Context, input string, step int64, sheet *workerSheet, executor string) ([]byte, error) {
	args := append([]string{"-v", "error", "-nostdin", "-filter_threads", "1", "-threads", "2"}, workerInputOptions...)
	scale := workerScale(sheet.width, sheet.height)
	if executor == "gpu" {
		args = append(args, "-hwaccel", "cuda", "-hwaccel_device", "0", "-hwaccel_output_format", "cuda")
		scale = fmt.Sprintf("scale_cuda=%d:%d:format=nv12:force_original_aspect_ratio=decrease:force_divisible_by=2,hwdownload,format=nv12,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1",
			sheet.width, sheet.height, sheet.width, sheet.height)
	}
	// One sequential decode. Keep only the current small frame, the six
	// preview tiles and the compact fingerprints. Nothing is staged on disk.
	filter := fmt.Sprintf("setpts=PTS-STARTPTS,%s,fps=fps=1000/%d:start_time=0,format=rgb24", scale, step)
	args = append(args, "-i", input, "-map", "0:V:0", "-an", "-sn", "-dn",
		"-vf", filter, "-threads", "1", "-c:v", "rawvideo", "-pix_fmt", "rgb24",
		"-frames:v", fmt.Sprint(maxFingerprintFrames), "-f", "rawvideo", "pipe:1")
	cmd := workerCommand(ctx, worker.ffmpeg, args...)
	frames, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	buffer := make([]byte, sheet.width*sheet.height*3)
	var fingerprints []fingerprintFrame
	count := 0
	for {
		if _, err = io.ReadFull(frames, buffer); err != nil {
			break
		}
		at := min(int64(count)*step, sheet.duration-1)
		sheet.take(buffer, at)
		if hash, usable := hashVideoFrame(buffer, sheet.width, sheet.height); usable {
			if len(fingerprints) == 0 || at > fingerprints[len(fingerprints)-1].At {
				fingerprints = append(fingerprints, fingerprintFrame{At: at, Hash: hash})
			}
		}
		count++
	}
	processErr := cmd.Wait()
	if processErr != nil || !errors.Is(err, io.EOF) || count == 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if executor == "gpu" {
			return nil, errors.New("显卡无法完成此视频的硬解，转交 CPU")
		}
		return nil, errors.New("电脑无法完成视频解码，可重新扫描")
	}
	return encodeFingerprint(fingerprints), nil
}
