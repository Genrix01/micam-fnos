package main

// 录像 API。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/micam/micam/internal/config"
	"github.com/micam/micam/internal/record"
	"github.com/micam/micam/internal/xiaomi"
)

// cs2RecJob 传统 CS2 通道录像看门狗（断线自动重连 + 跨天切目录 + 彻底杜绝 ffmpeg 假死）。
type cs2RecJob struct {
	did      string
	name     string
	mu       sync.Mutex
	cancel   context.CancelFunc
	stopped  bool
	restarts int
}

var (
	cs2RecJobsMu sync.Mutex
	cs2RecJobs   = map[string]*cs2RecJob{}
)

func (j *cs2RecJob) stop() {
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

func (s *Server) stopRecordingCS2(did string) bool {
	cs2RecJobsMu.Lock()
	job, ok := cs2RecJobs[did]
	if ok {
		delete(cs2RecJobs, did)
	}
	cs2RecJobsMu.Unlock()
	if ok {
		job.stop()
		logf("[rec] CS2 录像看门狗已停止 did=%s（共重启 %d 次）", did, job.restarts)
	}
	return ok
}

func (j *cs2RecJob) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (j *cs2RecJob) run(ctx context.Context, s *Server, dev *xiaomi.Device) {
	backoff := 3 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if s.isPausedForLowSpace() {
			logf("[rec] 磁盘低空间暂停中，退出 CS2 看门狗 did=%s", j.did)
			return
		}
		if s.throttleSilenced() {
			logf("[rec] 处于限流静默期，暂停 CS2 录像重试 did=%s", j.did)
			if !j.sleep(ctx, maxBackoff) {
				return
			}
			continue
		}

		cfg := s.rec.GetConfig()
		if !cfg.Enabled {
			return
		}
		segSec := int(cfg.Segment.Seconds())
		if segSec <= 0 {
			segSec = 300
		}

		_, mc, release, err := s.useConn(dev)
		if err != nil {
			logf("[rec-cs2] 连接失败 did=%s: %v（%.0f 秒后重试）", j.did, err, backoff.Seconds())
			if !j.sleep(ctx, backoff) {
				return
			}
			backoff = minDur(backoff*2, maxBackoff)
			continue
		}

		startAt := time.Now()
		day := startAt.Format("2006-01-02")
		curDir := filepath.Join(cfg.Dir, sanitizeName(dev.Name), day)
		if err := os.MkdirAll(curDir, 0o755); err != nil {
			release()
			logf("[rec-cs2] 创建录像目录失败 %s: %v", curDir, err)
			if !j.sleep(ctx, backoff) {
				return
			}
			continue
		}

		// 计算到次日 00:00:02 的时长，确保跨天自动切入新日期文件夹
		nextMidnight := time.Date(startAt.Year(), startAt.Month(), startAt.Day()+1, 0, 0, 2, 0, startAt.Location())
		untilRollover := time.Until(nextMidnight)
		if untilRollover < 10*time.Second {
			untilRollover = 10 * time.Second
		}
		runCtx, runCancel := context.WithTimeout(ctx, untilRollover)

		pattern := filepath.Join(curDir, "%Y%m%d_%H%M%S.mkv")
		args := []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "mpegts", "-i", "pipe:0",
			"-c", "copy",
			"-f", "segment",
			"-segment_time", strconv.Itoa(segSec),
			"-segment_format", "matroska",
			"-segment_atclocktime", "1",
			"-reset_timestamps", "1",
			"-strftime", "1",
			pattern,
		}
		cmd := exec.CommandContext(runCtx, cfg.FFmpegPath, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 0 {
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			return nil
		}
		cmd.WaitDelay = 5 * time.Second

		pr := newBufferedPipe(16 << 20)
		cmd.Stdin = pr

		if err := cmd.Start(); err != nil {
			runCancel()
			_ = pr.Close()
			release()
			logf("[rec-cs2] 启动 ffmpeg 失败 did=%s: %v（%.0f 秒后重试）", j.did, err, backoff.Seconds())
			if !j.sleep(ctx, backoff) {
				return
			}
			backoff = minDur(backoff*2, maxBackoff)
			continue
		}

		// 关键修复：WriteTo 退出时必须 defer pr.Close()，否则 ffmpeg 永久死等 stdin 假死！
		feedDone := make(chan struct{})
		go func() {
			defer close(feedDone)
			defer func() { _ = pr.Close() }()
			defer release()
			_, _ = mc.Consumer().WriteTo(pr)
		}()

		// 如果外部取消或跨天到期，主动关闭管道让 ffmpeg 优雅封包退出
		stopWatcher := make(chan struct{})
		go func() {
			select {
			case <-runCtx.Done():
				_ = pr.Close()
				release()
			case <-stopWatcher:
			}
		}()

		_ = cmd.Wait()
		close(stopWatcher)
		runCancel()
		_ = pr.Close()
		<-feedDone

		select {
		case <-ctx.Done():
			return
		default:
		}

		ran := time.Since(startAt)
		if ran < 10*time.Second {
			backoff = minDur(backoff*2, maxBackoff)
		} else if ran >= 30*time.Second {
			backoff = 3 * time.Second
		}

		j.mu.Lock()
		j.restarts++
		n := j.restarts
		j.mu.Unlock()

		logf("[rec-cs2] 录像会话结束 did=%s（持续 %.0f 秒，第 %d 次重连，%.0f 秒后）",
			j.did, ran.Seconds(), n, backoff.Seconds())

		if !j.sleep(ctx, backoff) {
			return
		}
	}
}

