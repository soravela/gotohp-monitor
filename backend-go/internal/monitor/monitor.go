package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gotohp-monitor/internal/catalog"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/logs"
	"gotohp-monitor/internal/paths"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/synofoto"
)

type State string

// minVisibleRefresh keeps the "正在刷新…" state on screen long enough that a
// fast refresh does not look like an unresponsive click.
const minVisibleRefresh = 700 * time.Millisecond

const (
	Idle       State = "idle"
	Prep       State = "prep"
	SHA1       State = "sha1"
	SyncSyno   State = "sync_syno"
	SyncRemote State = "sync_remote"
	Reconcile  State = "reconcile"
)

type Trigger struct {
	Kind   string // manual | watch | scope-rehash | gphotos | synofoto
	Reason string
}

// Monitor is the single serialized generation worker driving every index refresh.
type Monitor struct {
	env        config.Env
	writer     *sql.DB
	reader     *sql.DB
	hub        *hub.Hub
	log        *logs.Logger
	mu         sync.Mutex
	active     bool
	cancel     context.CancelFunc
	pending    []Trigger
	waiters    []chan error
	lastDoneAt time.Time
	syno       *synofoto.Client
	reconciler func(context.Context) error
	onDone     func()
	configCh   chan struct{}
}

func New(env config.Env, writer, reader *sql.DB, h *hub.Hub) *Monitor {
	return &Monitor{
		env: env, writer: writer, reader: reader, hub: h,
		configCh: make(chan struct{}, 1),
	}
}

// NotifyConfigChanged wakes Watch immediately so updated intervals take effect in real time.
func (m *Monitor) NotifyConfigChanged() {
	if m == nil || m.configCh == nil {
		return
	}
	select {
	case m.configCh <- struct{}{}:
	default:
	}
}

// SetLogger attaches the shared logger for surfacing DSM/scan diagnostics.
func (m *Monitor) SetLogger(l *logs.Logger) {
	m.mu.Lock()
	m.log = l
	m.mu.Unlock()
}

// SetReconciler attaches the unified gphotos.Reconcile callback.
func (m *Monitor) SetReconciler(fn func(context.Context) error) {
	m.mu.Lock()
	m.reconciler = fn
	m.mu.Unlock()
}

// SetSynoClient attaches the DSM client used by the syno phase (nil disables DSM sync).
func (m *Monitor) SetSynoClient(c *synofoto.Client) {
	m.mu.Lock()
	m.syno = c
	m.mu.Unlock()
}

// SetOnDone registers a callback invoked after every completed generation.
func (m *Monitor) SetOnDone(fn func()) {
	m.mu.Lock()
	m.onDone = fn
	m.mu.Unlock()
}

// Trigger enqueues a refresh; a running generation absorbs the request instead
// of restarting (no "task keeps restarting").
func (m *Monitor) Trigger(t Trigger) {
	m.mu.Lock()
	m.pending = append(m.pending, t)
	if !m.active {
		m.active = true
		go m.loop()
	}
	m.mu.Unlock()
}

// TriggerAndWait enqueues a refresh and waits until the generation draining it completes (or ctx cancels).
func (m *Monitor) TriggerAndWait(ctx context.Context, t Trigger) error {
	ch := make(chan error, 1)
	m.mu.Lock()
	m.pending = append(m.pending, t)
	m.waiters = append(m.waiters, ch)
	if !m.active {
		m.active = true
		go m.loop()
	}
	m.mu.Unlock()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// LastCompletedAt returns when the latest monitor generation finished.
func (m *Monitor) LastCompletedAt() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastDoneAt
}

func (m *Monitor) Cancel() {
	m.mu.Lock()
	if m.cancel != nil {
		m.cancel()
	}
	m.pending = nil
	m.mu.Unlock()
}

func (m *Monitor) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// ResetCompletedAt forgets the last successful scan time. A factory reset
// empties the database, so a stale timestamp must not make the wiped index
// look "fresh" to the pre-transfer check.
func (m *Monitor) ResetCompletedAt() {
	m.mu.Lock()
	m.lastDoneAt = time.Time{}
	m.mu.Unlock()
}

func finishWaiters(ws []chan error, err error) {
	for _, ch := range ws {
		if err != nil {
			ch <- err
		}
		close(ch)
	}
}

