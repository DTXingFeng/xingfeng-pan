package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"
)

type computerWorker struct {
	base        string
	token       string
	ffmpeg      string
	ffprobe     string
	gpuReserve  int
	scanTimeout time.Duration
	client      *http.Client
	stream      *http.Client
}

func workerMain(args []string) error {
	flags := flag.NewFlagSet("pan worker", flag.ContinueOnError)
	server := flags.String("server", "", "树莓派网盘内网地址，例如 http://192.168.1.10:8080")
	tokenFile := flags.String("token-file", "", "电脑任务令牌文件，也可使用 PAN_WORKER_TOKEN")
	ffmpegPath := flags.String("ffmpeg", "ffmpeg", "本机 ffmpeg 可执行文件")
	memory := flags.Int("memory-mib", 0, "工作进程组提交内存硬上限，0 按电脑内存自动选择")
	gpu := flags.Bool("gpu", true, "有 NVIDIA 硬解和空闲显存时启用 GPU 并发")
	gpuReserve := flags.Int("gpu-min-free-mib", 2048, "启动 GPU 工作前至少保留的空闲显存")
	scanTimeout := flags.Duration("scan-timeout", 2*time.Hour, "单个视频最长处理时间")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if (*memory != 0 && (*memory < 128 || *memory > 32768)) || *gpuReserve < 1024 || *scanTimeout <= 0 || flags.NArg() != 0 {
		return errors.New("请检查工作端资源设置，内存预算须为 0（自动）或 128–32768 MiB")
	}
	base, err := workerBaseURL(*server)
	if err != nil {
		return err
	}
	key, err := readWorkerKey(*tokenFile)
	if err != nil {
		return err
	}
	ffmpegExe, err := exec.LookPath(*ffmpegPath)
	if err != nil {
		return errors.New("找不到桌面端 ffmpeg，请检查 -ffmpeg 或 PATH")
	}
	ffprobeExe, err := workerFFprobe(ffmpegExe)
	if err != nil {
		return err
	}
	if *memory == 0 {
		total, _ := workerPhysicalMemory()
		*memory = min(8192, int(^uintptr(0)/computeMiB), max(768, total/4))
	}
	memoryBytes := uint64(*memory) * computeMiB
	if memoryBytes > uint64(^uintptr(0)) {
		return errors.New("此工作端构建无法应用指定内存预算")
	}
	if err := limitWorkerMemory(uintptr(memoryBytes)); err != nil {
		return fmt.Errorf("无法启用内存硬上限: %w", err)
	}
	debug.SetMemoryLimit(int64(memoryBytes / 2))

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = localWorkerDial
	transport.ResponseHeaderTimeout = 10 * time.Second
	defer transport.CloseIdleConnections()
	noRedirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	worker := computerWorker{
		base: base, token: key, ffmpeg: ffmpegExe, ffprobe: ffprobeExe,
		gpuReserve: *gpuReserve, scanTimeout: *scanTimeout,
		client: &http.Client{Transport: transport, CheckRedirect: noRedirect, Timeout: 25 * time.Second},
		stream: &http.Client{Transport: transport, CheckRedirect: noRedirect},
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	gpuAvailable := *gpu && worker.supportsGPU(ctx)
	log.Printf("[电脑算力] 动态并发已启动，NVIDIA 硬解 %v，进程组内存上限 %d MiB", gpuAvailable, *memory)
	worker.schedule(ctx, *memory, gpuAvailable)
	return nil
}

func workerBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("请通过 -server 指定网盘内网 HTTP(S) 地址")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func localWorkerDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 8 * time.Second, KeepAlive: 20 * time.Second}
	var lastErr error
	for _, resolved := range addresses {
		if !resolved.IP.IsPrivate() && !resolved.IP.IsLoopback() && !resolved.IP.IsLinkLocalUnicast() {
			continue
		}
		var conn net.Conn
		conn, lastErr = dialer.DialContext(ctx, network, net.JoinHostPort(resolved.String(), port))
		if lastErr == nil {
			return conn, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("电脑工作端只连接内网地址")
}

func readWorkerKey(path string) (string, error) {
	key := os.Getenv("PAN_WORKER_TOKEN")
	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 1025))
		if err != nil {
			return "", err
		}
		key = string(data)
	}
	key = strings.TrimSpace(strings.TrimPrefix(key, "\ufeff"))
	if len(key) < 32 || len(key) > 1024 || strings.ContainsAny(key, "\r\n") {
		return "", errors.New("请配置独立的电脑任务令牌")
	}
	return key, nil
}

func workerFFprobe(ffmpeg string) (string, error) {
	exe := "ffprobe" + filepath.Ext(ffmpeg)
	if path, err := exec.LookPath(filepath.Join(filepath.Dir(ffmpeg), exe)); err == nil {
		return path, nil
	}
	path, err := exec.LookPath("ffprobe")
	if err != nil {
		return "", errors.New("找不到桌面端 ffprobe")
	}
	return path, nil
}

var errWorkerConnection = errors.New("内网连接暂时中断，任务等待重新领取")

type workerHTTPError struct {
	status  int
	message string
}

func (err *workerHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d %s", err.status, err.message)
}

