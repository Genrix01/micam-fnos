package main

// 录像自动重连（2026-10-11）。
//
// ===== 问题 =====
//
// 官方通道的 sidecar 每次跑约 22 秒就收到 [status] 1（DISCONNECTED），
// 进程退出，录像中断。实测 3 次：446 / 446 / 448 帧后必断。
//
// 官方 camera.py 的解法是 enable_reconnect=True + 指数退避重启
// （__try_start_async）。但那只覆盖 miot_camera_start 失败的场景，
// 且我们要在 sidecar 层管理更简单可控。
//
// ===== 方案：Go 侧看门狗 =====
//
// 检测 sidecar 退出 -> 立即重启 -> 分片继续累积到同一目录。
// 对用户完全透明（录像看起来是连续的，只是多几个分片文件）。
//
// 退避策略：连续失败时逐渐拉长间隔（2s -> 4s -> 8s -> 最多 30s），
// 成功跑够 30 秒就重置退避（说明连接是好的，只是会被踢）。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/micam/micam/internal/miot"
	"github.com/micam/micam/internal/stream"
	"github.com/micam/micam/internal/xiaomi"
)

// miotRecJob 一个录像任务（可自动重连）。
type miotRecJob struct {
	did     string
	name    string
	dir     string
	quality string
	segment int

	mu       sync.Mutex
	cancel   context.CancelFunc
	stopped  bool
	restarts int
}

var (
	miotRecJobsMu sync.Mutex
	miotRecJobs   = map[string]*miotRecJob{} // did -> job
)

// miotHubSockPath 返回某设备录像广播 Hub 的本机 Unix Socket 路径。
func (s *Server) miotHubSockPath(did string) string {
	return filepath.Join(s.dataDir, "run", "miot_hub_"+sanitizeName(did)+".sock")
}

// activeMiotHubSock 检查该设备当前是否有正在运行的录像帧广播 Hub。
func (s *Server) activeMiotHubSock(did string) (string, bool) {
	miotRecJobsMu.Lock()
	job, ok := miotRecJobs[did]
	miotRecJobsMu.Unlock()
	if !ok || job == nil {
		return "", false
	}
	job.mu.Lock()
	stopped := job.stopped
	job.mu.Unlock()
	if stopped {
		return "", false
	}
	sock := s.miotHubSockPath(did)
	if _, err := os.Stat(sock); err != nil {
		return "", false
	}
	return sock, true
}