func (m *Monitor) loop() {
	for {
		m.mu.Lock()
		if len(m.pending) == 0 {
			m.active = false
			ws := m.waiters
			m.waiters = nil
			m.mu.Unlock()
			finishWaiters(ws, context.Canceled)
			return
		}
		batch := m.pending
		m.pending = nil
		ctx, cancel := context.WithCancel(context.Background())
		m.cancel = cancel
		m.mu.Unlock()

		runErr := m.run(ctx, batch)
		cancel()

		m.mu.Lock()
		m.cancel = nil
		if len(m.pending) == 0 {
			m.active = false
			if runErr == nil {
				m.lastDoneAt = time.Now()
			}
			ws := m.waiters
			m.waiters = nil
			m.mu.Unlock()
			finishWaiters(ws, runErr)
			return
		}
		m.mu.Unlock()
	}
}

func (m *Monitor) logger() *logs.Logger {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.log
}

func (m *Monitor) run(ctx context.Context, triggers []Trigger) error {
	kind := "manual"
	for _, t := range triggers {
		kind = t.Kind
	}
	started := time.Now()
	startedStr := started.UTC().Format(time.RFC3339)
	setProg := func(p hub.Progress) {
		if ctx.Err() != nil {
			return
		}
		m.hub.SetProgress(p)
	}
	cancelExit := func() error {
		m.hub.SetProgress(hub.Progress{Kind: "index", Phase: "idle", Running: false, StartedAt: startedStr})
		if l := m.logger(); l != nil {
			l.Info(context.Background(), "synofoto", "已取消索引扫描")
		}
		return ctx.Err()
	}
	setProg(hub.Progress{
		Kind: "index", Phase: "items", Running: true, StartedAt: startedStr, Cancelable: true,
	})

	// 1) Scan all local media formats on disk (mounts concurrently, including FromGoogle).
	var lastScanEmit time.Time
	assets, err := catalog.ScanWithProgress(ctx, m.env.LibraryRoot, "", true, func(n int64) {
		if ctx.Err() == nil && time.Since(lastScanEmit) >= 100*time.Millisecond {
			lastScanEmit = time.Now()
			setProg(hub.Progress{
				Kind: "index", Phase: "items", Running: true, Done: n, Total: n,
				StartedAt: startedStr, Cancelable: true,
			})
		}
	})
	if err != nil {
		if ctx.Err() != nil {
			return cancelExit()
		}
		if l := m.logger(); l != nil {
			l.Error(ctx, "synofoto", "扫描本地图库失败："+err.Error())
		}
		m.hub.SetProgress(hub.Progress{
			Kind: "index", Phase: "error", Running: false, StartedAt: startedStr, Error: err.Error(),
		})
		return err
	}
	if ctx.Err() != nil {
		return cancelExit()
	}
	targets, syncStats, err := catalog.SyncScannedRowsDetailed(ctx, m.writer, m.reader, assets, "")
	if err != nil {
		if ctx.Err() != nil {
			return cancelExit()
		}
		if l := m.logger(); l != nil {
			l.Error(ctx, "synofoto", "同步图库目录记录失败："+err.Error())
		}
		m.hub.SetProgress(hub.Progress{
			Kind: "index", Phase: "error", Running: false, StartedAt: startedStr, Error: err.Error(),
		})
		return err
	}
	if ctx.Err() != nil {
		return cancelExit()
	}
	deletedCount := syncStats.Deleted
	scannedFiles := int64(len(assets))

	// 2) Run DSM Photos metadata & album sync in parallel with local SHA1 hashing.
	setProg(hub.Progress{
		Kind: "index", Phase: "items", Running: true, Done: scannedFiles, Total: scannedFiles,
		StartedAt: startedStr, Cancelable: true,
	})
	var synoWG sync.WaitGroup
	synoWG.Add(1)
	go func() {
		defer synoWG.Done()
		if err := m.syncSyno(ctx, scannedFiles, startedStr, len(targets) == 0); err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				if l := m.logger(); l != nil && !strings.Contains(err.Error(), "未配置") {
					l.Warn(ctx, "synofoto", "群晖 Photos 元数据同步失败（已保留磁盘索引）："+err.Error())
				}
			}
			if len(targets) == 0 && ctx.Err() == nil {
				setProg(hub.Progress{
					Kind: "index", Phase: "items", Running: true, Done: scannedFiles, Total: scannedFiles,
					StartedAt: startedStr, Cancelable: true,
				})
			}
		}
	}()

	// 3) SHA1 hashing for unhashed / modified assets.
	assetMap := make(map[string]catalog.Asset, len(assets))
	for _, a := range assets {
		assetMap[a.Rel] = a
	}
	var totalBytes int64
	for _, a := range targets {
		totalBytes += a.Size
	}
	total := int64(len(targets))
	done, doneBytes := int64(0), int64(0)
	startTime := time.Now()
	if total > 0 {
		if ctx.Err() != nil {
			synoWG.Wait()
			return cancelExit()
		}
		setProg(hub.Progress{
			Kind: "index", Phase: "sha1", Running: true, Total: total,
			BytesTotal: totalBytes, StartedAt: startedStr, Cancelable: true,
		})
		results := catalog.HashAssets(ctx, m.env.LibraryRoot, targets, 0)
		onProgress := func(r catalog.HashResult) {
			done++
			doneBytes += assetMap[r.Rel].Size
			if ctx.Err() != nil {
				return
			}
			elapsed := time.Since(startTime).Seconds()
			rate, eta := 0.0, 0.0
			if elapsed > 0 {
				rate = float64(doneBytes) / elapsed
				if elapsed >= 2.0 && rate > 0 && totalBytes > doneBytes {
					eta = float64(totalBytes-doneBytes) / rate
				}
			}
			setProg(hub.Progress{
				Kind: "index", Phase: "sha1", Running: true, Done: done, Total: total,
				BytesDone: doneBytes, BytesTotal: totalBytes, Rate: rate, SpeedBPS: rate,
				ETASec: eta, StartedAt: startedStr, Cancelable: true,
			})
		}
		if _, err := catalog.BatchUpsert(m.writer, results, 200, assetMap, onProgress); err != nil {
			synoWG.Wait()
			if ctx.Err() != nil {
				return cancelExit()
			}
			m.hub.SetProgress(hub.Progress{
				Kind: "index", Phase: "error", Running: false, StartedAt: startedStr, Error: err.Error(),
			})
			return err
		}
	}
	synoWG.Wait()
	if ctx.Err() != nil {
		return cancelExit()
	}

	// 4) Live Photo pairing & local SHA1 dedupe (skip full-table passes on no-op scans).
	changed := len(targets) > 0 || syncStats.New > 0 || syncStats.Modified > 0 || syncStats.Restored > 0 || syncStats.Deleted > 0
	if changed {
		if ctx.Err() != nil {
			return cancelExit()
		}
		setProg(hub.Progress{
			Kind: "index", Phase: "live", Running: true, Done: scannedFiles, Total: scannedFiles,
			StartedAt: startedStr, Cancelable: false,
		})
		_, _ = catalog.PairLivePhotos(ctx, m.writer)

		if ctx.Err() != nil {
			return cancelExit()
		}
		setProg(hub.Progress{
			Kind: "index", Phase: "dedupe", Running: true, Done: scannedFiles, Total: scannedFiles,
			StartedAt: startedStr, Cancelable: false,
		})
		psettings := m.pipelineSettings(ctx)
		_, _ = catalog.DedupeLocalScoped(ctx, m.writer, paths.Clean(psettings.UploadInclude), paths.Clean(psettings.UploadExclude))
	}

	if ctx.Err() != nil {
		return cancelExit()
	}
	// 5) Unified remote/local reconcile + snapshot invalidation.
	setProg(hub.Progress{
		Kind: "index", Phase: "reconcile", Running: true, Done: scannedFiles, Total: scannedFiles,
		StartedAt: startedStr, Cancelable: false,
	})
	m.mu.Lock()
	rec := m.reconciler
	m.mu.Unlock()
	if rec != nil {
		if err := rec(ctx); err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				if l := m.logger(); l != nil {
					l.Warn(ctx, "monitor", "双向对账失败："+err.Error())
				}
			}
		}
	}
	if ctx.Err() != nil {
		return cancelExit()
	}

	if l := m.logger(); l != nil && (len(targets) > 0 || deletedCount > 0 || kind == "manual" || kind == "synofoto") {
		l.Info(ctx, "synofoto", fmt.Sprintf("索引完成：磁盘 %d 个文件，计算校验 %d，下线 %d",
			scannedFiles, len(targets), deletedCount))
	}

	m.hub.Update(func(snap *hub.CatalogSnapshot) {
		snap.BuiltAt = time.Now()
		snap.LocalCount = int(scannedFiles)
	})
	if elapsed := time.Since(started); elapsed < minVisibleRefresh {
		select {
		case <-time.After(minVisibleRefresh - elapsed):
		case <-ctx.Done():
			return cancelExit()
		}
	}
	if ctx.Err() != nil {
		return cancelExit()
	}
	// Only a scan that ran to the end counts as "indexed". A canceled scan
	// has already written most rows, so row counts alone cannot tell the two
	// apart; this marker can.
	if _, err := m.writer.ExecContext(context.Background(),
		"INSERT INTO settings (key, value, updated_at) VALUES ('index_state', 'completed', ?) "+
			"ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		if l := m.logger(); l != nil {
			l.Warn(context.Background(), "monitor", "记录索引状态失败："+err.Error())
		}
	}
	m.hub.SetProgress(hub.Progress{
		Kind: "index", Phase: "done", Running: false, Done: scannedFiles, Total: scannedFiles,
		StartedAt: startedStr, FinishedAt: time.Now().UTC().Format(time.RFC3339), Cancelable: false,
	})
	m.mu.Lock()
	onDone := m.onDone
	m.mu.Unlock()
	if onDone != nil {
		onDone()
	}
	return nil
}