func (worker *computerWorker) request(ctx context.Context, method, subpath, lease string, body, dst any) error {
	var input io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		input = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, worker.base+computeWorkerPath+subpath, input)
	if err != nil {
		return err
	}
	worker.authorize(req, lease)
	req.Header.Set("Content-Type", "application/json")
	resp, err := worker.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errWorkerConnection, err)
	}
	defer resp.Body.Close()
	var result struct {
		Message string
		Data    json.RawMessage
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&result); err != nil {
		return fmt.Errorf("无法读取网盘响应，HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return &workerHTTPError{status: resp.StatusCode, message: result.Message}
	}
	if dst != nil && len(result.Data) > 0 {
		return json.Unmarshal(result.Data, dst)
	}
	return nil
}

func (worker *computerWorker) authorize(req *http.Request, lease string) {
	req.Header.Set("Authorization", "Bearer "+worker.token)
	if lease != "" {
		req.Header.Set("X-Job-Lease", lease)
	}
}

func workerCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = make([]string, 0, len(os.Environ()))
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		switch strings.ToUpper(name) {
		case "PAN_WORKER_TOKEN", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
		default:
			cmd.Env = append(cmd.Env, variable)
		}
	}
	return cmd
}

func (worker *computerWorker) supportsGPU(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	acceleration, err := workerCommand(ctx, worker.ffmpeg, "-hide_banner", "-hwaccels").Output()
	if err != nil || !strings.Contains(string(acceleration), "cuda") {
		return false
	}
	filters, err := workerCommand(ctx, worker.ffmpeg, "-hide_banner", "-filters").Output()
	return err == nil && strings.Contains(string(filters), "scale_cuda")
}

func (worker *computerWorker) doJob(ctx context.Context, job computeJob, executor string) {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		ticker := time.NewTicker(12 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				err := worker.request(jobCtx, http.MethodPost, job.endpoint("renew"), job.Lease, nil, nil)
				var status *workerHTTPError
				if errors.As(err, &status) && (status.status == 409 || status.status == 401 || status.status == 503) {
					cancel()
					return
				}
			}
		}
	}()

	log.Printf("[%s] 开始 %s #%d", executor, job.Kind, job.ID)
	var result computeResult
	var err error
	if job.Kind == "match" {
		err = worker.matchVideos(jobCtx, job)
	} else {
		timeout := worker.scanTimeout
		if job.Kind == "preview" {
			timeout = 60 * time.Second
		}
		work, stop := context.WithTimeout(jobCtx, timeout)
		result, err = worker.processMedia(work, job, executor)
		timedOut := errors.Is(work.Err(), context.DeadlineExceeded)
		stop()
		if timedOut {
			err = errors.New("视频处理超过任务时限")
		}
	}
	if err != nil && recoverableWorkerError(err) {
		cancel()
		<-renewDone
		log.Printf("[%s] #%d 已中断，已提交的进度保留", executor, job.ID)
		return
	}
	if err != nil {
		result = computeResult{
			Error: err.Error(), RetryCPU: executor == "gpu" && job.Kind == "scan",
		}
	}
	if jobCtx.Err() == nil {
		if reportErr := worker.request(jobCtx, http.MethodPost, job.endpoint("result"), job.Lease, result, nil); reportErr != nil {
			log.Printf("[%s] 回写 #%d 失败: %v", executor, job.ID, reportErr)
		} else if err != nil {
			log.Printf("[%s] #%d: %v", executor, job.ID, err)
		} else {
			log.Printf("[%s] 完成 #%d", executor, job.ID)
		}
	}
	cancel()
	<-renewDone
}

func recoverableWorkerError(err error) bool {
	var status *workerHTTPError
	return errors.Is(err, errWorkerConnection) ||
		(errors.As(err, &status) && (status.status == http.StatusConflict ||
			status.status == http.StatusServiceUnavailable || status.status == http.StatusInsufficientStorage))
}

type workerSource struct {
	url       string
	close     func()
	transient atomic.Bool
}

// FFmpeg only sees an ephemeral loopback URL. The server credential and
// per-job lease stay in the Go process and are never command-line arguments.
func (worker *computerWorker) sourceProxy(ctx context.Context, job computeJob) (*workerSource, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	key, err := computeToken()
	if err != nil {
		listener.Close()
		return nil, err
	}
	path := "/" + key
	source := &workerSource{url: "http://" + listener.Addr().String() + path}
	proxy := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		requestContext, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		defer cancel()
		req, err := http.NewRequestWithContext(requestContext, r.Method,
			worker.base+computeWorkerPath+job.endpoint("input"), nil)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		worker.authorize(req, job.Lease)
		req.Header.Set("Accept-Encoding", "identity")
		if value := r.Header.Get("Range"); value != "" {
			req.Header.Set("Range", value)
		}
		resp, err := worker.stream.Do(req)
		if err != nil {
			if requestContext.Err() == nil {
				source.transient.Store(true)
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 500 {
			source.transient.Store(true)
		}
		for _, header := range []string{"Content-Length", "Content-Range", "Content-Type", "Accept-Ranges", "Last-Modified"} {
			if value := resp.Header.Get(header); value != "" {
				w.Header().Set(header, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
	})}
	source.close = func() { _ = proxy.Close() }
	go proxy.Serve(listener)
	return source, nil
}
