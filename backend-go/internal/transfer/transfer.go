// Package transfer implements upload/download scheduling with album snapshot
// freezing (R4) and the download anti-loop ledger. All destructive operations
// are forbidden: read-only source, non-overwriting download target.
package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gotohp-monitor/internal/alerts"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/gotohp"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/logs"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/store"
)

var forbiddenArgs = regexp.MustCompile(`(^|\s)(-d|--delete)(\s|$)`)

const (
	uploadBatchMinUnits  = 50
	uploadBatchMaxUnits  = 150
	defaultUploadThreads = 16
)

func uploadBatchSize(threads int) int {
	n := threads * 16
	if n < uploadBatchMinUnits {
		return uploadBatchMinUnits
	}
	if n > uploadBatchMaxUnits {
		return uploadBatchMaxUnits
	}
	return n
}

type uploadBatch struct {
	album string
	live  bool
	units []pipeline.Unit
}

// buildUploadBatches groups units by album and isolates Live Photo units into
// small low-concurrency batches so their Commits do not contend with normal photos.
func buildUploadBatches(chunk []pipeline.Unit, albumMode, album string) []uploadBatch {
	const liveBatchCap = 16
	groupMap := map[string][]pipeline.Unit{}
	groupOrder := []string{}
	const liveGroupSuffix = "\x00live"
	for _, unit := range chunk {
		key := album
		switch albumMode {
		case "all":
			key = album
		case "albums":
			if unit.Album != "" {
				key = unit.Album
			} else {
				key = album
			}
		}
		if unit.Kind == "live" {
			key += liveGroupSuffix
		}
		if _, ok := groupMap[key]; !ok {
			groupOrder = append(groupOrder, key)
		}
		groupMap[key] = append(groupMap[key], unit)
	}
	var batchQueue []uploadBatch
	for _, key := range groupOrder {
		name := key
		isLive := false
		if strings.HasSuffix(key, liveGroupSuffix) {
			name = strings.TrimSuffix(key, liveGroupSuffix)
			isLive = true
		}
		units := groupMap[key]
		if !isLive {
			batchQueue = append(batchQueue, uploadBatch{album: name, units: units})
			continue
		}
		for i := 0; i < len(units); i += liveBatchCap {
			end := i + liveBatchCap
			if end > len(units) {
				end = len(units)
			}
			batchQueue = append(batchQueue, uploadBatch{album: name, live: true, units: units[i:end]})
		}
	}
	return batchQueue
}

// retryUploadThreads steps down concurrency on retry attempts to avoid Google Photos
// HTTP 409 CommitUpload contention storms, ending at single-threaded fallback.
func retryUploadThreads(baseThreads, attempt int, hadConflict bool) int {
	if baseThreads < 1 {
		baseThreads = 1
	}
	if attempt <= 0 {
		return baseThreads
	}
	capThreads := baseThreads
	switch {
	case attempt == 1:
		if hadConflict {
			capThreads = 3
		} else {
			half := baseThreads / 2
			if half < 4 {
				half = 4
			}
			capThreads = half
		}
	case attempt == 2:
		capThreads = 2
	default:
		capThreads = 1
	}
	if capThreads > baseThreads {
		capThreads = baseThreads
	}
	if capThreads < 1 {
		return 1
	}
	return capThreads
}

func retryUploadBackoff(attempt int, hadConflict bool) time.Duration {
	if attempt <= 0 {
		return 0
	}
	if hadConflict {
		switch attempt {
		case 1:
			return 3 * time.Second
		case 2:
			return 6 * time.Second
		default:
			return 10 * time.Second
		}
	}
	backoff := time.Duration(1<<uint(attempt-1)) * time.Second
	if backoff > 8*time.Second {
		backoff = 8 * time.Second
	}
	return backoff
}

// retryUploadWait applies exponential backoff with ±20% jitter so multiple
// workers retrying after a 409 conflict do not synchronize and collide again.
func retryUploadWait(attempt int, hadConflict bool) time.Duration {
	base := retryUploadBackoff(attempt, hadConflict)
	if base <= 0 {
		return 0
	}
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(base) * factor)
}

// adaptiveUploadThreads implements AIMD-style in-run concurrency: halve on
// conflict/rate-limit and recover +1 per clean batch back toward the configured cap.
func adaptiveUploadThreads(current, configured int, hadConflict bool) int {
	if configured < 1 {
		configured = 1
	}
	if current <= 0 || current > configured {
		current = configured
	}
	if hadConflict {
		current /= 2
		if current < 1 {
			return 1
		}
		return current
	}
	if current < configured {
		current++
	}
	return current
}

// batchUploadThreads chooses concurrency for one batch attempt. Live Photo units
// are isolated to at most 2 threads and drop to 1 on conflict retry so Google's
// per-account CommitUpload lock is never contended across many workers.
func batchUploadThreads(configured, adaptive, attempt int, hadConflict, isLive bool) int {
	if configured < 1 {
		configured = 1
	}
	if adaptive <= 0 || adaptive > configured {
		adaptive = configured
	}
	if attempt <= 0 {
		if isLive && adaptive > 2 {
			return 2
		}
		return adaptive
	}
	if isLive && hadConflict {
		return 1
	}
	t := retryUploadThreads(adaptive, attempt, hadConflict)
	if isLive && t > 2 {
		t = 2
	}
	if t < 1 {
		return 1
	}
	return t
}

type State string

const (
	Idle     State = "idle"
	Running  State = "running"
	Paused   State = "paused"
	Stopping State = "stopping"
)

// Uploader schedules gotohp-cli in batches. Album settings are snapshotted at start (R4).
type Uploader struct {
	env              config.Env
	writer           *sql.DB
	reader           *sql.DB
	hub              *hub.Hub
	key              []byte
	store            *store.Store
	log              *logs.Logger
	alerts           *alerts.Alerts
	onChange         func()
	reconcileCloudMu sync.Mutex
	reconcileCloud   func(ctx context.Context) error
	limiter          *RateLimiter

	mu             sync.Mutex
	state          State
	phase          string
	runID          int64
	mode           string
	cancel         context.CancelFunc
	batchCancel    context.CancelFunc
	batchPaused    bool
	threads        int
	proxy          string
	live           bool
	pausedByWindow bool
	stopReason     string
	startedAt      time.Time
	pausedAt       time.Time
	pausedTotal    time.Duration
	windowPausedAt time.Time
	speedWin       *speedMeter
	bytesTotal     int64
	bytesDone      int64
	processed      int64
	succeeded      int64
	skipped        int64
	failed         int64
	total          int64
	limit          int
	queue          []pipeline.Unit
	enqueued       map[int64]bool
	slots          []inflightSlot
	pathSlot       map[string]int
}

type inflightSlot struct {
	path        string
	name        string
	status      string
	progress    float64
	hasProgress bool
	bytesDone   int64
	updatedAt   time.Time
	active      bool
}

func serializeSlots(slots []inflightSlot, keepEmpty bool) []map[string]any {
	if len(slots) == 0 {
		return []map[string]any{}
	}
	if !keepEmpty {
		anyActive := false
		for _, sl := range slots {
			if sl.active {
				anyActive = true
				break
			}
		}
		if !anyActive {
			return []map[string]any{}
		}
	}
	out := make([]map[string]any, len(slots))
	for i, sl := range slots {
		if sl.active {
			item := map[string]any{
				"slot":   i,
				"name":   sl.name,
				"status": sl.status,
			}
			if sl.hasProgress {
				item["progress"] = sl.progress
			}
			out[i] = item
		} else {
			out[i] = map[string]any{
				"slot":  i,
				"empty": true,
			}
		}
	}
	return out
}

func NewUploader(env config.Env, writer, reader *sql.DB, h *hub.Hub, key []byte) *Uploader {
	return &Uploader{
		env: env, writer: writer, reader: reader, hub: h, key: key,
		limiter: NewRateLimiter(0),
		state:   Idle, threads: defaultUploadThreads, live: true, pathSlot: map[string]int{},
	}
}

func (u *Uploader) SetStore(s *store.Store)    { u.store = s }
func (u *Uploader) SetLogger(l *logs.Logger)   { u.log = l }
func (u *Uploader) SetAlerts(a *alerts.Alerts) { u.alerts = a }
func (u *Uploader) SetOnChange(fn func())      { u.onChange = fn }
func (u *Uploader) SetCloudReconciler(fn func(ctx context.Context) error) {
	u.reconcileCloudMu.Lock()
	u.reconcileCloud = fn
	u.reconcileCloudMu.Unlock()
}
func (u *Uploader) SetSpeedLimitMB(mb int) { u.limiter.SetRateMB(mb) }
func (u *Uploader) SpeedLimitMB() int      { return int(u.limiter.RateBytesPerSec() >> 20) }

func (u *Uploader) notifyChange() {
	if u.onChange != nil {
		u.onChange()
	}
}

func (u *Uploader) State() State {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.state
}

func (u *Uploader) IsActive() bool {
	switch u.State() {
	case Running, Paused, Stopping:
		return true
	}
	return false
}

// StartOptions carries the frozen settings for one upload batch.
type StartOptions struct {
	Mode      string // simulate | real
	Limit     int
	AlbumMode string
	Album     string
	Proxy     string
	Threads   int
	Live      bool
	Window    string
	Units     []pipeline.Unit
}

// Start freezes album_mode/album into every queue unit (R4) and runs gotohp-cli.
func (u *Uploader) Start(ctx context.Context, opts StartOptions) error {
	u.mu.Lock()
	if u.state != Idle {
		u.mu.Unlock()
		return errors.New("已有上传任务在进行")
	}
	if opts.Mode == "" {
		opts.Mode = "simulate"
	}
	if opts.Mode == "real" {
		if reason := u.env.RealUploadBlock(); reason != "" {
			u.mu.Unlock()
			return fmt.Errorf("真实上传被环境变量禁用：%s", reason)
		}
		if forbiddenArgs.MatchString(strings.Join(u.env.GotohpCommand, " ")) {
			u.mu.Unlock()
			return errors.New("gotohp 命令包含禁止的删除参数")
		}
	}
	_ = ctx
	units := make([]pipeline.Unit, len(opts.Units))
	copy(units, opts.Units)
	if opts.Limit > 0 && opts.Limit < len(units) {
		units = units[:opts.Limit]
	}
	var bytesTotal int64
	enqueued := make(map[int64]bool, len(units))
	for _, unit := range units {
		bytesTotal += unit.Size
		for _, id := range unit.AssetIDs {
			enqueued[id] = true
		}
	}
	threads := opts.Threads
	if threads <= 0 {
		threads = defaultUploadThreads
	}
	runID := u.createRunRecord(opts, units, bytesTotal, threads)
	runCtx, cancel := context.WithCancel(context.Background())
	u.cancel = cancel
	u.state = Running
	u.phase = "uploading"
	u.runID = runID
	u.mode = opts.Mode
	u.threads = threads
	u.proxy = opts.Proxy
	u.live = opts.Live
	u.pausedByWindow = false
	u.stopReason = ""
	u.startedAt = time.Now()
	u.pausedAt = time.Time{}
	u.windowPausedAt = time.Time{}
	u.pausedTotal = 0
	u.speedWin = newSpeedMeter(10 * time.Second)
	u.bytesTotal = bytesTotal
	u.bytesDone = 0
	u.processed = 0
	u.succeeded = 0
	u.skipped = 0
	u.failed = 0
	u.total = int64(len(units))
	u.limit = opts.Limit
	u.queue = units
	u.enqueued = enqueued
	u.slots = make([]inflightSlot, threads)
	u.pathSlot = map[string]int{}
	u.mu.Unlock()

	if u.log != nil {
		u.log.WithKey(context.Background(), logs.Info, "upload",
			fmt.Sprintf("开始上传任务 #%d（%s，%d 项）", runID, opts.Mode, len(units)), "", runID)
	}
	go u.run(runCtx, runID, opts)
	return nil
}