// syncSyno pulls DSM Photos metadata (syno_item_id, cache_key, taken_at) and albums,
// only writing changed metadata rows back to SQLite.
func (m *Monitor) syncSyno(ctx context.Context, scannedFiles int64, startedStr string, emitProgress bool) error {
	m.mu.Lock()
	client := m.syno
	m.mu.Unlock()
	if client == nil {
		return fmt.Errorf("未配置群晖 Photos")
	}
	if err := client.LoadFolderCache(ctx); err != nil {
		_ = err // cold start: resolveFolders populates the persistent cache
	}
	items, err := client.FetchItems(ctx, 5000)
	if err != nil {
		return err
	}

	type curMeta struct {
		id       int64
		cacheKey string
		takenAt  int64
	}
	existing := make(map[string]curMeta, len(items))
	if rows, qerr := m.reader.QueryContext(ctx, "SELECT rel, COALESCE(syno_item_id,0), COALESCE(syno_cache_key,''), COALESCE(taken_at,0) FROM assets WHERE deleted_at IS NULL"); qerr == nil {
		for rows.Next() {
			var rel string
			var cm curMeta
			if rows.Scan(&rel, &cm.id, &cm.cacheKey, &cm.takenAt) == nil {
				existing[rel] = cm
			}
		}
		_ = rows.Close()
	}

	var dirty []synofoto.Item
	for _, item := range items {
		if item.Rel == "" {
			continue
		}
		cur, ok := existing[item.Rel]
		if !ok {
			continue
		}
		wantTaken := cur.takenAt
		if item.Time != 0 {
			wantTaken = item.Time
		}
		if cur.id == item.ID && cur.cacheKey == strings.TrimSpace(item.CacheKey) && cur.takenAt == wantTaken {
			continue
		}
		dirty = append(dirty, item)
	}

	if len(dirty) > 0 {
		stamp := time.Now().UTC().Format(time.RFC3339)
		tx, err := m.writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, "UPDATE assets SET syno_item_id=?, syno_cache_key=?, taken_at=COALESCE(NULLIF(?,0), taken_at), updated_at=? WHERE rel=?")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, item := range dirty {
			if _, err := stmt.ExecContext(ctx, item.ID, nullableStr(item.CacheKey), item.Time, stamp, item.Rel); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if emitProgress && ctx.Err() == nil {
		m.hub.SetProgress(hub.Progress{
			Kind: "index", Phase: "albums", Running: true, Done: scannedFiles, Total: scannedFiles,
			StartedAt: startedStr, Cancelable: true,
		})
	}
	if _, err := client.SyncAlbums(ctx); err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			if l := m.logger(); l != nil {
				l.Warn(ctx, "synofoto", "相册同步异常："+err.Error())
			}
		}
	}
	return nil
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func (m *Monitor) watchPolicy(ctx context.Context) (bool, time.Duration) {
	return m.watchPolicyAt(ctx, time.Now())
}