// handleRecordings：GET 列表 / POST 开始录像
func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"recordings": s.rec.List(),
			"config":     s.rec.GetConfig(),
		})

	case http.MethodPost:
		var req struct {
			Did string `json:"did"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Did == "" {
			writeErr(w, 400, "需要 did")
			return
		}

		dev, err := s.ensureDevice(req.Did)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}

		if err := s.startRecording(dev); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "did": req.Did, "name": dev.Name})

	default:
		writeErr(w, 405, "方法不允许")
	}
}

// handleRecordStop：停止录像
func (s *Server) handleRecordStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	var req struct {
		Did string `json:"did"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Did == "" {
		s.stopAllRecordings()
		writeJSON(w, 200, map[string]any{"ok": true, "stopped": "all"})
		return
	}
	// 官方通道的 sidecar 与 CS2 看门狗都要停（否则留孤儿进程）
	s.stopRecordingMiot(req.Did)
	s.stopRecordingCS2(req.Did)
	s.rec.Stop(req.Did)
	writeJSON(w, 200, map[string]any{"ok": true, "did": req.Did})
}

// handleRecordFiles：录像文件列表
func (s *Server) handleRecordFiles(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	files, err := s.rec.ListFiles(name, 100)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"files": files})
}

// handleRecordCleanup：清理过期录像（支持时间范围、设备、AI保护与跨录像池统一清理）。
func (s *Server) handleRecordCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}

	var req struct {
		Days       any    `json:"days"` // 3, 7, 14, 30, "all", "0", 或数值
		KeepDays   int    `json:"keepDays"`
		Device     string `json:"device"`
		ProtectAI  bool   `json:"protectAI"`
		AllPools   *bool  `json:"allPools"`
		CleanCache bool   `json:"cleanCache"`
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		writeErr(w, http.StatusBadRequest, "清理参数格式错误，未清理任何录像")
		return
	}

	daysStr := ""
	switch v := req.Days.(type) {
	case string:
		daysStr = strings.TrimSpace(v)
	case json.Number:
		daysStr = v.String()
	case nil:
		if req.KeepDays > 0 {
			daysStr = strconv.Itoa(req.KeepDays)
		}
	}
	if !validCleanupDays(daysStr) || (req.KeepDays != 0 && daysStr != strconv.Itoa(req.KeepDays)) {
		writeErr(w, http.StatusBadRequest, "请明确指定清理时间范围")
		return
	}
	req.Device = strings.TrimSpace(req.Device)

	cleanAll, deadline := parseCleanupDeadline(daysStr, req.KeepDays)

	allPools := true
	if req.AllPools != nil {
		allPools = *req.AllPools
	}

	var roots []string
	if allPools {
		roots = s.recRoots()
	} else {
		roots = []string{s.recRoot()}
	}

	var checker *fileProtectionChecker
	if req.ProtectAI {
		checker = newFileProtectionChecker(s)
	}

	items, _, protectedAICount, _, skippedActive := s.scanCleanableRecordings(roots, req.Device, cleanAll, deadline, req.ProtectAI, checker, 15)

	var deletedCount, failed int
	var freedBytes int64
	for _, item := range items {
		if err := os.Remove(item.Path); err == nil {
			deletedCount++
			freedBytes += item.SizeBytes
			freedBytes += s.removeRecordingArtifacts(item.Path, item.Device, item.Name)
			removeEmptyParentDirs(item.Path, item.Root)
		} else if !os.IsNotExist(err) {
			failed++
		}
	}
	if deletedCount > 0 {
		saveRecMeta()
	}

	if req.CleanCache {
		for _, cDir := range s.allCacheDirs() {
			_ = filepath.Walk(cDir, func(p string, fi os.FileInfo, err error) error {
				if err != nil {
					if !os.IsNotExist(err) {
						failed++
					}
					return nil
				}
				if fi != nil && !fi.IsDir() {
					if removeErr := os.Remove(p); removeErr == nil {
						freedBytes += fi.Size()
					} else if !os.IsNotExist(removeErr) {
						failed++
					}
				}
				return nil
			})
		}
		recordCacheCleanTime(time.Now())
	}
	if skippedActive > 0 {
		logf("[storage] 清理跳过 %d 个正在录制的活跃分片", skippedActive)
	}

	logf("[storage] 手动清理执行完毕: 删除了 %d 个文件，失败 %d 个，释放 %.2f MB 空间 (保护 AI 事件 %d 个)",
		deletedCount, failed, float64(freedBytes)/(1<<20), protectedAICount)

	writeJSON(w, 200, map[string]any{
		"ok":               true,
		"deleted":          deletedCount,
		"failed":           failed,
		"freedMB":          float64(freedBytes) / (1 << 20),
		"freedGB":          float64(freedBytes) / (1 << 30),
		"protectedAICount": protectedAICount,
	})
}