// startRecordingMiot 用官方通道开始录像（含自动重连）。
func (s *Server) startRecordingMiot(dev *xiaomi.Device) error {
	if _, ok := miotBound(); !ok {
		return fmt.Errorf("官方通道未授权")
	}
	libPath := miot.FindLib("")
	if libPath == "" {
		return fmt.Errorf("找不到 libmiot_camera_lite.so")
	}
	sidecar := miot.FindSidecarRaw()
	if sidecar == "" {
		return fmt.Errorf("找不到 miot_camera.py")
	}

	var model, ip string
	for _, d := range s.allCameras() {
		if d.Did == dev.Did {
			model = d.Model
			ip, _ = s.resolveDeviceIP(d)
			break
		}
	}
	if model == "" {
		return fmt.Errorf("设备信息不完整（model 为空）")
	}

	// TUTK 老旧机型通过云端 HLS 兼容通道进行按段录制
	if IsTutkCamera(dev.Did, model) {
		return s.startRecordingTutkCloud(dev, model)
	}

	if ip == "" {
		return fmt.Errorf("设备信息不完整（model=%s ip 为空）", model)
	}

	// 录像目录：<root>/<设备名>/<日期>/
	dir := filepath.Join(s.rec.GetConfig().Dir, sanitizeName(dev.Name),
		time.Now().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建录像目录失败: %w", err)
	}

	seg := int(s.rec.GetConfig().Segment.Seconds())
	if seg <= 0 {
		seg = 300
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &miotRecJob{
		did: dev.Did, name: dev.Name, dir: dir,
		quality: "3", segment: seg,
		cancel: cancel,
	}

	miotRecJobsMu.Lock()
	if old, ok := miotRecJobs[dev.Did]; ok {
		old.stop()
	}
	miotRecJobs[dev.Did] = job
	miotRecJobsMu.Unlock()

	// 看门狗：跑 sidecar，退出就重启
	go job.run(ctx, s, libPath, sidecar, model, ip)

	// 登记到录制器（界面显示"在录"）
	s.rec.TrackExternal(dev.Did, dev.Name, nil, cancel)

	logf("[rec] 官方通道录像已启动 did=%s (%s @ %s) -> %s", dev.Did, model, ip, dir)
	return nil
}

// run 看门狗主循环：起 sidecar，退出就重启。
func (j *miotRecJob) run(ctx context.Context, s *Server, libPath, sidecar, model, ip string) {
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if s.isPausedForLowSpace() {
			logf("[rec] 磁盘低空间暂停中，退出官方通道看门狗 did=%s", j.did)
			return
		}

		token, ok := miotBound()
		if !ok {
			logf("[rec] 官方通道未授权，录像停止 did=%s", j.did)
			return
		}

		// 每次重启前重新解析一次设备最新局域网 IP；若是异常重连（restarts > 0），跳过 60s 缓存强制刷新，防止 DHCP 换 IP 后撞墙
		liveIP := ip
		j.mu.Lock()
		curRestarts := j.restarts
		j.mu.Unlock()
		if curRestarts > 0 {
			if freshIP := s.forceRefreshDeviceIP(j.did); freshIP != "" {
				liveIP = freshIP
			}
		}
		if liveIP == ip {
			for _, d := range s.allCameras() {
				if d.Did == j.did {
					if curIP, _ := s.resolveDeviceIP(d); curIP != "" {
						liveIP = curIP
					}
					break
				}
			}
		}

		startAt := time.Now()
		curDir := filepath.Join(s.rec.GetConfig().Dir, sanitizeName(j.name),
			startAt.Format("2006-01-02"))
		_ = os.MkdirAll(curDir, 0o755)
		j.dir = curDir

		recChannel := "1"
		recChannels := "1"
		var extraArgs []string
		curDir2 := ""
		if stream.HasSecondLens(model) {
			// 双摄机型：单条 PPCS 连接并发录制 ch0(主摄) + ch1(固定副摄)
			recChannel = "0"
			recChannels = "2"
			curDir2 = filepath.Join(s.rec.GetConfig().Dir, sanitizeName(j.name)+"_副摄",
				startAt.Format("2006-01-02"))
			_ = os.MkdirAll(curDir2, 0o755)
			extraArgs = append(extraArgs, "--out2", curDir2)
		}
		hubSock := s.miotHubSockPath(j.did)
		_ = os.MkdirAll(filepath.Dir(hubSock), 0o700)
		_ = os.Remove(hubSock)
		cmdArgs := []string{
			sidecar,
			"--lib", libPath,
			"--token", token,
			"--did", j.did,
			"--model", model,
			"--ip", liveIP,
			"--channel", recChannel,
			"--channels", recChannels,
			"--quality", j.quality,
			"--segment", fmt.Sprint(j.segment),
			"--out", curDir,
			"--ffmpeg", s.ffmpegPath(),
			"--hub-sock", hubSock,
		}
		cmdArgs = append(cmdArgs, extraArgs...)
		cmd := exec.CommandContext(ctx, miot.PythonBin(), cmdArgs...)
		cmd.Env = withFastDNSEnv()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 0 {
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			return nil
		}
		cmd.WaitDelay = 15 * time.Second
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			logf("[rec] sidecar 启动失败 did=%s: %v（%.0f 秒后重试）", j.did, err, backoff.Seconds())
			if !j.sleep(ctx, backoff) {
				return
			}
			backoff = minDur(backoff*2, maxBackoff)
			continue
		}

		var lastFrameUnix atomic.Int64
		var disconnectedAtUnix atomic.Int64
		var authErrFlag atomic.Int32
		var gotAnyFrame atomic.Bool
		waitDone := make(chan struct{})

		go func() {
			buf := make([]byte, 2048)
			for {
				n, e := stderr.Read(buf)
				if n > 0 {
					chunk := trimNL(string(buf[:n]))
					logf("[rec-miot] %s", chunk)
					if strings.Contains(chunk, "[frame] #") {
						lastFrameUnix.Store(time.Now().Unix())
						gotAnyFrame.Store(true)
						disconnectedAtUnix.Store(0)
					}
					if strings.Contains(chunk, "[status] 1") && time.Since(startAt) >= 5*time.Second {
						disconnectedAtUnix.CompareAndSwap(0, time.Now().Unix())
					}
					low := strings.ToLower(chunk)
					if strings.Contains(low, "401") || strings.Contains(low, "invalid_token") ||
						strings.Contains(low, "token expired") || strings.Contains(low, "unauthorized") {
						authErrFlag.Store(1)
					}
				}
				if e != nil {
					return
				}
			}
		}()

		// Go 侧外部双保险看门狗：防 Python/C 层彻底死锁假活
		go func() {
			tk := time.NewTicker(3 * time.Second)
			defer tk.Stop()
			for {
				select {
				case <-waitDone:
					return
				case <-ctx.Done():
					return
				case <-tk.C:
					nowU := time.Now().Unix()
					if discAt := disconnectedAtUnix.Load(); discAt > 0 && nowU-discAt >= 12 {
						logf("[rec-watchdog] sidecar 断线超过 12s 未自行退出 did=%s，强制清理并重连", j.did)
						_ = os.Remove(hubSock)
						if cmd.Process != nil && cmd.Process.Pid > 0 {
							_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
						}
						return
					}
					if time.Since(startAt) >= 90*time.Second {
						lf := lastFrameUnix.Load()
						base := lf
						if base == 0 {
							base = startAt.Unix()
						}
						if nowU-base >= 65 {
							logf("[rec-watchdog] sidecar 连续 %ds 无视频帧（假活）did=%s，强制清理并重连", nowU-base, j.did)
							_ = os.Remove(hubSock)
							if cmd.Process != nil && cmd.Process.Pid > 0 {
								_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
							}
							return
						}
					}
				}
			}
		}()

		_ = cmd.Wait()
		close(waitDone)
		_ = os.Remove(hubSock)
		s.forceAutoRemux(j.dir)
		if curDir2 != "" {
			s.forceAutoRemux(curDir2)
		}

		select {
		case <-ctx.Done():
			return
		default:
		}

		ran := time.Since(startAt)
		if gotAnyFrame.Load() && ran > 30*time.Second {
			backoff = 2 * time.Second // 真正录到了画面且跑得够久，重置退避
		} else {
			// 未出帧或秒退：可能网络/凭据异常，指数退避避免刷爆日志
			backoff = minDur(backoff*2, maxBackoff)
		}

		j.mu.Lock()
		j.restarts++
		n := j.restarts
		j.mu.Unlock()

		// 出现认证报错或连续多次失败时，主动触发一次 OAuth 令牌续签检查
		if authErrFlag.Load() == 1 || (!gotAnyFrame.Load() && n%5 == 0) {
			go s.forceMiotRefresh()
		}

		logf("[rec] sidecar 退出 did=%s（跑了 %.0f 秒，出帧=%v，第 %d 次重启，%.0f 秒后）",
			j.did, ran.Seconds(), gotAnyFrame.Load(), n, backoff.Seconds())

		if !j.sleep(ctx, backoff) {
			return
		}
	}
}