func (m *Monitor) watchPolicyAt(ctx context.Context, now time.Time) (bool, time.Duration) {
	if m.reader == nil {
		return true, 30 * time.Second
	}
	rows, err := m.reader.QueryContext(ctx,
		"SELECT key, value FROM settings WHERE key IN ('syno_watch','syno_watch_interval_sec','auto_upload','upload_window')")
	if err != nil {
		return true, 30 * time.Second
	}
	defer rows.Close()
	vals := map[string]any{}
	for rows.Next() {
		var k, raw string
		if rows.Scan(&k, &raw) == nil {
			var v any
			if json.Unmarshal([]byte(raw), &v) == nil {
				vals[k] = v
			} else {
				vals[k] = raw
			}
		}
	}
	autoUpload := boolSetting(vals["auto_upload"], false)
	synoWatch := boolSetting(vals["syno_watch"], true)
	intervalSec := intSetting(vals["syno_watch_interval_sec"], 30)
	if intervalSec < 0 {
		intervalSec = 0
	}
	uploadWindow := strings.TrimSpace(strSetting(vals["upload_window"]))

	if !autoUpload {
		if !synoWatch || intervalSec == 0 {
			return false, 0
		}
		if intervalSec < 10 {
			intervalSec = 10
		} else if intervalSec > 86400 {
			intervalSec = 86400
		}
		return true, time.Duration(intervalSec) * time.Second
	}

	// auto_upload is enabled: if explicit watching is disabled/manual-only and an upload window
	// is configured, skip DSM API polling outside the window so NAS disks can hibernate.
	if (!synoWatch || intervalSec == 0) && uploadWindow != "" && !inClockWindow(uploadWindow, now) {
		return false, 60 * time.Second
	}
	eff := intervalSec
	if eff <= 0 {
		eff = 60
	} else if eff < 10 {
		eff = 10
	} else if eff > 86400 {
		eff = 86400
	}
	return true, time.Duration(eff) * time.Second
}