// AppendUnits dynamically appends newly discovered upload units to an active
// (Running or Paused) upload task without interrupting the current batch.
func (u *Uploader) AppendUnits(candidates []pipeline.Unit) int {
	if len(candidates) == 0 {
		return 0
	}
	u.mu.Lock()
	if (u.state != Running && u.state != Paused) || u.limit > 0 {
		u.mu.Unlock()
		return 0
	}
	if u.enqueued == nil {
		u.enqueued = map[int64]bool{}
	}
	var added []pipeline.Unit
	var addedBytes int64
	for _, unit := range candidates {
		if len(unit.AssetIDs) == 0 {
			continue
		}
		dup := false
		for _, id := range unit.AssetIDs {
			if u.enqueued[id] {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		for _, id := range unit.AssetIDs {
			u.enqueued[id] = true
		}
		added = append(added, unit)
		addedBytes += unit.Size
	}
	if len(added) == 0 {
		u.mu.Unlock()
		return 0
	}
	u.queue = append(u.queue, added...)
	u.total += int64(len(added))
	u.bytesTotal += addedBytes
	runID := u.runID
	done := u.processed
	total := u.total
	bd := u.bytesDone
	bt := u.bytesTotal
	startedStr := u.startedAt.UTC().Format(time.RFC3339)
	elapsed := time.Since(u.startedAt).Seconds()
	phase := u.phase
	u.mu.Unlock()

	nowStr := time.Now().UTC().Format(time.RFC3339)
	if runID > 0 && u.writer != nil {
		if tx, err := u.writer.Begin(); err == nil {
			if stmt, perr := tx.Prepare("INSERT INTO run_items (run_id, kind, paths, asset_ids, size, status, updated_at, album) VALUES (?,?,?,?,?,?,?,?)"); perr == nil {
				for _, unit := range added {
					pathsJSON, _ := json.Marshal(unit.Rels)
					idsJSON, _ := json.Marshal(unit.AssetIDs)
					_, _ = stmt.Exec(runID, unit.Kind, string(pathsJSON), string(idsJSON), unit.Size, "queued", nowStr, unit.Album)
				}
				_ = stmt.Close()
			}
			_, _ = tx.Exec("UPDATE runs SET total=?, bytes_total=?, updated_at=? WHERE id=?", total, bt, nowStr, runID)
			_ = tx.Commit()
		}
	}

	rate, eta := speedAndETA(elapsed, bd, bt, done, total)
	if phase == "" {
		phase = "uploading"
	}
	u.hub.SetProgress(hub.Progress{
		Kind: "upload", Phase: phase, Running: true, Done: done, Total: total,
		BytesDone: bd, BytesTotal: bt, Rate: rate, SpeedBPS: rate, ETASec: eta,
		StartedAt: startedStr, Cancelable: true,
	})
	if u.log != nil {
		u.log.WithKey(context.Background(), logs.Info, "upload",
			fmt.Sprintf("动态追加 %d 项新照片到当前上传任务 #%d（总计 %d 项）", len(added), runID, total), "", runID)
	}
	u.notifyChange()
	return len(added)
}

func (u *Uploader) createRunRecord(opts StartOptions, units []pipeline.Unit, bytesTotal int64, threads int) int64 {
	if u.writer == nil {
		return 0
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	liveInt := 0
	if opts.Live {
		liveInt = 1
	}
	res, err := u.writer.Exec(
		"INSERT INTO runs (mode, status, threads, album, live, total, bytes_total, started_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
		opts.Mode, "running", threads, opts.Album, liveInt, len(units), bytesTotal, nowStr, nowStr,
	)
	if err != nil {
		return 0
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0
	}
	tx, err := u.writer.Begin()
	if err == nil {
		stmt, perr := tx.Prepare("INSERT INTO run_items (run_id, kind, paths, asset_ids, size, status, updated_at, album) VALUES (?,?,?,?,?,?,?,?)")
		if perr == nil {
			for _, unit := range units {
				pathsJSON, _ := json.Marshal(unit.Rels)
				idsJSON, _ := json.Marshal(unit.AssetIDs)
				_, _ = stmt.Exec(id, unit.Kind, string(pathsJSON), string(idsJSON), unit.Size, "queued", nowStr, unit.Album)
			}
			_ = stmt.Close()
		}
		_ = tx.Commit()
	}
	return id
}

func (u *Uploader) run(ctx context.Context, runID int64, opts StartOptions) {
	defer func() {
		u.mu.Lock()
		stopped := u.state == Stopping || ctx.Err() != nil
		reason := u.stopReason
		proc, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
		totalCnt := u.total
		threads := u.threads
		started := u.startedAt
		u.state = Idle
		u.phase = ""
		u.cancel = nil
		u.batchCancel = nil
		u.batchPaused = false
		u.pausedByWindow = false
		u.limit = 0
		u.queue = nil
		u.enqueued = nil
		u.slots = nil
		u.pathSlot = map[string]int{}
		u.pausedAt = time.Time{}
		u.windowPausedAt = time.Time{}
		u.pausedTotal = 0
		if u.speedWin != nil {
			u.speedWin.Reset()
		}
		u.mu.Unlock()
		u.finishRunRecord(runID, opts, stopped, reason, proc, suc, skp, fai, totalCnt, bd, threads, started)
		u.notifyChange()
	}()

	u.mu.Lock()
	total, bytesTotal := u.total, u.bytesTotal
	startedStr := u.startedAt.UTC().Format(time.RFC3339)
	u.mu.Unlock()
	u.hub.SetProgress(hub.Progress{
		Kind: "upload", Phase: "uploading", Running: true, Total: total, BytesTotal: bytesTotal, StartedAt: startedStr, Cancelable: true,
	})

	var credential *gotohp.TempCredential
	if opts.Mode == "real" {
		cred, err := gotohp.NewTempCredential(u.env, u.key)
		if err != nil {
			u.mu.Lock()
			u.stopReason = err.Error()
			u.mu.Unlock()
			u.hub.SetProgress(hub.Progress{Kind: "upload", Phase: "error", Running: false, StartedAt: startedStr, Error: err.Error()})
			return
		}
		credential = cred
		defer credential.Close()
	}

	if opts.Mode != "real" {
		for idx := 0; ; idx++ {
			u.mu.Lock()
			if idx >= len(u.queue) {
				u.mu.Unlock()
				break
			}
			unit := u.queue[idx]
			u.mu.Unlock()

			if !u.waitWindowAndPause(ctx, opts.Window) || ctx.Err() != nil {
				break
			}
			if u.env.SimulateDelay > 0 {
				select {
				case <-ctx.Done():
					break
				case <-time.After(time.Duration(u.env.SimulateDelay * float64(time.Second))):
				}
			}
			u.mu.Lock()
			u.processed++
			u.succeeded++
			u.bytesDone += unit.Size
			done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
			total, bytesTotal = u.total, u.bytesTotal
			elapsed := time.Since(u.startedAt).Seconds()
			u.mu.Unlock()
			u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
			rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
			u.hub.SetProgress(hub.Progress{
				Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
				BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
				StartedAt: startedStr, Cancelable: true,
			})
		}
		u.mu.Lock()
		done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
		total, bytesTotal = u.total, u.bytesTotal
		u.mu.Unlock()
		u.syncRunProgress(runID, done, suc, skp, fai, bd)
		u.hub.SetProgress(hub.Progress{
			Kind: "upload", Phase: "done", Running: false, Done: done, Total: total,
			BytesDone: bd, BytesTotal: bytesTotal, StartedAt: startedStr, FinishedAt: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}

	// Real mode: start local throttling proxy so upload_speed_limit_mb takes effect immediately (even if changed mid-run)
	// and real-time wire upload speed is measured accurately without skipped-file inflation.
	uploadProxy := u.proxy
	if tp, tpErr := startThrottleProxy(u.proxy, u.limiter); tpErr == nil {
		u.mu.Lock()
		tp.SetMeter(u.speedWin)
		u.mu.Unlock()
		defer tp.Close()
		uploadProxy = tp.URL()
	} else if u.log != nil {
		u.log.WithKey(context.Background(), logs.Warn, "upload",
			"本地限速代理启动失败，已回退直连/直传代理："+tpErr.Error(), "", runID)
	}

	// Real mode: pull batches sized by thread count from the live queue so AppendUnits items are picked up seamlessly.
	adaptiveThreads := u.threads
	batchSize := uploadBatchSize(adaptiveThreads)
	for start := 0; ; {
		if !u.waitWindowAndPause(ctx, opts.Window) || ctx.Err() != nil {
			break
		}
		u.mu.Lock()
		if start >= len(u.queue) {
			u.mu.Unlock()
			break
		}
		end := start + batchSize
		if end > len(u.queue) {
			end = len(u.queue)
		}
		chunk := make([]pipeline.Unit, end-start)
		copy(chunk, u.queue[start:end])
		u.mu.Unlock()
		start = end

		batchQueue := buildUploadBatches(chunk, opts.AlbumMode, opts.Album)

		for _, ub := range batchQueue {
			if !u.waitWindowAndPause(ctx, opts.Window) || ctx.Err() != nil {
				break
			}
			album := ub.album
			batch := ub.units
			pendingBatch := make([]pipeline.Unit, 0, len(batch))
			for _, unit := range batch {
				foundAny := false
				nonEmpty := false
				for _, rel := range unit.Rels {
					full := filepath.Join(u.env.LibraryRoot, filepath.FromSlash(rel))
					if info, err := os.Stat(full); err == nil {
						foundAny = true
						if info.Size() > 0 {
							nonEmpty = true
						}
					}
				}
				if !foundAny {
					u.markUnit(runID, unit, "failed", "", "本地文件不存在", "missing")
					u.mu.Lock()
					u.processed++
					u.failed++
					done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
					total, bytesTotal := u.total, u.bytesTotal
					elapsed := time.Since(u.startedAt).Seconds()
					u.mu.Unlock()
					u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
					rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
					u.hub.SetProgress(hub.Progress{
						Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
						BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
						StartedAt: startedStr, Cancelable: true,
					})
					continue
				}
				if !nonEmpty {
					const emptyMsg = "空文件（0 B），已自动跳过"
					if u.log != nil {
						u.log.WithKey(context.Background(), logs.Warn, "upload",
							fmt.Sprintf("检测到空文件，已自动归类到「已跳过」：%s", strings.Join(unit.Rels, ", ")), "", runID)
					}
					u.markUnit(runID, unit, "skipped", "", emptyMsg, "rejected")
					u.mu.Lock()
					u.processed++
					u.skipped++
					done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
					total, bytesTotal := u.total, u.bytesTotal
					elapsed := time.Since(u.startedAt).Seconds()
					u.mu.Unlock()
					u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
					rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
					u.hub.SetProgress(hub.Progress{
						Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
						BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
						StartedAt: startedStr, Cancelable: true,
					})
					continue
				}
				pendingBatch = append(pendingBatch, unit)
			}

			maxRetries := u.env.TransferMaxRetries
			if maxRetries < 0 {
				maxRetries = 0
			}
			authErr := false
			hadConflict := false
			rejectedOnce := map[int64]bool{}
			for attempt := 0; attempt <= maxRetries && len(pendingBatch) > 0; attempt++ {
				if attempt > 0 {
					backoff := retryUploadWait(attempt, hadConflict)
					select {
					case <-ctx.Done():
					case <-time.After(backoff):
					}
				}
				if !u.waitWindowAndPause(ctx, opts.Window) || ctx.Err() != nil {
					break
				}
				attemptThreads := batchUploadThreads(u.threads, adaptiveThreads, attempt, hadConflict, ub.live)
				if attempt > 0 && u.log != nil {
					u.log.WithKey(context.Background(), logs.Info, "upload",
						fmt.Sprintf("本批 %d 项开始第 %d/%d 次重试（并发 %d 线程）", len(pendingBatch), attempt, maxRetries, attemptThreads), "", runID)
				}
				files := make([]string, 0, len(pendingBatch)*2)
				byPath := map[string]pipeline.Unit{}
				completedUnit := map[int64]bool{}
				for _, unit := range pendingBatch {
					for _, rel := range unit.Rels {
						full := filepath.Join(u.env.LibraryRoot, filepath.FromSlash(rel))
						if _, err := os.Stat(full); err != nil {
							continue
						}
						files = append(files, full)
						byPath[full] = unit
					}
				}
				if len(files) == 0 {
					break
				}
				command, err := gotohp.UploadCommand(u.env, files, attemptThreads, uploadProxy, album, u.live, credential.Path)
				if err != nil {
					u.mu.Lock()
					u.stopReason = err.Error()
					u.mu.Unlock()
					u.hub.SetProgress(hub.Progress{Kind: "upload", Phase: "error", Running: false, StartedAt: startedStr, Error: err.Error()})
					return
				}

				slotKeyFor := func(p string) string {
					if unit, exists := byPath[p]; exists && len(unit.AssetIDs) > 0 {
						return fmt.Sprintf("unit:%d", unit.AssetIDs[0])
					}
					return p
				}

				var retryUnits []pipeline.Unit
				var conflictUnits []pipeline.Unit
				retrySeen := map[int64]bool{}
				conflictSeen := map[int64]bool{}
				batchHadConflict := false
				batchCtx, batchCancel := context.WithCancel(ctx)
				u.mu.Lock()
				if u.state != Running {
					u.mu.Unlock()
					batchCancel()
					if u.State() == Paused && ctx.Err() == nil {
						attempt--
						continue
					}
					break
				}
				u.batchPaused = false
				u.batchCancel = batchCancel
				u.mu.Unlock()
				runErr := gotohp.RunUpload(batchCtx, u.env, command, func(ev gotohp.Event) {
					switch ev.Type {
					case "progress":
						paths := gotohp.EventPaths(ev.Data)
						if len(paths) > 0 {
							p := paths[0]
							slotKey := slotKeyFor(p)
							if unit, exists := byPath[p]; exists && len(unit.AssetIDs) > 0 {
								keyID := unit.AssetIDs[0]
								if completedUnit[keyID] || retrySeen[keyID] {
									u.clearProgressSlots(slotKey, paths)
									return
								}
							}
							bt, _ := ev.Data["BytesTotal"].(float64)
							bd, _ := ev.Data["BytesUploaded"].(float64)
							stStr, _ := ev.Data["Status"].(string)
							label, terminal := gotohp.NormalizeProgressStatus(stStr)
							if terminal {
								u.clearProgressSlots(slotKey, paths)
								return
							}
							hasProgress := bt > 0
							pct := 0.0
							if hasProgress {
								pct = bd / bt * 100
								if pct < 0 {
									pct = 0
								} else if pct > 100 {
									pct = 100
								}
							}
							wid, okWid := gotohp.EventWorkerID(ev.Data)
							if !okWid {
								wid = -1
							}
							u.setProgressSlotWithWorker(wid, slotKey, p, filepath.Base(p), label, pct, hasProgress, int64(bd))
						}
					case "result":
						paths := gotohp.EventPaths(ev.Data)
						slotKey := ""
						var matched pipeline.Unit
						var ok bool
						for _, p := range paths {
							if unit, exists := byPath[p]; exists {
								matched = unit
								ok = true
								if len(unit.AssetIDs) > 0 {
									slotKey = fmt.Sprintf("unit:%d", unit.AssetIDs[0])
								}
								break
							}
						}
						clearPaths := append([]string{}, paths...)
						if ok {
							for _, rel := range matched.Rels {
								clearPaths = append(clearPaths, filepath.Join(u.env.LibraryRoot, filepath.FromSlash(rel)))
							}
						}
						u.clearProgressSlots(slotKey, clearPaths)
						if !ok || len(matched.AssetIDs) == 0 {
							return
						}
						keyID := matched.AssetIDs[0]
						if completedUnit[keyID] {
							return
						}
						status := gotohp.ResultStatus(ev.Data)
						if status == "failed" && batchCtx.Err() != nil {
							return
						}
						completedUnit[keyID] = true
						errMsg, _ := ev.Data["error"].(string)
						if errMsg == "" {
							errMsg, _ = ev.Data["skipReason"].(string)
						}
						mediaKey, _ := ev.Data["mediaKey"].(string)
						if status == "unknown" {
							status = "failed"
						}
						errCls := gotohp.ErrorClass(errMsg)
						if errCls == "auth" {
							authErr = true
						}
						if errCls == "conflict" || errCls == "rate_limited" {
							batchHadConflict = true
						}
						if status == "failed" && errCls == "conflict" && !conflictSeen[keyID] {
							conflictSeen[keyID] = true
							conflictUnits = append(conflictUnits, matched)
						}
						if status == "failed" && errCls == "rejected" {
							if !rejectedOnce[keyID] && attempt < maxRetries && ctx.Err() == nil {
								rejectedOnce[keyID] = true
								if u.log != nil {
									u.log.WithKey(context.Background(), logs.Warn, "upload",
										fmt.Sprintf("Google 拒收，重试 1 次确认是否为文件损坏：%s（%s）", strings.Join(matched.Rels, ", "), truncateErr(errMsg)), "", runID)
								}
								if !retrySeen[keyID] {
									retrySeen[keyID] = true
									retryUnits = append(retryUnits, matched)
								}
								return
							}
							status = "skipped"
							errMsg = diagnoseRejectedUnit(u.env.LibraryRoot, matched.Rels)
							if u.log != nil {
								u.log.WithKey(context.Background(), logs.Warn, "upload",
									fmt.Sprintf("文件被 Google 拒收，已自动归类到「已跳过」：%s — %s", strings.Join(matched.Rels, ", "), errMsg), "", runID)
							}
						}
						if status == "failed" && errCls != "auth" && attempt < maxRetries && ctx.Err() == nil {
							if u.log != nil {
								u.log.WithKey(context.Background(), logs.Warn, "upload",
									fmt.Sprintf("上传失败，准备第 %d/%d 次重试：%s（%s）", attempt+1, maxRetries, strings.Join(matched.Rels, ", "), truncateErr(errMsg)), "", runID)
							}
							if !retrySeen[keyID] {
								retrySeen[keyID] = true
								retryUnits = append(retryUnits, matched)
							}
							return
						}
						if status == "failed" && u.log != nil {
							u.log.WithKey(context.Background(), logs.Error, "upload",
								fmt.Sprintf("上传失败：%s — %s", strings.Join(matched.Rels, ", "), truncateErr(errMsg)), "", runID)
						}
						u.markUnit(runID, matched, status, mediaKey, errMsg, errCls)
						u.mu.Lock()
						u.processed++
						switch status {
						case "uploaded":
							u.succeeded++
							u.bytesDone += matched.Size
						case "remote_duplicate", "skipped":
							u.skipped++
							u.bytesDone += matched.Size
						default:
							u.failed++
						}
						done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
						total, bytesTotal := u.total, u.bytesTotal
						elapsed := time.Since(u.startedAt).Seconds()
						u.mu.Unlock()
						u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
						rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
						u.hub.SetProgress(hub.Progress{
							Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
							BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
							StartedAt: startedStr, Cancelable: true,
						})
					case "warning":
						if u.log != nil {
							if msg, _ := ev.Data["message"].(string); msg != "" {
								u.log.Warn(context.Background(), "gotohp", truncateErr(msg))
							}
						}
					}
				})
				u.mu.Lock()
				u.batchCancel = nil
				wasPaused := u.batchPaused
				u.batchPaused = false
				u.mu.Unlock()
				batchCancel()
				u.resetAllProgressSlots()
				if ctx.Err() == nil && (wasPaused || u.State() == Paused) {
					remaining := make([]pipeline.Unit, 0, len(pendingBatch))
					for _, unit := range pendingBatch {
						if len(unit.AssetIDs) > 0 && (!completedUnit[unit.AssetIDs[0]] || retrySeen[unit.AssetIDs[0]]) {
							remaining = append(remaining, unit)
						}
					}
					pendingBatch = remaining
					attempt--
					continue
				}

				// Any unit in pendingBatch without a result event inherits runErr failure.
				for _, unit := range pendingBatch {
					if len(unit.AssetIDs) == 0 || completedUnit[unit.AssetIDs[0]] {
						continue
					}
					if ctx.Err() != nil {
						break
					}
					msg := "gotohp 未返回文件结果"
					if runErr != nil {
						msg = runErr.Error()
					}
					errCls := gotohp.ErrorClass(msg)
					if errCls == "auth" {
						authErr = true
					}
					if errCls == "conflict" || errCls == "rate_limited" {
						batchHadConflict = true
					}
					keyID := unit.AssetIDs[0]
					if errCls == "conflict" && !conflictSeen[keyID] {
						conflictSeen[keyID] = true
						conflictUnits = append(conflictUnits, unit)
					}
					if errCls != "auth" && attempt < maxRetries {
						if u.log != nil {
							u.log.WithKey(context.Background(), logs.Warn, "upload",
								fmt.Sprintf("上传失败，准备第 %d/%d 次重试：%s（%s）", attempt+1, maxRetries, strings.Join(unit.Rels, ", "), truncateErr(msg)), "", runID)
						}
						if !retrySeen[keyID] {
							retrySeen[keyID] = true
							retryUnits = append(retryUnits, unit)
						}
						continue
					}
					if u.log != nil {
						u.log.WithKey(context.Background(), logs.Error, "upload",
							fmt.Sprintf("上传失败：%s — %s", strings.Join(unit.Rels, ", "), truncateErr(msg)), "", runID)
					}
					u.markUnit(runID, unit, "failed", "", msg, errCls)
					u.mu.Lock()
					u.processed++
					u.failed++
					done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
					total, bytesTotal := u.total, u.bytesTotal
					elapsed := time.Since(u.startedAt).Seconds()
					u.mu.Unlock()
					u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
					rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
					u.hub.SetProgress(hub.Progress{
						Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
						BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
						StartedAt: startedStr, Cancelable: true,
					})
				}

				u.reconcileCloudMu.Lock()
				reconcileCloud := u.reconcileCloud
				u.reconcileCloudMu.Unlock()
				if len(retryUnits) > 0 && len(conflictUnits) > 0 && reconcileCloud != nil && attempt < maxRetries && ctx.Err() == nil {
					vctx, vcancel := context.WithTimeout(ctx, 6*time.Minute)
					verr := reconcileCloud(vctx)
					vcancel()
					if verr != nil {
						if u.log != nil {
							u.log.WithKey(context.Background(), logs.Warn, "upload",
								"409 冲突后云端核对失败，稍后直接重试："+truncateErr(verr.Error()), "", runID)
						}
					} else {
						resolved := u.verifyConflictUnits(ctx, runID, conflictUnits, startedStr, completedUnit)
						if len(resolved) > 0 {
							kept := make([]pipeline.Unit, 0, len(retryUnits))
							for _, unit := range retryUnits {
								done := false
								for _, id := range unit.AssetIDs {
									if resolved[id] {
										done = true
										break
									}
								}
								if done {
									continue
								}
								kept = append(kept, unit)
							}
							retryUnits = kept
						}
					}
				}
				if len(retryUnits) > 0 && batchHadConflict {
					adaptiveThreads = adaptiveUploadThreads(adaptiveThreads, u.threads, true)
				} else {
					adaptiveThreads = adaptiveUploadThreads(adaptiveThreads, u.threads, false)
				}
				if authErr || ctx.Err() != nil || len(retryUnits) == 0 {
					break
				}
				hadConflict = batchHadConflict
				pendingBatch = retryUnits
			}
			batchSize = uploadBatchSize(adaptiveThreads)

			u.mu.Lock()
			done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
			u.mu.Unlock()
			u.syncRunProgress(runID, done, suc, skp, fai, bd)

			if authErr {
				if u.alerts != nil {
					u.alerts.EmitMessage(context.Background(), alerts.Message{
						Level:    "critical",
						Tone:     "red",
						Subject:  "Google 账号认证失效，上传已中止",
						Pill:     "需立即处理",
						Title:    "Google 账号认证失效",
						Subtitle: fmt.Sprintf("当前 Google 登录凭据已过期或被撤销，为避免持续报错，上传任务 #%d 已自动中止。", runID),
						Stats: []alerts.Stat{
							{Label: "任务状态", Value: "已中止", Color: "red"},
							{Label: "本次已传", Value: fmt.Sprintf("%d 项", suc)},
						},
						Details: []alerts.Detail{
							{Label: "受影响任务", Value: fmt.Sprintf("上传 #%d", runID)},
							{Label: "错误类型", Value: "auth · 登录凭据无效或已过期"},
							{Label: "安全保护", Value: "本地图库文件未被修改，任务进度已保存"},
						},
						Callout: &alerts.Callout{
							Title: "恢复步骤（约 1 分钟完成）",
							Items: []string{
								"1. 打开控制台进入「设置 › Google 账号」，点击当前账号右侧的「退出」",
								"2. 重新点击「登录新账号」，按指引复制最新 oauth_token 粘贴登录",
								"3. 登录成功后返回上传页点「开始上传」，系统会从断点继续传输剩余照片",
							},
						},
					}, "auth-failed", time.Hour)
				}
				u.mu.Lock()
				u.stopReason = "Google 账号认证失败，请重新登录"
				u.mu.Unlock()
				_ = u.Stop()
				break
			}
		}
	}

	u.mu.Lock()
	done, total, bd, bt := u.processed, u.total, u.bytesDone, u.bytesTotal
	u.mu.Unlock()
	u.hub.SetProgress(hub.Progress{
		Kind: "upload", Phase: "done", Running: false, Done: done, Total: total,
		BytesDone: bd, BytesTotal: bt, StartedAt: startedStr, FinishedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func (u *Uploader) waitWindowAndPause(ctx context.Context, window string) bool {
	if !u.waitIfPaused(ctx) {
		return false
	}
	if !inWindow(window, time.Now()) {
		u.mu.Lock()
		u.pausedByWindow = true
		u.windowPausedAt = time.Now()
		u.mu.Unlock()
		for !inWindow(window, time.Now()) {
			if ctx.Err() != nil {
				return false
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(15 * time.Second):
			}
			if !u.waitIfPaused(ctx) {
				return false
			}
		}
		u.mu.Lock()
		if !u.windowPausedAt.IsZero() {
			u.pausedTotal += time.Since(u.windowPausedAt)
			u.windowPausedAt = time.Time{}
		}
		u.pausedByWindow = false
		u.mu.Unlock()
	}
	return true
}

func (u *Uploader) waitIfPaused(ctx context.Context) bool {
	for {
		u.mu.Lock()
		state := u.state
		u.mu.Unlock()
		if state != Paused {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (u *Uploader) markUnit(runID int64, unit pipeline.Unit, status, mediaKey, errMsg, errCls string) {
	stamp := time.Now().UTC().Format(time.RFC3339)
	for _, id := range unit.PendingIDs {
		switch status {
		case "uploaded", "remote_duplicate":
			_, _ = u.writer.Exec(
				"UPDATE assets SET status=?, reason='done', media_key=COALESCE(NULLIF(?,''), media_key), last_error=NULL, attempts=attempts+1, uploaded_at=?, updated_at=? WHERE id=?",
				status, mediaKey, stamp, stamp, id)
		case "skipped":
			_, _ = u.writer.Exec(
				"UPDATE assets SET status='skipped', reason=COALESCE(NULLIF(?,''), reason), last_error=?, updated_at=? WHERE id=?",
				errCls, truncateErr(errMsg), stamp, id)
		default:
			_, _ = u.writer.Exec(
				"UPDATE assets SET status='failed', last_error=?, attempts=attempts+1, updated_at=? WHERE id=?",
				truncateErr(errMsg), stamp, id)
		}
	}
	if runID > 0 && u.writer != nil && len(unit.Rels) > 0 {
		pathsJSON, _ := json.Marshal(unit.Rels)
		_, _ = u.writer.Exec(
			"UPDATE run_items SET status=?, attempts=attempts+1, media_key=NULLIF(?,''), error=NULLIF(?,''), error_class=NULLIF(?,''), updated_at=? WHERE run_id=? AND paths=?",
			status, mediaKey, truncateErr(errMsg), errCls, stamp, runID, string(pathsJSON))
	}
}

func (u *Uploader) verifyConflictUnits(ctx context.Context, runID int64, conflicts []pipeline.Unit, startedStr string, completedUnit map[int64]bool) map[int64]bool {
	resolved := map[int64]bool{}
	if len(conflicts) == 0 || u.reader == nil {
		return resolved
	}
	for _, unit := range conflicts {
		ids := unit.PendingIDs
		if len(ids) == 0 {
			ids = unit.AssetIDs
		}
		if len(ids) == 0 {
			continue
		}
		keyID := unit.AssetIDs[0]
		if keyID == 0 {
			keyID = ids[0]
		}
		if completedUnit[keyID] || resolved[keyID] {
			continue
		}
		allDone := true
		mediaKey := ""
		for _, id := range ids {
			var st, mk, sha1 string
			if err := u.reader.QueryRowContext(ctx, "SELECT status, COALESCE(media_key,''), COALESCE(sha1,'') FROM assets WHERE id=?", id).Scan(&st, &mk, &sha1); err != nil {
				allDone = false
				break
			}
			if st != "uploaded" && st != "remote_duplicate" {
				allDone = false
				break
			}
			if st == "remote_duplicate" {
				var exact int
				err := u.reader.QueryRowContext(ctx,
					"SELECT 1 FROM remote_assets WHERE (COALESCE(sha1,'') <> '' AND sha1 = ?) OR (COALESCE(media_key,'') <> '' AND media_key = ?) LIMIT 1",
					sha1, mk).Scan(&exact)
				if err != nil || exact != 1 {
					allDone = false
					break
				}
			}
			if mk != "" {
				mediaKey = mk
			}
		}
		if !allDone {
			continue
		}
		// Only credit the pending members that actually reached Google. A Live
		// Photo unit may already have one member uploaded, so PendingIDs is the
		// authoritative set for this conflict verification.
		pendingUnit := unit
		pendingUnit.PendingIDs = ids
		pendingSize := int64(0)
		for _, id := range ids {
			var sz int64
			if err := u.reader.QueryRowContext(ctx, "SELECT COALESCE(size,0) FROM assets WHERE id=?", id).Scan(&sz); err == nil {
				pendingSize += sz
			}
		}
		pendingUnit.Size = pendingSize
		u.markUnit(runID, pendingUnit, "uploaded", mediaKey, "", "")
		u.mu.Lock()
		u.processed++
		u.succeeded++
		u.bytesDone += pendingSize
		done, suc, skp, fai, bd := u.processed, u.succeeded, u.skipped, u.failed, u.bytesDone
		total, bytesTotal := u.total, u.bytesTotal
		elapsed := time.Since(u.startedAt).Seconds()
		u.mu.Unlock()
		u.maybeSyncRunProgress(runID, done, suc, skp, fai, bd, total)
		rate, eta := speedAndETA(elapsed, bd, bytesTotal, done, total)
		if u.hub != nil {
			u.hub.SetProgress(hub.Progress{
				Kind: "upload", Phase: "uploading", Running: true, Done: done, Total: total,
				BytesDone: bd, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
				StartedAt: startedStr, Cancelable: true,
			})
		}
		for _, id := range ids {
			resolved[id] = true
		}
		if u.log != nil {
			u.log.WithKey(context.Background(), logs.Info, "upload",
				fmt.Sprintf("409 冲突后核对确认已在 Google，已自动记为成功：%s", strings.Join(unit.Rels, ", ")), "", runID)
		}
	}
	return resolved
}

func (u *Uploader) maybeSyncRunProgress(runID, processed, succeeded, skipped, failed, bytesDone, total int64) {
	if processed%5 == 0 || (total > 0 && processed >= total) {
		u.syncRunProgress(runID, processed, succeeded, skipped, failed, bytesDone)
	}
}

func (u *Uploader) syncRunProgress(runID, processed, succeeded, skipped, failed, bytesDone int64) {
	if runID <= 0 || u.writer == nil {
		return
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	_, _ = u.writer.Exec(
		"UPDATE runs SET processed=?, succeeded=?, skipped=?, failed=?, bytes_done=?, updated_at=? WHERE id=?",
		processed, succeeded, skipped, failed, bytesDone, stamp, runID)
}

func (u *Uploader) finishRunRecord(runID int64, opts StartOptions, stopped bool, stopReason string, processed, succeeded, skipped, failed, total, bytesDone int64, threads int, startedAt time.Time) {
	if runID <= 0 || u.writer == nil {
		return
	}
	mode := opts.Mode
	final := "completed"
	if stopped {
		final = "stopped"
	} else if failed > 0 {
		final = "completed_with_errors"
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	_, _ = u.writer.Exec(
		"UPDATE runs SET status=?, processed=?, succeeded=?, skipped=?, failed=?, bytes_done=?, stop_reason=NULLIF(?,''), finished_at=?, updated_at=? WHERE id=?",
		final, processed, succeeded, skipped, failed, bytesDone, stopReason, stamp, stamp, runID)
	if u.log != nil {
		u.log.WithKey(context.Background(), logs.Info, "upload",
			fmt.Sprintf("上传 #%d 结束：成功 %d，跳过 %d，失败 %d", runID, succeeded, skipped, failed), "", runID)
	}
	if u.alerts != nil && mode == "real" && processed > 0 && !strings.Contains(stopReason, "认证失败") && !strings.Contains(stopReason, "容器重启") {
		elapsed := time.Since(startedAt)
		if threads <= 0 {
			threads = 16
		}
		targetDesc := "Google 相册根目录"
		switch opts.AlbumMode {
		case "all":
			if strings.TrimSpace(opts.Album) != "" {
				targetDesc = fmt.Sprintf("相册「%s」", strings.TrimSpace(opts.Album))
			}
		case "albums":
			targetDesc = "按 NAS 相册分组"
		}
		dataSize := "0 B"
		if bytesDone > 0 {
			dataSize = humanBytes(bytesDone)
		}

		msg := alerts.Message{
			Level:   "info",
			Tone:    "green",
			Subject: fmt.Sprintf("上传完成 · 成功 %d 项", succeeded),
			Pill:    "已完成",
			Title:   "上传完成",
			Subtitle: fmt.Sprintf("上传任务 #%d 已全部完成，共处理 %d 项，全部成功或已在云端去重。",
				runID, processed),
			Stats: []alerts.Stat{
				{Label: "成功上传", Value: fmt.Sprintf("%d", succeeded), Color: "green"},
				{Label: "云端已有", Value: fmt.Sprintf("%d", skipped)},
				{Label: "失败", Value: fmt.Sprintf("%d", failed), Color: redIfNonZero(failed)},
				{Label: "数据量", Value: dataSize},
			},
			Details: []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实上传", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "平均速率", Value: formatRate(bytesDone, elapsed)},
				{Label: "并发与画质", Value: fmt.Sprintf("%d 线程 · 原图画质", threads)},
				{Label: "目标相册", Value: targetDesc},
			},
		}
		if final == "completed_with_errors" {
			msg.Level = "warning"
			msg.Tone = "orange"
			msg.Subject = fmt.Sprintf("上传完成（有 %d 项失败）", failed)
			msg.Pill = "有失败项"
			msg.Title = "上传完成，有失败项"
			msg.Subtitle = fmt.Sprintf("上传任务 #%d 已结束：成功 %d 项，云端已有 %d 项，另有 %d 项达到重试上限仍未成功。",
				runID, succeeded, skipped, failed)
			msg.Details = []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实上传", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "平均速率", Value: formatRate(bytesDone, elapsed)},
				{Label: "重传说明", Value: "下次点击「开始上传」或自动上传将自动重试失败项"},
			}
			if items := u.sampleFailureItems(runID, 3); len(items) > 0 {
				msg.Callout = &alerts.Callout{
					Title: "失败项摘要（最多展示前 3 条，完整明细请查看控制台「设置 › 日志」）",
					Items: items,
				}
			}
		} else if final == "stopped" {
			reason := stopReason
			if reason == "" {
				reason = "用户手动停止"
			}
			totLabel := fmt.Sprintf("%d", processed)
			subjLabel := fmt.Sprintf("%d 项", processed)
			if total > 0 {
				totLabel = fmt.Sprintf("%d / %d", processed, total)
				subjLabel = fmt.Sprintf("%d 项（共 %d 项）", processed, total)
			}
			msg.Level = "warning"
			msg.Tone = "orange"
			msg.Subject = fmt.Sprintf("上传已中止 · 已完成 %s", subjLabel)
			msg.Pill = "已中止"
			msg.Title = "上传已中止"
			msg.Subtitle = fmt.Sprintf("上传任务 #%d 在完成 %s 项后中止；已成功上传的照片已安全记录，下次无需重复传输。",
				runID, totLabel)
			msg.Stats = []alerts.Stat{
				{Label: "已处理", Value: totLabel},
				{Label: "成功", Value: fmt.Sprintf("%d", succeeded), Color: "green"},
				{Label: "云端已有", Value: fmt.Sprintf("%d", skipped)},
				{Label: "已传数据", Value: dataSize},
			}
			msg.Details = []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实上传", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "平均速率", Value: formatRate(bytesDone, elapsed)},
				{Label: "中止原因", Value: reason},
			}
		}
		u.alerts.EmitMessage(context.Background(), msg, fmt.Sprintf("run-%d", runID), time.Hour)
	}
}

func (u *Uploader) sampleFailureItems(runID int64, limit int) []string {
	if u.reader == nil || runID <= 0 || limit <= 0 {
		return nil
	}
	rows, err := u.reader.Query(
		"SELECT paths, COALESCE(error,'') FROM run_items WHERE run_id=? AND status='failed' ORDER BY id LIMIT ?",
		runID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var rawPaths, errMsg string
		if rows.Scan(&rawPaths, &errMsg) != nil {
			continue
		}
		name := rawPaths
		var arr []string
		if json.Unmarshal([]byte(rawPaths), &arr) == nil && len(arr) > 0 {
			name = filepath.Base(arr[0])
		}
		if errMsg == "" {
			errMsg = "未知错误"
		}
		out = append(out, fmt.Sprintf("%s — %s", name, truncateErr(errMsg)))
	}
	return out
}

func (u *Uploader) Pause() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state != Running {
		return errors.New("上传任务未在运行")
	}
	u.state = Paused
	u.pausedAt = time.Now()
	if u.speedWin != nil {
		u.speedWin.Reset()
	}
	for i := range u.slots {
		u.slots[i] = inflightSlot{}
	}
	u.pathSlot = map[string]int{}
	if u.batchCancel != nil {
		u.batchPaused = true
		u.batchCancel()
	}
	return nil
}

func (u *Uploader) Resume() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state != Paused {
		return errors.New("上传任务未暂停")
	}
	if !u.pausedAt.IsZero() {
		if !u.pausedByWindow || u.windowPausedAt.IsZero() {
			u.pausedTotal += time.Since(u.pausedAt)
		} else if u.pausedAt.Before(u.windowPausedAt) {
			u.pausedTotal += u.windowPausedAt.Sub(u.pausedAt)
		}
		u.pausedAt = time.Time{}
	}
	if u.speedWin != nil {
		u.speedWin.Reset()
	}
	u.state = Running
	return nil
}

func (u *Uploader) Stop() error {
	return u.stopWithReason("")
}

// StopForShutdown stops the run because the container is stopping. The run is
// recorded as interrupted (not "stopped by user") and no email is sent.
func (u *Uploader) StopForShutdown(reason string) error {
	return u.stopWithReason(reason)
}

func (u *Uploader) stopWithReason(reason string) error {
	u.mu.Lock()
	if u.state == Idle {
		u.mu.Unlock()
		return errors.New("没有正在进行的上传任务")
	}
	u.state = Stopping
	u.stopReason = reason
	if u.cancel != nil {
		u.cancel()
	}
	u.mu.Unlock()
	return nil
}

func (u *Uploader) setProgressSlot(slotKey, path, name, status string, pct float64, bytesDone int64) {
	u.setProgressSlotWithWorker(-1, slotKey, path, name, status, pct, true, bytesDone)
}

func (u *Uploader) setProgressSlotWithWorker(workerID int, slotKey, path, name, status string, pct float64, hasProgress bool, bytesDone int64) {
	if slotKey == "" {
		slotKey = path
	}
	now := time.Now()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pathSlot == nil {
		u.pathSlot = map[string]int{}
	}
	if len(u.slots) == 0 {
		n := u.threads
		if n <= 0 {
			n = 1
		}
		u.slots = make([]inflightSlot, n)
	}
	idx := -1
	if workerID >= 0 && workerID < len(u.slots) {
		idx = workerID
		// If this unit previously lived in another slot, clear the old slot so it never duplicates.
		if prevIdx, exists := u.pathSlot[slotKey]; exists && prevIdx != idx && prevIdx >= 0 && prevIdx < len(u.slots) {
			u.slots[prevIdx] = inflightSlot{}
		}
		for k, v := range u.pathSlot {
			if v == idx && k != slotKey {
				delete(u.pathSlot, k)
			}
		}
	} else {
		var ok bool
		idx, ok = u.pathSlot[slotKey]
		if !ok && path != "" && path != slotKey {
			idx, ok = u.pathSlot[path]
		}
		if !ok {
			idx = -1
			for i := range u.slots {
				if !u.slots[i].active {
					idx = i
					break
				}
			}
			if idx < 0 {
				// Keep slot count strictly capped at len(u.slots) (= threads); evict the stalest (LRU) slot
				// so zombie 0% entries can never starve actively uploading files.
				bestIdx := 0
				oldest := u.slots[0].updatedAt
				for i := 1; i < len(u.slots); i++ {
					if u.slots[i].updatedAt.Before(oldest) {
						oldest = u.slots[i].updatedAt
						bestIdx = i
					}
				}
				idx = bestIdx
				for k, v := range u.pathSlot {
					if v == idx {
						delete(u.pathSlot, k)
					}
				}
			}
		}
	}
	u.pathSlot[slotKey] = idx
	if idx >= 0 && idx < len(u.slots) {
		u.slots[idx] = inflightSlot{
			path:        slotKey,
			name:        name,
			status:      status,
			progress:    pct,
			hasProgress: hasProgress,
			bytesDone:   bytesDone,
			updatedAt:   now,
			active:      true,
		}
	}
}

func (u *Uploader) clearProgressSlots(slotKey string, paths []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	clearKey := func(k string) {
		if k == "" {
			return
		}
		if idx, ok := u.pathSlot[k]; ok {
			if idx >= 0 && idx < len(u.slots) {
				u.slots[idx] = inflightSlot{}
			}
			delete(u.pathSlot, k)
		}
	}
	clearKey(slotKey)
	for _, p := range paths {
		clearKey(p)
	}
}

func (u *Uploader) resetAllProgressSlots() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := range u.slots {
		u.slots[i] = inflightSlot{}
	}
	u.pathSlot = map[string]int{}
}

// StatusPayload returns the detailed runtime state consumed by /api/upload & /api/overview.
func (u *Uploader) StatusPayload(ctx context.Context) map[string]any {
	u.mu.Lock()
	state := string(u.state)
	active := u.state != Idle
	runID := u.runID
	runMode := u.mode
	phase := u.phase
	threads := u.threads
	pausedWin := u.pausedByWindow
	stopReason := u.stopReason
	started := u.startedAt
	pausedAt := u.pausedAt
	windowPausedAt := u.windowPausedAt
	pausedTotal := u.pausedTotal
	speedWin := u.speedWin
	curState := u.state
	done := u.processed
	suc := u.succeeded
	skp := u.skipped
	fai := u.failed
	total := u.total
	bd := u.bytesDone
	bt := u.bytesTotal
	var inflightBD int64
	for _, sl := range u.slots {
		if sl.active && sl.bytesDone > 0 {
			inflightBD += sl.bytesDone
		}
	}
	effBD := bd + inflightBD
	if bt > 0 && effBD > bt {
		effBD = bt
	}
	keepEmpty := (u.state == Running || u.state == Paused) && phase != "syncing_remote"
	inf := serializeSlots(u.slots, keepEmpty)
	u.mu.Unlock()

	elapsedSec := effectiveElapsed(started, pausedAt, windowPausedAt, pausedTotal, curState == Paused).Seconds()
	var speed, eta float64
	if curState == Running && !started.IsZero() {
		avgRate, avgETA := speedAndETA(elapsedSec, effBD, bt, done, total)
		if runMode == "real" && speedWin != nil {
			liveRate := speedWin.Rate()
			speed = liveRate
			if liveRate > 0 && bt > effBD {
				eta = float64(bt-effBD) / liveRate
			} else if avgRate > 0 && elapsedSec >= 3.0 {
				eta = avgETA
			}
		} else {
			speed, eta = avgRate, avgETA
		}
	}
	out := map[string]any{
		"state": state, "active": active, "phase": phase, "threads": threads,
		"paused_by_window": pausedWin, "stop_reason": stopReason,
		"speed_bps": speed, "inflight": inf, "real_block": u.env.RealUploadBlock(),
	}
	if active && !started.IsZero() {
		out["elapsed_sec"] = int64(elapsedSec)
	}
	if eta > 0 {
		out["eta_seconds"] = int64(eta)
	}
	if active {
		out["run"] = map[string]any{
			"id":          runID,
			"mode":        runMode,
			"status":      state,
			"threads":     threads,
			"total":       total,
			"processed":   done,
			"succeeded":   suc,
			"skipped":     skp,
			"failed":      fai,
			"bytes_total": bt,
			"bytes_done":  effBD,
			"stop_reason": stopReason,
			"started_at":  started.UTC().Format(time.RFC3339),
		}
	} else {
		runs := u.Runs(ctx, 1)
		if len(runs) > 0 {
			out["run"] = runs[0]
		}
	}
	return out
}

// Runs returns the latest upload run history rows, overlaying live in-memory counters for the active run.
func (u *Uploader) Runs(ctx context.Context, limit int) []map[string]any {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	u.mu.Lock()
	active := u.state != Idle
	activeRunID := u.runID
	liveProc, liveSuc, liveSkp, liveFai := u.processed, u.succeeded, u.skipped, u.failed
	liveBD, liveBT, liveTot := u.bytesDone, u.bytesTotal, u.total
	u.mu.Unlock()

	rows, err := u.reader.QueryContext(ctx,
		"SELECT id, mode, status, threads, COALESCE(album,''), total, processed, succeeded, skipped, failed, bytes_total, bytes_done, COALESCE(stop_reason,''), started_at, COALESCE(finished_at,'') FROM runs ORDER BY id DESC LIMIT ?",
		limit)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, threads, total, processed, succeeded, skipped, failed, bt, bd int64
		var mode, status, album, stopReason, startedAt, finishedAt string
		if rows.Scan(&id, &mode, &status, &threads, &album, &total, &processed, &succeeded, &skipped, &failed, &bt, &bd, &stopReason, &startedAt, &finishedAt) == nil {
			if active && id == activeRunID {
				processed, succeeded, skipped, failed = liveProc, liveSuc, liveSkp, liveFai
				bd = liveBD
				if liveTot > 0 {
					total = liveTot
				}
				if liveBT > 0 {
					bt = liveBT
				}
			}
			out = append(out, map[string]any{
				"id": id, "mode": mode, "status": status, "threads": threads, "album": album,
				"total": total, "processed": processed, "succeeded": succeeded, "skipped": skipped, "failed": failed,
				"bytes_total": bt, "bytes_done": bd, "stop_reason": stopReason,
				"started_at": startedAt, "finished_at": finishedAt,
			})
		}
	}
	return out
}

// Failures returns the failed items for one upload run.
func (u *Uploader) Failures(ctx context.Context, runID int64) []map[string]any {
	rows, err := u.reader.QueryContext(ctx,
		"SELECT paths, COALESCE(error,''), COALESCE(error_class,''), attempts FROM run_items WHERE run_id=? AND status='failed' ORDER BY id LIMIT 100",
		runID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var rawPaths, errMsg, errCls string
		var attempts int
		if rows.Scan(&rawPaths, &errMsg, &errCls, &attempts) == nil {
			var paths []string
			_ = json.Unmarshal([]byte(rawPaths), &paths)
			out = append(out, map[string]any{"paths": paths, "error": errMsg, "error_class": errCls, "attempts": attempts})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Downloader writes only to download_target with non-overwriting names.

type Downloader struct {
	env      config.Env
	writer   *sql.DB
	reader   *sql.DB
	hub      *hub.Hub
	log      *logs.Logger
	alerts   *alerts.Alerts
	onChange func()

	mu             sync.Mutex
	state          State
	runID          int64
	mode           string
	cancel         context.CancelFunc
	pausedByWindow bool
	stopReason     string
	startedAt      time.Time
	pausedAt       time.Time
	pausedTotal    time.Duration
	windowPausedAt time.Time
	speedWin       *speedMeter
	done           int64
	succeeded      int64
	skipped        int64
	failed         int64
	total          int64
	bytesDone      int64
	bytesTotal     int64
	threads        int
	slots          []inflightSlot
	linkMu         sync.Mutex
	client         *http.Client

	store         *store.Store
	gpmcURLs      func(ctx context.Context, mediaKey string) (string, error)
	gpmcBatchURLs func(ctx context.Context, mediaKeys []string) (map[string]string, error)
	limiter       *RateLimiter
}

func NewDownloader(env config.Env, writer, reader *sql.DB, h *hub.Hub) *Downloader {
	return &Downloader{env: env, writer: writer, reader: reader, hub: h, state: Idle, client: &http.Client{Timeout: 10 * time.Minute}, limiter: NewRateLimiter(0)}
}

func (d *Downloader) SetStore(s *store.Store)    { d.store = s }
func (d *Downloader) SetLogger(l *logs.Logger)   { d.log = l }
func (d *Downloader) SetAlerts(a *alerts.Alerts) { d.alerts = a }
func (d *Downloader) SetOnChange(fn func())      { d.onChange = fn }
func (d *Downloader) SetSpeedLimitMB(mb int)     { d.limiter.SetRateMB(mb) }
func (d *Downloader) SpeedLimitMB() int          { return int(d.limiter.RateBytesPerSec() >> 20) }
func (d *Downloader) SetGpmcURLResolver(fn func(ctx context.Context, mediaKey string) (string, error)) {
	d.gpmcURLs = fn
}
func (d *Downloader) SetGpmcBatchURLResolver(fn func(ctx context.Context, mediaKeys []string) (map[string]string, error)) {
	d.gpmcBatchURLs = fn
}

func (d *Downloader) notifyChange() {
	if d.onChange != nil {
		d.onChange()
	}
}

func (d *Downloader) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state
}

func (d *Downloader) IsActive() bool {
	switch d.State() {
	case Running, Paused, Stopping:
		return true
	}
	return false
}

func (d *Downloader) Start(ctx context.Context, mode string, limit int) error {
	d.mu.Lock()
	if d.state != Idle {
		d.mu.Unlock()
		return errors.New("已有下载任务在进行")
	}
	if mode == "" {
		mode = "simulate"
	}
	if mode == "real" {
		if reason := d.env.RealDownloadBlock(); reason != "" {
			d.mu.Unlock()
			return fmt.Errorf("真实下载被环境变量禁用：%s", reason)
		}
	}
	_ = ctx
	runCtx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.state = Running
	d.mode = mode
	d.pausedByWindow = false
	d.stopReason = ""
	d.startedAt = time.Now()
	d.pausedAt = time.Time{}
	d.windowPausedAt = time.Time{}
	d.pausedTotal = 0
	d.speedWin = newSpeedMeter(10 * time.Second)
	d.done = 0
	d.succeeded = 0
	d.skipped = 0
	d.failed = 0
	d.total = 0
	d.bytesDone = 0
	d.bytesTotal = 0
	d.mu.Unlock()
	go d.run(runCtx, mode, limit)
	return nil
}

type remoteItem struct {
	mediaKey string
	filename string
	size     int64
	url      string
	sha1     string
	takenAt  int64
	album    string
}

func (d *Downloader) run(ctx context.Context, mode string, limit int) {
	dc := d.snapshotSettings()
	items := d.candidates(ctx, dc, false, limit)
	var bytesTotal int64
	for _, it := range items {
		bytesTotal += it.size
	}
	runID := d.createRunRecord(mode, dc, items, bytesTotal)

	threads := dc.threads
	if threads <= 0 {
		threads = 16
	}
	if threads > 16 {
		threads = 16
	}
	slotCount := threads
	if len(items) > 0 && len(items) < slotCount {
		slotCount = len(items)
	}

	var pausedForDisk bool
	defer func() {
		d.mu.Lock()
		stopped := d.state == Stopping || ctx.Err() != nil
		reason := d.stopReason
		done, suc, skp, fai, bd := d.done, d.succeeded, d.skipped, d.failed, d.bytesDone
		totalCnt := d.total
		started := d.startedAt
		d.state = Idle
		d.cancel = nil
		d.pausedByWindow = false
		d.pausedAt = time.Time{}
		d.windowPausedAt = time.Time{}
		d.pausedTotal = 0
		if d.speedWin != nil {
			d.speedWin.Reset()
		}
		d.slots = nil
		d.mu.Unlock()
		d.finishRunRecord(runID, mode, dc, stopped, pausedForDisk, reason, done, suc, skp, fai, totalCnt, bd, started)
		d.notifyChange()
	}()

	total := int64(len(items))
	startedStr := d.startedAt.UTC().Format(time.RFC3339)
	d.mu.Lock()
	d.runID = runID
	d.total = total
	d.bytesTotal = bytesTotal
	d.threads = threads
	d.slots = make([]inflightSlot, slotCount)
	d.mu.Unlock()
	d.hub.SetProgress(hub.Progress{
		Kind: "download", Phase: "check", Running: true, Total: total, BytesTotal: bytesTotal, StartedAt: startedStr, Cancelable: true,
	})
	if d.log != nil {
		d.log.WithKey(context.Background(), logs.Info, "download",
			fmt.Sprintf("开始下载任务 #%d（%s，%d 项，%d 线程）", runID, mode, len(items), threads), "", runID)
	}

	if len(items) > 0 {
		workerCtx, cancelWorkers := context.WithCancel(ctx)
		defer cancelWorkers()

		bufCap := slotCount * 4
		if bufCap < 30 {
			bufCap = 30
		}
		jobs := make(chan remoteItem, bufCap)
		go func() {
			defer close(jobs)
			const prefetchBatch = 10
			for i := 0; i < len(items); i += prefetchBatch {
				end := i + prefetchBatch
				if end > len(items) {
					end = len(items)
				}
				chunk := items[i:end]
				if mode == "real" && d.gpmcBatchURLs != nil {
					var keys []string
					for _, it := range chunk {
						if it.url == "" && it.mediaKey != "" && dc.getCachedURL(it.mediaKey) == "" && !d.alreadyDownloaded(workerCtx, it) {
							keys = append(keys, it.mediaKey)
						}
					}
					if len(keys) > 0 {
						if urls, err := d.gpmcBatchURLs(workerCtx, keys); err == nil && len(urls) > 0 {
							dc.putCachedURLs(urls)
							for ci := range chunk {
								if chunk[ci].url == "" {
									if u, ok := urls[chunk[ci].mediaKey]; ok && u != "" {
										chunk[ci].url = u
									}
								}
							}
						}
					}
				}
				for _, it := range chunk {
					if !d.waitIfPaused(workerCtx) || workerCtx.Err() != nil {
						return
					}
					if !inWindow(dc.window, time.Now()) {
						d.mu.Lock()
						d.pausedByWindow = true
						d.windowPausedAt = time.Now()
						done := d.done
						d.mu.Unlock()
						d.hub.SetProgress(hub.Progress{Kind: "download", Phase: "paused", Running: true, Done: done, Total: total, StartedAt: startedStr, Cancelable: true})
						for !inWindow(dc.window, time.Now()) {
							if !d.waitIfPaused(workerCtx) || workerCtx.Err() != nil {
								return
							}
							select {
							case <-workerCtx.Done():
								return
							case <-time.After(15 * time.Second):
							}
						}
						d.mu.Lock()
						if !d.windowPausedAt.IsZero() {
							d.pausedTotal += time.Since(d.windowPausedAt)
							d.windowPausedAt = time.Time{}
						}
						d.pausedByWindow = false
						d.mu.Unlock()
					}
					select {
					case jobs <- it:
					case <-workerCtx.Done():
						return
					}
				}
			}
		}()

		maxRetries := d.env.TransferMaxRetries
		if maxRetries < 0 {
			maxRetries = 0
		}

		var wg sync.WaitGroup
		for wid := 0; wid < slotCount; wid++ {
			wg.Add(1)
			go func(slotIdx int) {
				defer wg.Done()
				for it := range jobs {
					if !d.waitIfPaused(workerCtx) || workerCtx.Err() != nil {
						return
					}
					if block := dc.spaceBlock(d.env.DownloadDir, it.size); block != "" {
						d.mu.Lock()
						pausedForDisk = true
						d.stopReason = block
						suc, skp, fai := d.succeeded, d.skipped, d.failed
						d.mu.Unlock()
						_, _ = d.writer.ExecContext(ctx, "UPDATE remote_assets SET download_status='pending', last_error=? WHERE media_key=?", block, it.mediaKey)
						if d.log != nil {
							d.log.WithKey(context.Background(), logs.Warn, "download", block, "", runID)
						}
						if d.alerts != nil && mode == "real" {
							freeStr := "未知"
							if free, ok := diskFreeBytes(d.env.DownloadDir); ok {
								freeStr = humanBytes(free)
							}
							d.alerts.EmitMessage(context.Background(), alerts.Message{
								Level:    "critical",
								Tone:     "red",
								Subject:  "目标磁盘空间不足，下载已自动暂停",
								Pill:     "磁盘保护触发",
								Title:    "磁盘空间不足，下载已自动暂停",
								Subtitle: "写入前空间探测触发安全熔断，已立即暂停全部下载线程，防止群晖存储池被写满。",
								Stats: []alerts.Stat{
									{Label: "当前磁盘剩余", Value: freeStr, Color: "red"},
									{Label: "安全保护阈值", Value: fmt.Sprintf("%d GB", dc.minFreeGB)},
								},
								Details: []alerts.Detail{
									{Label: "任务编号", Value: fmt.Sprintf("#%d · 云端下载", runID)},
									{Label: "保护前进度", Value: fmt.Sprintf("成功 %d 项 · 跳过 %d 项 · 失败 %d 项", suc, skp, fai)},
									{Label: "目标目录", Value: nonEmptyStr(d.env.DownloadMount, d.env.DownloadDir)},
								},
								Callout: &alerts.Callout{
									Title: "处理建议",
									Items: []string{
										fmt.Sprintf("1. 清理目标存储池空间（释放至大于 %d GB 以上，或在「云端下载」页调低保护阈值）", dc.minFreeGB),
										"2. 清理完成后在控制台「云端下载」或「概览」点击「开始下载」即可继续下载剩余项目",
									},
								},
							}, fmt.Sprintf("disk-low-%d", runID), time.Hour)
						}
						cancelWorkers()
						return
					}
					if d.alreadyDownloaded(workerCtx, it) {
						d.markDownloadItem(runID, it.mediaKey, "skipped", "", "", "")
						d.mu.Lock()
						d.done++
						d.skipped++
						done, suc, skp, fai, bd := d.done, d.succeeded, d.skipped, d.failed, d.bytesDone
						d.mu.Unlock()
						d.syncDownloadMetrics(runID, done, suc, skp, fai, bd, total)
						d.publishDownloadProgress(startedStr, done, total, bd, bytesTotal)
						continue
					}

					d.mu.Lock()
					if slotIdx < len(d.slots) {
						d.slots[slotIdx] = inflightSlot{path: it.mediaKey, name: it.filename, status: "下载中", progress: 0, hasProgress: true, updatedAt: time.Now(), active: true}
					}
					d.mu.Unlock()

					var lastErr error
					for attempt := 0; attempt <= maxRetries; attempt++ {
						if attempt > 0 {
							backoff := time.Duration(1<<uint(attempt-1)) * time.Second
							if backoff > 8*time.Second {
								backoff = 8 * time.Second
							}
							d.mu.Lock()
							if slotIdx < len(d.slots) {
								d.slots[slotIdx].status = fmt.Sprintf("重试 %d/%d", attempt, maxRetries)
								d.slots[slotIdx].progress = 0
								d.slots[slotIdx].hasProgress = false
								d.slots[slotIdx].updatedAt = time.Now()
							}
							d.mu.Unlock()
							select {
							case <-workerCtx.Done():
							case <-time.After(backoff):
							}
							if workerCtx.Err() != nil || !d.waitIfPaused(workerCtx) {
								lastErr = workerCtx.Err()
								break
							}
						}

						if mode == "real" {
							refresh := attempt > 0 && d.gpmcURLs != nil
							if refresh {
								it.url = ""
							}
							var prevWritten int64
							if st, statErr := os.Stat(d.stagingPathFor(it, dc)); statErr == nil && st.Mode().IsRegular() {
								prevWritten = st.Size()
							}
							lastErr = d.downloadOneWithOptions(workerCtx, it, dc, refresh, func(pct float64, written int64) {
								if delta := written - prevWritten; delta > 0 {
									prevWritten = written
									if d.speedWin != nil {
										d.speedWin.Add(delta)
									}
								}
								d.mu.Lock()
								if slotIdx < len(d.slots) && d.slots[slotIdx].active {
									d.slots[slotIdx].progress = pct
									d.slots[slotIdx].hasProgress = true
									d.slots[slotIdx].bytesDone = written
									d.slots[slotIdx].updatedAt = time.Now()
								}
								d.mu.Unlock()
							})
						} else {
							lastErr = nil
							if d.env.SimulateDelay > 0 {
								select {
								case <-workerCtx.Done():
									lastErr = workerCtx.Err()
								case <-time.After(time.Duration(d.env.SimulateDelay * float64(time.Second))):
								}
							}
						}
						if lastErr == nil || workerCtx.Err() != nil || strings.Contains(lastErr.Error(), "目标文件已存在") {
							break
						}
						if attempt < maxRetries && d.log != nil {
							d.log.WithKey(context.Background(), logs.Warn, "download",
								fmt.Sprintf("下载失败，准备第 %d/%d 次重试：%s（%s）", attempt+1, maxRetries, it.filename, truncateErr(lastErr.Error())), "", runID)
						}
					}

					d.mu.Lock()
					if slotIdx < len(d.slots) {
						d.slots[slotIdx] = inflightSlot{}
					}
					stopping := d.state == Stopping || pausedForDisk
					d.mu.Unlock()

					if lastErr != nil && workerCtx.Err() != nil && stopping {
						return
					}
					if lastErr != nil {
						errStr := truncateErr(lastErr.Error())
						if d.log != nil {
							d.log.WithKey(context.Background(), logs.Error, "download",
								fmt.Sprintf("下载失败：%s — %s", it.filename, errStr), "", runID)
						}
						_, _ = d.writer.ExecContext(context.Background(), "UPDATE remote_assets SET download_status='failed', last_error=? WHERE media_key=?", errStr, it.mediaKey)
						d.markDownloadItem(runID, it.mediaKey, "failed", errStr, "io", "")
						d.mu.Lock()
						d.done++
						d.failed++
						done, suc, skp, fai, bd := d.done, d.succeeded, d.skipped, d.failed, d.bytesDone
						d.mu.Unlock()
						d.syncDownloadMetrics(runID, done, suc, skp, fai, bd, total)
						d.publishDownloadProgress(startedStr, done, total, bd, bytesTotal)
						continue
					}

					d.markDownloadItem(runID, it.mediaKey, "done", "", "", "")
					d.mu.Lock()
					d.done++
					d.succeeded++
					d.bytesDone += it.size
					done, suc, skp, fai, bd := d.done, d.succeeded, d.skipped, d.failed, d.bytesDone
					d.mu.Unlock()
					d.syncDownloadMetrics(runID, done, suc, skp, fai, bd, total)
					d.publishDownloadProgress(startedStr, done, total, bd, bytesTotal)
				}
			}(wid)
		}
		wg.Wait()
	}

	d.mu.Lock()
	done, suc, skp, fai, bd := d.done, d.succeeded, d.skipped, d.failed, d.bytesDone
	d.mu.Unlock()
	if runID > 0 && d.writer != nil {
		stamp := time.Now().UTC().Format(time.RFC3339)
		_, _ = d.writer.Exec(
			"UPDATE download_runs SET processed=?, succeeded=?, skipped=?, failed=?, bytes_done=?, updated_at=? WHERE id=?",
			done, suc, skp, fai, bd, stamp, runID)
	}
	phase := "done"
	if pausedForDisk && ctx.Err() == nil && done < total {
		phase = "paused"
	}
	d.hub.SetProgress(hub.Progress{
		Kind: "download", Phase: phase, Running: false, Done: done, Total: total,
		BytesDone: bd, BytesTotal: bytesTotal, StartedAt: startedStr, FinishedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func (d *Downloader) publishDownloadProgress(startedStr string, done, total, bytesDone, bytesTotal int64) {
	rate, eta := speedAndETA(time.Since(d.startedAt).Seconds(), bytesDone, bytesTotal, done, total)
	d.hub.SetProgress(hub.Progress{
		Kind: "download", Phase: "check", Running: true, Done: done, Total: total,
		BytesDone: bytesDone, BytesTotal: bytesTotal, Rate: rate, SpeedBPS: rate, ETASec: eta,
		StartedAt: startedStr, Cancelable: true,
	})
}

func (d *Downloader) syncDownloadMetrics(runID, done, succeeded, skipped, failed, bytesDone, total int64) {
	if runID > 0 && d.writer != nil && (done%5 == 0 || (total > 0 && done >= total)) {
		stamp := time.Now().UTC().Format(time.RFC3339)
		_, _ = d.writer.Exec(
			"UPDATE download_runs SET processed=?, succeeded=?, skipped=?, failed=?, bytes_done=?, updated_at=? WHERE id=?",
			done, succeeded, skipped, failed, bytesDone, stamp, runID)
	}
}

func (d *Downloader) waitIfPaused(ctx context.Context) bool {
	for {
		d.mu.Lock()
		state := d.state
		d.mu.Unlock()
		if state != Paused {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (d *Downloader) createRunRecord(mode string, dc *downloadContext, items []remoteItem, bytesTotal int64) int64 {
	if d.writer == nil {
		return 0
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	filterJSON, _ := json.Marshal(map[string]string{"album": dc.album, "date_from": dc.dateFrom, "date_to": dc.dateTo})
	res, err := d.writer.Exec(
		"INSERT INTO download_runs (mode, status, filter, total, bytes_total, started_at, updated_at) VALUES (?,?,?,?,?,?,?)",
		mode, "running", string(filterJSON), len(items), bytesTotal, nowStr, nowStr)
	if err != nil {
		return 0
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0
	}
	tx, err := d.writer.Begin()
	if err == nil {
		stmt, perr := tx.Prepare("INSERT INTO download_items (run_id, media_key, filename, size, status, updated_at) VALUES (?,?,?,?,?,?)")
		if perr == nil {
			for _, it := range items {
				_, _ = stmt.Exec(id, it.mediaKey, it.filename, it.size, "queued", nowStr)
			}
			_ = stmt.Close()
		}
		_ = tx.Commit()
	}
	return id
}

func (d *Downloader) markDownloadItem(runID int64, mediaKey, status, errMsg, errCls, targetRel string) {
	if runID <= 0 || d.writer == nil {
		return
	}
	_, _ = d.writer.Exec(
		"UPDATE download_items SET status=?, attempts=attempts+1, error=NULLIF(?,''), error_class=NULLIF(?,''), target_rel=NULLIF(?,''), updated_at=? WHERE run_id=? AND media_key=?",
		status, errMsg, errCls, targetRel, time.Now().UTC().Format(time.RFC3339), runID, mediaKey)
}

func (d *Downloader) finishRunRecord(runID int64, mode string, dc *downloadContext, stopped, pausedForDisk bool, stopReason string, processed, succeeded, skipped, failed, total, bytesDone int64, startedAt time.Time) {
	if runID <= 0 || d.writer == nil {
		return
	}
	final := "completed"
	if stopped {
		final = "stopped"
	} else if failed > 0 {
		final = "completed_with_errors"
	} else if pausedForDisk {
		final = "interrupted"
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	_, _ = d.writer.Exec(
		"UPDATE download_runs SET status=?, processed=?, succeeded=?, skipped=?, failed=?, bytes_done=?, stop_reason=NULLIF(?,''), finished_at=?, updated_at=? WHERE id=?",
		final, processed, succeeded, skipped, failed, bytesDone, stopReason, stamp, stamp, runID)
	if d.log != nil {
		d.log.WithKey(context.Background(), logs.Info, "download",
			fmt.Sprintf("下载 #%d 结束：成功 %d，跳过 %d，失败 %d", runID, succeeded, skipped, failed), "", runID)
	}
	if d.alerts != nil && mode == "real" && processed > 0 && !pausedForDisk && !strings.Contains(stopReason, "容器重启") {
		elapsed := time.Since(startedAt)
		dataSize := "0 B"
		if bytesDone > 0 {
			dataSize = humanBytes(bytesDone)
		}
		layoutName := "按年/月目录"
		if dc != nil {
			switch dc.layout {
			case "album":
				layoutName = "按相册目录"
			case "flat":
				layoutName = "平铺目录"
			}
		}
		targetLoc := fmt.Sprintf("%s（%s）", nonEmptyStr(d.env.DownloadMount, "下载目录"), layoutName)
		freeLine := "—"
		if free, ok := diskFreeBytes(d.env.DownloadDir); ok {
			thresh := 20
			if dc != nil {
				thresh = dc.minFreeGB
			}
			freeLine = fmt.Sprintf("%s（保护阈值 %d GB）", humanBytes(free), thresh)
		}

		msg := alerts.Message{
			Level:   "info",
			Tone:    "green",
			Subject: fmt.Sprintf("云端下载完成 · 成功 %d 项", succeeded),
			Pill:    "已完成",
			Title:   "云端下载完成",
			Subtitle: fmt.Sprintf("下载任务 #%d 已全部完成，共 %d 个云端原件已安全落盘。",
				runID, succeeded),
			Stats: []alerts.Stat{
				{Label: "成功下载", Value: fmt.Sprintf("%d", succeeded), Color: "green"},
				{Label: "跳过", Value: fmt.Sprintf("%d", skipped)},
				{Label: "失败", Value: fmt.Sprintf("%d", failed), Color: redIfNonZero(failed)},
				{Label: "数据量", Value: dataSize},
			},
			Details: []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实下载", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "平均速率", Value: formatRate(bytesDone, elapsed)},
				{Label: "保存位置", Value: targetLoc},
				{Label: "磁盘剩余", Value: freeLine},
			},
		}
		if final == "completed_with_errors" {
			msg.Level = "warning"
			msg.Tone = "orange"
			msg.Subject = fmt.Sprintf("云端下载完成（有 %d 项失败）", failed)
			msg.Pill = "有失败项"
			msg.Title = "云端下载完成，有失败项"
			msg.Subtitle = fmt.Sprintf("下载任务 #%d 已结束：成功 %d 项，跳过 %d 项，另有 %d 项多次重试后仍下载失败。",
				runID, succeeded, skipped, failed)
			msg.Details = []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实下载", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "保存位置", Value: targetLoc},
				{Label: "重下说明", Value: "重新点击「开始下载」即可自动重下失败项目（不会重复下载已有文件）"},
			}
			if items := d.sampleFailureItems(runID, 3); len(items) > 0 {
				msg.Callout = &alerts.Callout{
					Title: "失败项摘要（最多展示前 3 条，完整明细请查看控制台「设置 › 日志」）",
					Items: items,
				}
			}
		} else if final == "stopped" {
			reason := stopReason
			if reason == "" {
				reason = "用户手动停止"
			}
			totLabel := fmt.Sprintf("%d", processed)
			subjLabel := fmt.Sprintf("%d 项", processed)
			if total > 0 {
				totLabel = fmt.Sprintf("%d / %d", processed, total)
				subjLabel = fmt.Sprintf("%d 项（共 %d 项）", processed, total)
			}
			msg.Level = "warning"
			msg.Tone = "orange"
			msg.Subject = fmt.Sprintf("云端下载已中止 · 已完成 %s", subjLabel)
			msg.Pill = "已中止"
			msg.Title = "云端下载已中止"
			msg.Subtitle = fmt.Sprintf("下载任务 #%d 已中止；已完整写入的目标文件均已保留且登记台账，未写完的临时文件已清理。",
				runID)
			msg.Stats = []alerts.Stat{
				{Label: "已处理", Value: totLabel},
				{Label: "成功", Value: fmt.Sprintf("%d", succeeded), Color: "green"},
				{Label: "跳过", Value: fmt.Sprintf("%d", skipped)},
				{Label: "已下数据", Value: dataSize},
			}
			msg.Details = []alerts.Detail{
				{Label: "任务编号", Value: fmt.Sprintf("#%d · 真实下载", runID)},
				{Label: "运行耗时", Value: formatDurationCN(elapsed)},
				{Label: "保存位置", Value: targetLoc},
				{Label: "中止原因", Value: reason},
			}
		}
		d.alerts.EmitMessage(context.Background(), msg, fmt.Sprintf("dl-run-%d", runID), time.Hour)
	}
}

func (d *Downloader) sampleFailureItems(runID int64, limit int) []string {
	if d.reader == nil || runID <= 0 || limit <= 0 {
		return nil
	}
	rows, err := d.reader.Query(
		"SELECT COALESCE(NULLIF(filename,''), media_key), COALESCE(error,'') FROM download_items WHERE run_id=? AND status='failed' ORDER BY id LIMIT ?",
		runID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, errMsg string
		if rows.Scan(&name, &errMsg) != nil {
			continue
		}
		if errMsg == "" {
			errMsg = "未知错误"
		}
		out = append(out, fmt.Sprintf("%s — %s", name, truncateErr(errMsg)))
	}
	return out
}

func redIfNonZero(n int64) string {
	if n > 0 {
		return "red"
	}
	return ""
}

func nonEmptyStr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func formatDurationCN(d time.Duration) string {
	if d <= 0 {
		return "1 秒内"
	}
	sec := int64(d.Round(time.Second).Seconds())
	if sec < 60 {
		if sec < 1 {
			sec = 1
		}
		return fmt.Sprintf("%d 秒", sec)
	}
	if sec <= 5400 {
		mins := (sec + 30) / 60
		if mins < 1 {
			mins = 1
		}
		return fmt.Sprintf("%d 分钟", mins)
	}
	return fmt.Sprintf("%.1f 小时", float64(sec)/3600.0)
}

func formatRate(bytesDone int64, d time.Duration) string {
	if bytesDone <= 0 || d <= 0 {
		return "—"
	}
	sec := d.Seconds()
	if sec < 0.5 {
		sec = 0.5
	}
	bps := int64(float64(bytesDone) / sec)
	if bps <= 0 {
		return "—"
	}
	return humanBytes(bps) + "/s"
}

func (d *Downloader) loadCandidates(ctx context.Context, limit int) []remoteItem {
	dc := d.snapshotSettings()
	return d.candidates(ctx, dc, false, limit)
}

func (d *Downloader) snapshotSettings() *downloadContext {
	dc := &downloadContext{layout: "ym", verify: true, minFreeGB: 20, threads: 16, http: d.client, urlOf: d.urlResolver}
	if d.store == nil {
		return dc
	}
	all, err := d.store.All(context.Background())
	if err != nil {
		return dc
	}
	dc.album = settingString(all["download_album"])
	dc.dateFrom = settingString(all["download_date_from"])
	dc.dateTo = settingString(all["download_date_to"])
	dc.window = settingString(all["download_window"])
	dc.layout = settingString(all["download_layout"])
	if dc.layout != "ym" && dc.layout != "album" && dc.layout != "flat" {
		dc.layout = "ym"
	}
	dc.verify = settingBool(all["download_verify_sha1"], true)
	dc.minFreeGB = settingInt(all["download_min_free_gb"], 20)
	if dc.minFreeGB < 0 {
		dc.minFreeGB = 0
	}
	dc.threads = settingInt(all["download_threads"], 16)
	if dc.threads < 1 {
		dc.threads = 1
	} else if dc.threads > 16 {
		dc.threads = 16
	}
	if settingBool(all["proxy_enabled"], true) {
		dc.proxy = strings.TrimSpace(settingString(all["proxy"]))
		dc.http = proxyHTTPClient(dc.proxy, d.client)
	}
	return dc
}

func (d *Downloader) urlResolver(ctx context.Context, mediaKey string) (string, error) {
	if d.gpmcURLs == nil {
		return "", nil
	}
	return d.gpmcURLs(ctx, mediaKey)
}

func settingString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func settingBool(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	}
	return def
}

func settingInt(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func truncateErr(s string) string {
	if len(s) <= 500 {
		return s
	}
	return s[:500]
}

// diagnoseRejectedUnit performs a lightweight local check on files rejected by
// Google Photos so the UI shows an actionable reason without touching the file.
func diagnoseRejectedUnit(libraryRoot string, rels []string) string {
	const maxCheckBytes = 32 << 20
	for _, rel := range rels {
		full := filepath.Join(libraryRoot, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if info.Size() == 0 {
			return "空文件（0 B），已自动跳过"
		}
		if info.Size() > maxCheckBytes {
			continue
		}
		ext := strings.ToLower(filepath.Ext(full))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			continue
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		switch ext {
		case ".png":
			if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
				return "疑似文件损坏（Google 拒收），已自动跳过"
			}
		case ".jpg", ".jpeg":
			if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
				return "疑似文件损坏（Google 拒收），已自动跳过"
			}
		}
	}
	return "Google 拒收（文件可能已损坏或格式不支持），已自动跳过"
}

func (d *Downloader) alreadyDownloaded(ctx context.Context, it remoteItem) bool {
	var exists int
	if err := d.reader.QueryRowContext(ctx, "SELECT 1 FROM download_ledger WHERE media_key=?", it.mediaKey).Scan(&exists); err == nil && exists == 1 {
		return true
	}
	if it.sha1 != "" {
		if err := d.reader.QueryRowContext(ctx, "SELECT 1 FROM download_ledger WHERE sha1=?", it.sha1).Scan(&exists); err == nil && exists == 1 {
			return true
		}
	}
	return false
}

func (d *Downloader) downloadOne(ctx context.Context, it remoteItem, dc *downloadContext) error {
	return d.downloadOneWithOptions(ctx, it, dc, false, nil)
}

func (d *Downloader) downloadOneWithProgress(ctx context.Context, it remoteItem, dc *downloadContext, onProg func(float64, int64)) error {
	return d.downloadOneWithOptions(ctx, it, dc, false, onProg)
}

func (d *Downloader) downloadOneWithOptions(ctx context.Context, it remoteItem, dc *downloadContext, refreshURL bool, onProg func(float64, int64)) error {
	url := it.url
	if refreshURL || url == "" {
		resolved, err := d.urlOfWithRefresh(ctx, it.mediaKey, dc, refreshURL)
		if err != nil {
			return err
		}
		url = resolved
	}
	if url == "" {
		return errors.New("云端项没有下载地址")
	}
	if err := os.MkdirAll(d.env.DownloadDir, 0o755); err != nil {
		return err
	}
	rel, folderTarget := dc.targetPath(it, it.contentDigest(), d.env.DownloadDir, strings.Trim(d.env.DownloadMount, "/"))
	targetDir := filepath.Dir(folderTarget)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	staging := filepath.Join(targetDir, PartialFileName(it.mediaKey))
	unlock, lockErr := d.lockDownloadKey(staging)
	if lockErr != nil {
		return fmt.Errorf("无法获取下载锁：%s：%w", it.filename, lockErr)
	}
	defer unlock()
	offset, knownTotal := d.prepareDownloadPartial(ctx, it, staging, rel)
	actual, err := d.fetchRemoteResume(ctx, url, staging, it.size, knownTotal, dc.http, onProg, func(total int64) {
		if total > 0 {
			knownTotal = total
			d.upsertDownloadPartial(ctx, downloadPartial{
				mediaKey: it.mediaKey, targetRel: rel, expectedSize: total, downloaded: offset,
			})
		}
	}, func(written int64) {
		d.upsertDownloadPartial(ctx, downloadPartial{
			mediaKey: it.mediaKey, targetRel: rel, expectedSize: knownTotal, downloaded: written,
		})
	})
	if err != nil {
		if actual > 0 {
			d.upsertDownloadPartial(ctx, downloadPartial{
				mediaKey: it.mediaKey, targetRel: rel, expectedSize: knownTotal, downloaded: actual,
			})
		} else {
			d.deleteDownloadPartial(ctx, it.mediaKey)
		}
		return err
	}
	digest := ""
	if dc.verify {
		digest, err = fileSHA1(staging)
		if err != nil {
			_ = os.Remove(staging)
			d.deleteDownloadPartial(ctx, it.mediaKey)
			return err
		}
		// Google Storage Saver may re-encode/re-mux the original bytes; a SHA1
		// mismatch alone is not an error for fresh downloads. The 416 shortcut
		// now goes through the same verify path, and stale partials are guarded
		// by target_rel, Content-Range validation, and per-key locking.
	} else {
		digest = it.sha1
	}
	d.linkMu.Lock()
	rel, target := dc.targetPath(it, it.contentDigest(), d.env.DownloadDir, strings.Trim(d.env.DownloadMount, "/"))
	linkErr := os.Link(staging, target)
	d.linkMu.Unlock()
	if linkErr != nil {
		// Preserve the completed partial so a retry can relink without redownloading.
		d.upsertDownloadPartial(ctx, downloadPartial{
			mediaKey: it.mediaKey, targetRel: rel, expectedSize: actual, downloaded: actual,
		})
		if os.IsExist(linkErr) {
			return errors.New("目标文件已存在，拒绝覆盖")
		}
		return fmt.Errorf("写入目标失败（拒绝覆盖）: %w", linkErr)
	}
	_ = os.Remove(staging)
	d.deleteDownloadPartial(ctx, it.mediaKey)
	if it.takenAt > 0 {
		t := time.Unix(it.takenAt, 0)
		_ = os.Chtimes(target, t, t)
	}
	key := digest
	if key == "" {
		key = "mk:" + it.mediaKey
	}
	_, _ = d.writer.ExecContext(ctx, "INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at) VALUES (?,?,?,?,?,datetime('now')) ON CONFLICT(sha1) DO UPDATE SET media_key=excluded.media_key, rel=excluded.rel, size=excluded.size",
		key, it.mediaKey, it.filename, rel, actual)
	if it.sha1 != "" && it.sha1 != key {
		_, _ = d.writer.ExecContext(ctx, "INSERT INTO download_ledger (sha1, media_key, filename, rel, size, created_at) VALUES (?,?,?,?,?,datetime('now')) ON CONFLICT(sha1) DO UPDATE SET media_key=excluded.media_key, rel=excluded.rel, size=excluded.size",
			it.sha1, it.mediaKey, it.filename, rel, actual)
	}
	_, _ = d.writer.ExecContext(ctx, "UPDATE remote_assets SET download_status='done', local_rel=? WHERE media_key=?", rel, it.mediaKey)
	// Record downloaded asset with source='google_download' to close any anti-loop checks.
	nowStr := time.Now().UTC().Format(time.RFC3339)
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(target), "."))
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." {
		dir = ""
	}
	kind := "photo"
	switch ext {
	case "mp4", "mov", "m4v", "avi", "mkv", "webm", "3gp", "mts", "m2ts":
		kind = "video"
	case "dng", "nef", "cr2", "cr3", "arw", "raf", "orf", "rw2", "pef", "srw":
		kind = "raw"
	}
	_, _ = d.writer.ExecContext(ctx,
		"INSERT OR IGNORE INTO assets (rel, dir, name, ext, kind, size, mtime_ns, sha1, hash, status, reason, media_key, source, first_seen_at, updated_at) VALUES (?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),'remote_duplicate','downloaded',?,'google_download',?,?)",
		rel, dir, filepath.Base(target), ext, kind, actual, time.Now().UnixNano(), digest, digest, it.mediaKey, nowStr, nowStr)
	return nil
}

func (it remoteItem) contentDigest() string {
	if it.sha1 != "" {
		return it.sha1
	}
	sum := sha256.Sum256([]byte(it.mediaKey))
	return hex.EncodeToString(sum[:6])
}

func (it remoteItem) mediaKeySafe() string {
	return safeMediaKey(it.mediaKey)
}

func (d *Downloader) Pause() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != Running {
		return errors.New("下载任务未在运行")
	}
	d.state = Paused
	d.pausedAt = time.Now()
	if d.speedWin != nil {
		d.speedWin.Reset()
	}
	return nil
}

func (d *Downloader) Resume() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != Paused {
		return errors.New("下载任务未暂停")
	}
	if !d.pausedAt.IsZero() {
		if !d.pausedByWindow || d.windowPausedAt.IsZero() {
			d.pausedTotal += time.Since(d.pausedAt)
		} else if d.pausedAt.Before(d.windowPausedAt) {
			d.pausedTotal += d.windowPausedAt.Sub(d.pausedAt)
		}
		d.pausedAt = time.Time{}
	}
	if d.speedWin != nil {
		d.speedWin.Reset()
	}
	d.state = Running
	return nil
}

func (d *Downloader) Stop() error {
	return d.stopWithReason("")
}

// StopForShutdown stops the run because the container is stopping. The run is
// recorded as interrupted (not "stopped by user") and no email is sent.
func (d *Downloader) StopForShutdown(reason string) error {
	return d.stopWithReason(reason)
}

func (d *Downloader) stopWithReason(reason string) error {
	d.mu.Lock()
	if d.state == Idle {
		d.mu.Unlock()
		return errors.New("没有正在进行的下载任务")
	}
	d.state = Stopping
	d.stopReason = reason
	if d.cancel != nil {
		d.cancel()
	}
	d.mu.Unlock()
	return nil
}

// StatusPayload returns the runtime downloader view for /api/download & /api/overview.
func (d *Downloader) StatusPayload(ctx context.Context) map[string]any {
	d.mu.Lock()
	state := string(d.state)
	active := d.state != Idle
	runID := d.runID
	runMode := d.mode
	pausedWin := d.pausedByWindow
	stopReason := d.stopReason
	started := d.startedAt
	pausedAt := d.pausedAt
	windowPausedAt := d.windowPausedAt
	pausedTotal := d.pausedTotal
	speedWin := d.speedWin
	curState := d.state
	done := d.done
	suc := d.succeeded
	skp := d.skipped
	fai := d.failed
	total := d.total
	bd := d.bytesDone
	bt := d.bytesTotal
	threads := d.threads
	if threads <= 0 {
		threads = 16
	}
	var inflightBD int64
	for _, sl := range d.slots {
		if sl.active && sl.bytesDone > 0 {
			inflightBD += sl.bytesDone
		}
	}
	effBD := bd + inflightBD
	if bt > 0 && effBD > bt {
		effBD = bt
	}
	keepEmpty := d.state == Running || d.state == Paused
	inf := serializeSlots(d.slots, keepEmpty)
	d.mu.Unlock()
	elapsedSec := effectiveElapsed(started, pausedAt, windowPausedAt, pausedTotal, curState == Paused).Seconds()
	var speed, eta float64
	if curState == Running && !started.IsZero() {
		avgRate, avgETA := speedAndETA(elapsedSec, effBD, bt, done, total)
		if runMode == "real" && speedWin != nil {
			liveRate := speedWin.Rate()
			speed = liveRate
			if liveRate > 0 && bt > effBD {
				eta = float64(bt-effBD) / liveRate
			} else if avgRate > 0 && elapsedSec >= 3.0 {
				eta = avgETA
			}
		} else {
			speed, eta = avgRate, avgETA
		}
	}
	out := map[string]any{
		"state": state, "active": active, "paused_by_window": pausedWin,
		"stop_reason": stopReason, "speed_bps": speed, "threads": threads,
		"inflight": inf,
	}
	if active && !started.IsZero() {
		out["elapsed_sec"] = int64(elapsedSec)
	}
	if eta > 0 {
		out["eta_seconds"] = int64(eta)
	}
	if active {
		out["run"] = map[string]any{
			"id":          runID,
			"mode":        runMode,
			"status":      state,
			"total":       total,
			"processed":   done,
			"succeeded":   suc,
			"skipped":     skp,
			"failed":      fai,
			"bytes_total": bt,
			"bytes_done":  effBD,
			"stop_reason": stopReason,
			"started_at":  started.UTC().Format(time.RFC3339),
		}
	} else {
		runs := d.Runs(ctx, 1)
		if len(runs) > 0 {
			out["run"] = runs[0]
		}
	}
	return out
}

// Runs returns the latest download run history rows, overlaying live in-memory counters for the active run.
func (d *Downloader) Runs(ctx context.Context, limit int) []map[string]any {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	d.mu.Lock()
	active := d.state != Idle
	activeRunID := d.runID
	liveDone, liveSuc, liveSkp, liveFai := d.done, d.succeeded, d.skipped, d.failed
	liveBD, liveBT, liveTot := d.bytesDone, d.bytesTotal, d.total
	d.mu.Unlock()

	rows, err := d.reader.QueryContext(ctx,
		"SELECT id, mode, status, COALESCE(filter,''), total, processed, succeeded, skipped, failed, bytes_total, bytes_done, COALESCE(stop_reason,''), started_at, COALESCE(finished_at,'') FROM download_runs ORDER BY id DESC LIMIT ?",
		limit)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, total, processed, succeeded, skipped, failed, bt, bd int64
		var mode, status, filter, stopReason, startedAt, finishedAt string
		if rows.Scan(&id, &mode, &status, &filter, &total, &processed, &succeeded, &skipped, &failed, &bt, &bd, &stopReason, &startedAt, &finishedAt) == nil {
			if active && id == activeRunID {
				processed, succeeded, skipped, failed = liveDone, liveSuc, liveSkp, liveFai
				bd = liveBD
				if liveTot > 0 {
					total = liveTot
				}
				if liveBT > 0 {
					bt = liveBT
				}
			}
			out = append(out, map[string]any{
				"id": id, "mode": mode, "status": status, "filter": filter,
				"total": total, "processed": processed, "succeeded": succeeded, "skipped": skipped, "failed": failed,
				"bytes_total": bt, "bytes_done": bd, "stop_reason": stopReason,
				"started_at": startedAt, "finished_at": finishedAt,
			})
		}
	}
	return out
}

// Failures returns the failed items for one download run.
func (d *Downloader) Failures(ctx context.Context, runID int64) []map[string]any {
	rows, err := d.reader.QueryContext(ctx,
		"SELECT media_key, COALESCE(filename,''), COALESCE(error,''), COALESCE(error_class,''), attempts FROM download_items WHERE run_id=? AND status='failed' ORDER BY id LIMIT 100",
		runID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var mk, filename, errMsg, errCls string
		var attempts int
		if rows.Scan(&mk, &filename, &errMsg, &errCls, &attempts) == nil {
			out = append(out, map[string]any{"media_key": mk, "filename": filename, "error": errMsg, "error_class": errCls, "attempts": attempts})
		}
	}
	return out
}

func effectiveElapsed(started, pausedAt, windowPausedAt time.Time, pausedTotal time.Duration, paused bool) time.Duration {
	if started.IsZero() {
		return 0
	}
	end := time.Now()
	var activePauseStart time.Time
	if paused && !pausedAt.IsZero() {
		activePauseStart = pausedAt
	}
	if !windowPausedAt.IsZero() && (activePauseStart.IsZero() || windowPausedAt.Before(activePauseStart)) {
		activePauseStart = windowPausedAt
	}
	if !activePauseStart.IsZero() && activePauseStart.Before(end) {
		end = activePauseStart
	}
	d := end.Sub(started) - pausedTotal
	if d < 0 {
		return 0
	}
	return d
}

func speedAndETA(elapsed float64, bd, bt, done, total int64) (rate, eta float64) {
	if elapsed <= 0 {
		return 0, 0
	}
	rate = float64(bd) / elapsed
	if elapsed >= 3.0 {
		if rate > 0 && bt > bd {
			eta = float64(bt-bd) / rate
		} else if done > 0 && total > done {
			itemRate := float64(done) / elapsed
			eta = float64(total-done) / itemRate
		}
	}
	return rate, eta
}

// lockDownloadKey locks the staging key across goroutines and processes using
// 64 fixed bucketed lock files under WorkDir so user download folders stay clean.
func (d *Downloader) lockDownloadKey(staging string) (func(), error) {
	if d == nil || staging == "" {
		return func() {}, nil
	}
	lockDir := filepath.Join(os.TempDir(), "gotohp-dl-locks")
	if strings.TrimSpace(d.env.WorkDir) != "" {
		lockDir = filepath.Join(d.env.WorkDir, "locks")
	}
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(staging))
	lockPath := filepath.Join(lockDir, fmt.Sprintf("dl-%02x.lock", sum[0]%64))
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	}, nil
}