func (j *miotRecJob) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (j *miotRecJob) stop() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.stopped {
		return
	}
	j.stopped = true
	if j.cancel != nil {
		j.cancel()
	}
}

// stopRecordingMiot 停掉官方通道的录像（含看门狗）。
func (s *Server) stopRecordingMiot(did string) bool {
	miotRecJobsMu.Lock()
	job, ok := miotRecJobs[did]
	if ok {
		delete(miotRecJobs, did)
	}
	miotRecJobsMu.Unlock()
	if ok {
		job.stop()
		s.forceAutoRemux(job.dir)
		logf("[rec] 官方通道录像已停止 did=%s（共重启 %d 次）", did, job.restarts)
	}
	return ok
}

// yieldCameraForLive 实时预览请求接入时，若后台录像正在使用该摄像头，主动停止并让出连接
func (s *Server) yieldCameraForLive(did string) {
	if s.stopRecordingMiot(did) {
		logf("[miot] 实时预览请求接入，已主动让出录像连接 did=%s", did)
		time.Sleep(1500 * time.Millisecond) // 等待摄像头硬件会话表释放
	}
}

// resumeRecordingIfNeeded 实时预览结束后，按需自动恢复全天或动体录像
func (s *Server) resumeRecordingIfNeeded(did string) {
	time.Sleep(3 * time.Second) // 等待预览进程退出并释放连接
	if isMiotStreaming(did) {
		return
	}
	dev, err := s.ensureDevice(did)
	if err != nil || dev == nil || !dev.IsOnline {
		return
	}
	if !s.cfg.RecordEnabled {
		return
	}
	if s.cfg.RecordMode == "always" {
		logf("[rec] 实时预览结束，自动恢复全天录像 did=%s", did)
		_ = s.startRecording(dev)
		return
	}
	if s.cfg.RecordMode == "motion" || s.cfg.RecordMode == "ai_event" {
		motionRec.mu.Lock()
		until, ok := motionRec.activeUntil[did]
		motionRec.mu.Unlock()
		if ok && time.Now().Before(until) {
			logf("[rec-motion] 实时预览结束，恢复动体延录 did=%s (剩余 %.0fs)", did, time.Until(until).Seconds())
			_ = s.startRecording(dev)
		}
	}
}