func intSetting(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(x), "%d", &n); err == nil {
			return n
		}
	}
	return def
}

func strSetting(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func inClockWindow(window string, now time.Time) bool {
	window = strings.TrimSpace(window)
	if window == "" || !strings.Contains(window, "-") {
		return true
	}
	parts := strings.SplitN(window, "-", 2)
	var sh, sm, eh, em int
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[0]), "%d:%d", &sh, &sm); err != nil {
		return true
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[1]), "%d:%d", &eh, &em); err != nil {
		return true
	}
	if sh < 0 || sh > 23 || sm < 0 || sm > 59 || eh < 0 || eh > 23 || em < 0 || em > 59 {
		return true
	}
	start, end := sh*60+sm, eh*60+em
	minutes := now.Hour()*60 + now.Minute()
	if start <= end {
		return minutes >= start && minutes < end
	}
	return minutes >= start || minutes < end
}

func boolSetting(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.TrimSpace(strings.ToLower(x))
		if s == "true" || s == "1" {
			return true
		}
		if s == "false" || s == "0" {
			return false
		}
	}
	return def
}

// pipelineSettings reads upload settings when needed.
func (m *Monitor) pipelineSettings(ctx context.Context) pipeline.Settings {
	rows, err := m.reader.QueryContext(ctx, "SELECT key, value FROM settings")
	if err != nil {
		return pipeline.Settings{UploadInclude: []string{""}, LivePhotos: true, AlbumMode: "root"}
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			values[k] = v
		}
	}
	include := []string{""}
	exclude := []string{}
	if rawEx, hasEx := values["upload_exclude"]; hasEx {
		if parsed := parseJSONList(rawEx); len(parsed) > 0 {
			exclude = parsed
		}
	} else if dm := strings.TrimSpace(m.env.DownloadMount); dm != "" {
		exclude = []string{dm}
	}
	includeVideo := true
	livePhotos := true
	albumMode := "root"
	if raw, ok := values["upload_include"]; ok {
		if parsed := parseJSONList(raw); len(parsed) > 0 {
			include = parsed
		}
	}
	includeVideo = values["include_video"] != "false"
	livePhotos = values["live_photos"] != "false"
	if v := strings.Trim(values["album_mode"], "\""); v != "" {
		albumMode = v
	}
	return pipeline.Settings{
		UploadInclude: include, UploadExclude: exclude,
		IncludeVideo: includeVideo, LivePhotos: livePhotos, AlbumMode: albumMode,
	}
}