var _ = time.Now

// startRecording 为一台设备开始录像。
//
// 公共逻辑：建连接 -> 取 consumer -> 起后台协程喂数据 -> 交给录像器。
func (s *Server) checkLowSpacePauseBeforeStart() error {
	if !s.isPausedForLowSpace() {
		return nil
	}
	lowMode := ""
	minFree := 0
	if s.cfg != nil {
		lowMode = config.NormalizeLowSpaceMode(s.cfg.RecordLowSpaceMode)
		minFree = s.cfg.RecordMinFreeGB
	}
	if lowMode != "stopRecording" {
		s.setPausedForLowSpace(false)
		return nil
	}
	du := record.DiskUsageOfReadOnly(s.recRoot())
	if du.Err == "" && (minFree <= 0 || du.FreeGB >= float64(minFree)) {
		s.setPausedForLowSpace(false)
		return nil
	}
	return fmt.Errorf("磁盘剩余空间 %.1fGB 低于最低阈值 %dGB，已暂停录像", du.FreeGB, minFree)
}

func (s *Server) startRecording(dev *xiaomi.Device) error {
	if err := s.checkLowSpacePauseBeforeStart(); err != nil {
		return err
	}
	// ===== 优先走官方通道（2026-10-11）=====
	//
	// 旧路径 useConn() 依赖 miss_get_vendor（被限流）-> 录像文件数一直是 0。
	// 官方通道（OAuth2 + PPCS）不受限流影响，且不经过那个端点。
	// 所以只要授权了就优先用它。
	if _, ok := miotBound(); ok {
		return s.startRecordingMiot(dev)
	}

	// 静默期内不尝试（会撞限流）
	if s.throttleSilenced() {
		return fmt.Errorf("凭据受限（限流静默期），暂无法开始录像")
	}

	if !s.rec.GetConfig().Enabled {
		return fmt.Errorf("录像功能未启用")
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &cs2RecJob{
		did:    dev.Did,
		name:   dev.Name,
		cancel: cancel,
	}

	cs2RecJobsMu.Lock()
	if old, ok := cs2RecJobs[dev.Did]; ok {
		old.stop()
	}
	cs2RecJobs[dev.Did] = job
	cs2RecJobsMu.Unlock()

	go job.run(ctx, s, dev)
	s.rec.TrackExternal(dev.Did, dev.Name, nil, cancel)
	logf("[rec] CS2 自动重连录像看门狗已启动 did=%s (%s)", dev.Did, dev.Name)
	return nil
}

// startAllRecordings 为所有在线摄像头开始录像。
//
// 为什么需要：配置里的「自动录像」开关原来只改标志位，不真的录。
// 现在开关 = 真实行为：打开就录，关闭就停。
func (s *Server) startAllRecordings() {
	if err := s.checkLowSpacePauseBeforeStart(); err != nil {
		logf("[rec] %v", err)
		return
	}
	// 官方通道（OAuth2+PPCS）不受 miss_get_vendor 传统凭据限流影响。
	// 仅在未授权官方通道且处于静默期时才跳过。
	if _, ok := miotBound(); !ok && s.throttleSilenced() {
		logf("[rec] 凭据受限（传统限流静默期且未绑定官方通道），暂不开始录像")
		return
	}

	cams := s.allCameras()
	var started, failed int

	for _, d := range cams {
		if !d.IsCamera() || !d.IsOnline {
			continue
		}
		// 已经在录就跳过
		for _, st := range s.rec.List() {
			if st.Did == d.Did && st.Running {
				started++
				goto next
			}
		}
		if err := s.startRecording(d); err != nil {
			logf("[rec] %s 开始录像失败: %v", d.Did, err)
			failed++
		} else {
			logf("[rec] %s 已开始录像", d.Name)
			started++
		}
	next:
	}

	logf("[rec] 自动录像已启动: %d 台成功, %d 台失败", started, failed)
}

// stopAllRecordings 停止所有录像（包括官方通道 watchdog 与传统录制器）。
func (s *Server) stopAllRecordings() {
	miotRecJobsMu.Lock()
	dids := make([]string, 0, len(miotRecJobs))
	for d := range miotRecJobs {
		dids = append(dids, d)
	}
	miotRecJobsMu.Unlock()
	stoppedMiot := 0
	for _, d := range dids {
		if s.stopRecordingMiot(d) {
			stoppedMiot++
		}
	}

	cs2RecJobsMu.Lock()
	cs2Dids := make([]string, 0, len(cs2RecJobs))
	for d := range cs2RecJobs {
		cs2Dids = append(cs2Dids, d)
	}
	cs2RecJobsMu.Unlock()
	for _, d := range cs2Dids {
		if s.stopRecordingCS2(d) {
			stoppedMiot++
		}
	}

	n := 0
	if s.rec != nil {
		for _, st := range s.rec.List() {
			if st.Running {
				n++
			}
		}
		s.rec.StopAll()
	}
	total := n
	if stoppedMiot > total {
		total = stoppedMiot
	}
	logf("[rec] 已停止全部录像（%d 路）", total)
}