// withFastDNSEnv 为调用 C 闭源库 libcurl 的 sidecar 注入 glibc DNS 快速退避参数，
// 缓解部分家用路由器丢弃 IPv6 AAAA 查询导致 20s 阻塞超过 libcurl 3s 超时的问题。
func withFastDNSEnv() []string {
	base := os.Environ()
	for _, kv := range base {
		if strings.HasPrefix(kv, "RES_OPTIONS=") {
			return base
		}
	}
	return append(base, "RES_OPTIONS=timeout:1 attempts:1 single-request-reopen")
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// sanitizeName 设备名转安全目录名（与 record 包同规则）。
func sanitizeName(s string) string {
	s = trimNL(s)
	repl := []string{"/", "_", "\\", "_", ":", "_", "*", "_", "?", "_",
		"\"", "_", "<", "_", ">", "_", "|", "_"}
	for i := 0; i < len(repl); i += 2 {
		s = strings.ReplaceAll(s, repl[i], repl[i+1])
	}
	if s == "" {
		s = "camera"
	}
	return s
}

// startRecordingTutkCloud 为 TUTK 早期协议机型启动云端 HLS 兼容录像。
func (s *Server) startRecordingTutkCloud(dev *xiaomi.Device, model string) error {
	dir := filepath.Join(s.rec.GetConfig().Dir, sanitizeName(dev.Name),
		time.Now().Format("2006-01-02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建录像目录失败: %w", err)
	}

	seg := int(s.rec.GetConfig().Segment.Seconds())
	if seg <= 0 {
		seg = 300
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &miotRecJob{
		did: dev.Did, name: dev.Name, dir: dir,
		quality: "3", segment: seg,
		cancel: cancel,
	}

	miotRecJobsMu.Lock()
	if old, ok := miotRecJobs[dev.Did]; ok {
		old.stop()
	}
	miotRecJobs[dev.Did] = job
	miotRecJobsMu.Unlock()

	go job.runTutkCloud(ctx, s, model)

	s.rec.TrackExternal(dev.Did, dev.Name, nil, cancel)
	logf("[rec] 老旧协议云端兼容录像已启动 did=%s (%s) -> %s", dev.Did, model, dir)
	return nil
}

// runTutkCloud TUTK 早期机型云端 HLS 录像主循环。
func (j *miotRecJob) runTutkCloud(ctx context.Context, s *Server, model string) {
	backoff := 3 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		hlsURL, err := s.fetchCloudHLSStream(j.did)
		if err != nil {
			logf("[rec-tutk] 获取云端兼容流失败 did=%s: %v (%.0f 秒后重试)", j.did, err, backoff.Seconds())
			if !j.sleep(ctx, backoff) {
				return
			}
			backoff = minDur(backoff*2, maxBackoff)
			continue
		}

		// 预热与就绪探测：避免小米云转码首片 404 引发录像频繁重启
		if !pollM3U8Ready(ctx, hlsURL, 6*time.Second) {
			logf("[rec-tutk] HLS 地址等待云端就绪超时 did=%s，重新申请", j.did)
			invalidateCloudStream(j.did)
			if !j.sleep(ctx, 2*time.Second) {
				return
			}
			continue
		}

		startAt := time.Now()
		curDir := filepath.Join(s.rec.GetConfig().Dir, sanitizeName(j.name),
			startAt.Format("2006-01-02"))
		_ = os.MkdirAll(curDir, 0o755)
		j.dir = curDir

		outFilePattern := filepath.Join(curDir, "%Y%m%d_%H%M%S.mkv")
		cmd := exec.CommandContext(ctx, s.ffmpegPath(),
			"-hide_banner", "-loglevel", "error",
			"-user_agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
			"-reconnect", "1",
			"-reconnect_at_eof", "1",
			"-reconnect_streamed", "1",
			"-reconnect_on_http_error", "4xx,5xx",
			"-reconnect_delay_max", "3",
			"-rw_timeout", "15000000",
			"-i", hlsURL,
			"-c", "copy",
			"-f", "segment",
			"-segment_time", strconv.Itoa(j.segment),
			"-reset_timestamps", "1",
			"-strftime", "1",
			outFilePattern,
		)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 0 {
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			return nil
		}
		cmd.WaitDelay = 3 * time.Second

		if err := cmd.Start(); err != nil {
			logf("[rec-tutk] ffmpeg 录像启动失败 did=%s: %v", j.did, err)
			if !j.sleep(ctx, backoff) {
				return
			}
			backoff = minDur(backoff*2, maxBackoff)
			continue
		}

		_ = cmd.Wait()

		select {
		case <-ctx.Done():
			return
		default:
		}

		ran := time.Since(startAt)
		if ran > 30*time.Second {
			backoff = 3 * time.Second
		} else {
			backoff = minDur(backoff*2, maxBackoff)
		}

		if !j.sleep(ctx, backoff) {
			return
		}
	}
}