func parseJSONList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out []string
	if json.Unmarshal([]byte(raw), &out) == nil {
		return out
	}
	return nil
}

func watchModeWait(client *synofoto.Client, waitDur time.Duration) (string, time.Duration) {
	if client != nil {
		return "synology", waitDur
	}
	// Without Synology API, local directory walks spin disks up; enforce at least 5m interval.
	if waitDur > 0 && waitDur < 5*time.Minute {
		waitDur = 5 * time.Minute
	}
	return "local", waitDur
}

func localWatchFingerprint(ctx context.Context, libraryRoot string) (string, error) {
	root := strings.TrimSpace(libraryRoot)
	if root == "" {
		return "", nil
	}
	var count int64
	var totalSize int64
	var maxMtime int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if p != root && (name == "@eaDir" || name == "#recycle" || name == ".DS_Store" || strings.HasPrefix(name, ".")) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		count++
		totalSize += info.Size()
		if mt := info.ModTime().UnixNano(); mt > maxMtime {
			maxMtime = mt
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("local:%d:%d:%d", count, totalSize, maxMtime), nil
}

// Watch polls for Synology API or local directory changes on the configured interval (or parks silently in manual-only mode).
func (m *Monitor) Watch(ctx context.Context) {
	var timer *time.Timer
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	defer stopTimer()

	var timerCh <-chan time.Time
	scheduleWait := func(d time.Duration) {
		stopTimer()
		if d <= 0 {
			timerCh = nil
			return
		}
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			timer.Reset(d)
		}
		timerCh = timer.C
	}

	var lastMode, lastFP string
	first := true
	enabled0, waitDur := m.watchPolicy(ctx)
	m.mu.Lock()
	initClient := m.syno
	m.mu.Unlock()
	lastMode, waitDur = watchModeWait(initClient, waitDur)
	scheduleWait(waitDur)
	if enabled0 {
		var fp string
		var err error
		if initClient != nil {
			fp, err = initClient.WatchFingerprint(ctx)
		} else {
			fp, err = localWatchFingerprint(ctx, m.env.LibraryRoot)
		}
		if err == nil {
			lastFP = fp
			first = false
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.configCh:
			_, waitDur = m.watchPolicy(ctx)
			m.mu.Lock()
			cfgClient := m.syno
			m.mu.Unlock()
			mode, clampedWait := watchModeWait(cfgClient, waitDur)
			if mode != lastMode {
				lastMode = mode
				lastFP = ""
				first = true
			}
			scheduleWait(clampedWait)
		case <-timerCh:
			enabled, nextDur := m.watchPolicy(ctx)
			m.mu.Lock()
			client := m.syno
			m.mu.Unlock()
			mode, clampedWait := watchModeWait(client, nextDur)
			scheduleWait(clampedWait)
			if mode != lastMode {
				lastMode = mode
				lastFP = ""
				first = true
			}
			if !enabled {
				continue
			}
			var fp string
			var err error
			if client != nil {
				fp, err = client.WatchFingerprint(ctx)
			} else {
				fp, err = localWatchFingerprint(ctx, m.env.LibraryRoot)
			}
			if err != nil {
				continue
			}
			if first {
				lastFP = fp
				first = false
				continue
			}
			if fp != lastFP {
				lastFP = fp
				if mode == "synology" {
					if l := m.logger(); l != nil {
						l.Info(ctx, "synofoto", "检测到群晖照片变动，自动刷新索引")
					}
					m.Trigger(Trigger{Kind: "watch", Reason: "检测到群晖照片变动"})
				} else {
					if l := m.logger(); l != nil {
						l.Info(ctx, "synofoto", "检测到本地图库目录变动，自动刷新索引")
					}
					m.Trigger(Trigger{Kind: "watch", Reason: "检测到本地图库目录变动"})
				}
			}
		}
	}
}
