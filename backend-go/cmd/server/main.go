package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gotohp-monitor/internal/accounts"
	"gotohp-monitor/internal/alerts"
	"gotohp-monitor/internal/auth"
	"gotohp-monitor/internal/catalog"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
	"gotohp-monitor/internal/db"
	"gotohp-monitor/internal/gotohp"
	"gotohp-monitor/internal/gphotos"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/monitor"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/store"
	"gotohp-monitor/internal/synofoto"
	"gotohp-monitor/internal/thumbs"
	"gotohp-monitor/internal/transfer"
)

//go:embed static
var staticFS embed.FS

type server struct {
	env                   config.Env
	pool                  *db.Pool
	auth                  *auth.Manager
	hub                   *hub.Hub
	monitor               *monitor.Monitor
	store                 *store.Store
	uploader              *transfer.Uploader
	downloader            *transfer.Downloader
	gphotos               *gphotos.Client
	services              *Services
	alerts                *alerts.Alerts
	accounts              *accounts.Manager
	thumbCache            *thumbs.Cache
	synoMu                sync.RWMutex
	synoRef               *synofoto.Client
	autoMu                sync.Mutex
	autoUploadIn          int
	autoDownloadIn        int
	uploadCooldownUntil   time.Time
	downloadCooldownUntil time.Time
	preSyncMu             sync.Mutex
	preSyncID             uint64
	preSyncKind           string
	preSyncCancel         context.CancelFunc
	remoteCancelMu        sync.Mutex
	remoteCancelID        uint64
	remoteCancel          context.CancelFunc
	resetting             atomic.Bool
	remoteSyncCfgCh       chan struct{}
	liveMetaMu            sync.Mutex
	liveMetaAt            time.Time
	liveMetaSynoLast      string
	liveMetaReadiness     map[string]any
	key                   []byte
	start                 time.Time
}

func main() {
	env := config.Load()

	// Apply IGNORE_DIRS / MEDIA_*_EXTS before anything scans or builds units.
	catalog.Configure(env)
	key, err := crypto.LoadKey(env.SecretKeyPath())
	if err != nil {
		log.Fatalf("load secret key: %v", err)
	}
	pool, err := db.Init(env.DBPath(), env.BackupDir())
	if err != nil {
		log.Fatalf("init database: %v", err)
	}
	defer pool.Close()

	h := hub.New()
	authMgr := auth.NewManager(env, pool.Writer)
	authMgr.SetReader(pool.Reader)
	s := &server{
		env: env, pool: pool, auth: authMgr,
		hub: h, monitor: monitor.New(env, pool.Writer, pool.Reader, h),
		store:           store.New(env, pool.Writer, pool.Reader, key),
		uploader:        transfer.NewUploader(env, pool.Writer, pool.Reader, h, key),
		downloader:      transfer.NewDownloader(env, pool.Writer, pool.Reader, h),
		gphotos:         gphotos.NewWithKey(env, pool.Writer, pool.Reader, h, key),
		remoteSyncCfgCh: make(chan struct{}, 1),
		key:             key, start: time.Now(),
	}
	s.services = NewServices(env, pool.Writer, pool.Reader, h, key)
	s.gphotos.SetGpmcStore(s.services.store)
	// Download settings (filters/layout/verify/disk threshold) come from the
	// store; download addresses fall back to the gpmc component in real time
	// when the index carries none (Python gphotos_remote.url_of).
	s.downloader.SetStore(s.services.store)
	s.downloader.SetGpmcURLResolver(func(ctx context.Context, mediaKey string) (string, error) {
		if gp := s.gphotos.Gpmc(); gp != nil {
			urls, err := gp.FetchURLs(ctx, []string{mediaKey})
			if err != nil {
				return "", err
			}
			return urls[mediaKey], nil
		}
		return "", nil
	})
	s.downloader.SetGpmcBatchURLResolver(func(ctx context.Context, mediaKeys []string) (map[string]string, error) {
		if gp := s.gphotos.Gpmc(); gp != nil {
			return gp.FetchURLs(ctx, mediaKeys)
		}
		return nil, nil
	})
	if initSettings, serr := s.services.store.All(context.Background()); serr == nil {
		s.uploader.SetSpeedLimitMB(clampInt(intOf(initSettings["upload_speed_limit_mb"], 0), 0, 500))
		s.downloader.SetSpeedLimitMB(clampInt(intOf(initSettings["download_speed_limit_mb"], 0), 0, 500))
	}
	s.alerts = alerts.New(env, s.services.store, s.services.log)
	s.accounts = accounts.New(env, key)
	s.services.SetAccountManager(s.accounts)
	s.monitor.SetLogger(s.services.log)
	s.monitor.SetReconciler(func(ctx context.Context) error {
		_, err := s.gphotos.ReconcileWithProgress(ctx, func(step, total int) {
			cur := s.hub.ProgressOf("index")
			s.hub.SetProgress(hub.Progress{
				Kind: "index", Phase: "reconcile", Running: true,
				Done: cur.Done, Total: cur.Total,
				FoldersDone: int64(step), FoldersTotal: int64(total),
				StartedAt: cur.StartedAt, Cancelable: false,
			})
		})
		return err
	})
	s.uploader.SetStore(s.services.store)
	s.uploader.SetLogger(s.services.log)
	s.uploader.SetAlerts(s.alerts)
	s.uploader.SetCloudReconciler(func(ctx context.Context) error {
		return s.conflictCloudVerify(ctx)
	})
	s.uploader.SetOnChange(func() {
		s.services.Invalidate()
		s.invalidateOverview()
	})
	s.downloader.SetLogger(s.services.log)
	s.downloader.SetAlerts(s.alerts)
	s.downloader.SetOnChange(func() {
		s.services.Invalidate()
		s.invalidateOverview()
	})
	// A finished generation clears the pending-scope flag (R8).
	s.monitor.SetOnDone(func() {
		s.services.ClearScopeDirty()
		s.services.Invalidate()
		s.invalidateOverview()
		if s.uploader.IsActive() {
			snap := s.services.Snapshot(context.Background())
			if n := s.uploader.AppendUnits(snap.Units); n > 0 {
				liveDirtyFlag.Store(true)
			}
		}
	})
	s.thumbCache = thumbs.NewCache(env.WorkDir)
	s.setupSynoClient()
	s.recoverOnStartup(context.Background())
	s.services.log.Info(context.Background(), "system", "GotoHP Monitor "+config.Version+" 启动")

	mux := http.NewServeMux()
	s.routes(mux)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if env.Background {
		go s.monitor.Watch(ctx)
		go s.remoteAutoSyncLoop(ctx)
		go s.autoUploadLoop(ctx)
	}
	go func() { s.cachedOverview() }()
	go s.startOverviewRefresher(ctx)
	go s.startLiveBroadcaster(ctx)

	httpServer := &http.Server{
		Addr: ":8300", Handler: s.withMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("GotoHP Monitor %s listening on %s (db=%s, GOAMD64=v2)", config.Version, httpServer.Addr, env.DBPath())
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	s.resetting.Store(true)
	cancel()
	s.cancelPreSync("")
	s.monitor.Cancel()
	s.cancelRemoteSync()
	const shutdownReason = "上次因容器重启中止"
	_ = s.uploader.StopForShutdown(shutdownReason)
	_ = s.downloader.StopForShutdown(shutdownReason)
	// Stop accepting new requests first so no mutating handler starts while
	// tasks drain; SSE streams are cut by the shutdown context.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)
	drainDeadline := time.Now().Add(6 * time.Second)
	for s.uploader.IsActive() || s.downloader.IsActive() || s.monitor.IsRunning() || s.hub.ProgressOf("remote").Running || s.getPreSyncKind() != "" {
		if time.Now().After(drainDeadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.Println("stopped")
}

// recoverOnStartup reconciles any interrupted tasks, transient item states, or
// orphaned staging/credential temp files left behind by a container stop or crash.
func (s *server) recoverOnStartup(ctx context.Context) {
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	reason := "容器重启或异常停止，任务已安全中断"
	var upRuns, dlRuns, dlItems, upAssets int64

	if tx, err := s.pool.Writer.BeginTx(ctx, nil); err == nil {
		if res, e := tx.ExecContext(ctx,
			"UPDATE runs SET status='interrupted', finished_at=COALESCE(NULLIF(finished_at,''), ?), "+
				"stop_reason=CASE WHEN COALESCE(stop_reason,'')='' THEN ? ELSE stop_reason END "+
				"WHERE status IN ('running','paused','stopping')", nowStr, reason); e == nil {
			upRuns, _ = res.RowsAffected()
		}
		if res, e := tx.ExecContext(ctx,
			"UPDATE download_runs SET status='interrupted', finished_at=COALESCE(NULLIF(finished_at,''), ?), "+
				"stop_reason=CASE WHEN COALESCE(stop_reason,'')='' THEN ? ELSE stop_reason END "+
				"WHERE status IN ('running','paused','stopping')", nowStr, reason); e == nil {
			dlRuns, _ = res.RowsAffected()
		}
		if res, e := tx.ExecContext(ctx,
			"UPDATE remote_assets SET download_status='pending', last_error='' WHERE download_status='downloading'"); e == nil {
			dlItems, _ = res.RowsAffected()
		}
		if res, e := tx.ExecContext(ctx,
			"UPDATE assets SET status='pending' WHERE status='uploading'"); e == nil {
			upAssets, _ = res.RowsAffected()
		}
		_ = tx.Commit()
	}

	tmpKept, tmpRemoved := transfer.CleanupStalePartials(ctx, s.pool.Reader, s.pool.Writer, s.env.DownloadDir)
	credsCleaned := gotohp.CleanOrphanTempCreds(s.env)

	var lpReset int64
	if tx, err := s.pool.Writer.BeginTx(ctx, nil); err == nil {
		res, e := tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO settings (key, value, updated_at) VALUES ('migration_retry_incomplete_live_photos', '1', ?)", nowStr)
		if e == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				if r2, e2 := tx.ExecContext(ctx,
					"UPDATE assets SET status='pending', reason='retry', last_error=NULL, updated_at=? "+
						"WHERE deleted_at IS NULL AND status='skipped' AND ("+
						"last_error LIKE 'Skipped an incomplete Live Photo%' OR last_error LIKE '%Live Photo content identifier%')", nowStr); e2 == nil {
					lpReset, _ = r2.RowsAffected()
				}
			}
		}
		_ = tx.Commit()
	}

	if upRuns+dlRuns+dlItems+upAssets > 0 || tmpRemoved > 0 || tmpKept > 0 || credsCleaned > 0 || lpReset > 0 {
		s.services.Invalidate()
		s.invalidateOverview()
		if s.services != nil && s.services.log != nil {
			s.services.log.Info(ctx, "system", fmt.Sprintf(
				"启动恢复完成：中断上传任务 %d、中断下载任务 %d、重置状态 %d、保留续传临时文件 %d、清理临时文件 %d、恢复不完整 Live Photo 待上传 %d",
				upRuns, dlRuns, dlItems+upAssets, tmpKept, tmpRemoved+credsCleaned, lpReset))
		}
	}
}

func (s *server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if s.env.AuthEnabled && strings.HasPrefix(path, "/api/") && !auth.IsPublic(path) {
			cookie, err := r.Cookie(auth.Cookie)
			if err != nil || !s.auth.ValidSession(cookie.Value) {
				s.json(w, 401, map[string]string{"detail": "需要登录"})
				return
			}
		}
		if strings.HasPrefix(path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) fail(w http.ResponseWriter, err error) {
	s.json(w, http.StatusBadRequest, map[string]string{"detail": err.Error()})
}

func (s *server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/auth/setup", s.handleAuthSetup)
	mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/overview/live", s.handleOverviewLive)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/index/refresh", s.handleIndexRefresh)
	mux.HandleFunc("POST /api/index/cancel", s.handleIndexCancel)
	mux.HandleFunc("POST /api/synofoto/sync", s.handleSynofotoSync)
	mux.HandleFunc("POST /api/synofoto/login", s.handleSynoLogin)
	mux.HandleFunc("POST /api/synofoto/logout", s.handleSynoLogout)
	mux.HandleFunc("POST /api/gphotos/sync", s.handleGphotosSync)
	mux.HandleFunc("POST /api/gphotos/cancel", s.handleGphotosCancel)
	mux.HandleFunc("GET /api/settings", s.handleSettingsGet)
	mux.HandleFunc("PUT /api/settings", s.handleSettingsSet)
	mux.HandleFunc("POST /api/settings", s.handleSettingsSet)
	mux.HandleFunc("GET /api/account", s.handleAccountGet)
	mux.HandleFunc("GET /api/upload", s.handleUploadInfo)
	mux.HandleFunc("POST /api/upload/start", s.handleUploadControl)
	mux.HandleFunc("POST /api/upload/pause", s.handleUploadSimple)
	mux.HandleFunc("POST /api/upload/resume", s.handleUploadSimple)
	mux.HandleFunc("POST /api/upload/stop", s.handleUploadSimple)
	mux.HandleFunc("POST /api/upload/retry-failed", s.handleUploadRetry)
	mux.HandleFunc("GET /api/download", s.handleDownloadInfo)
	mux.HandleFunc("POST /api/download/start", s.handleDownloadControl)
	mux.HandleFunc("POST /api/download/pause", s.handleDownloadSimple)
	mux.HandleFunc("POST /api/download/resume", s.handleDownloadSimple)
	mux.HandleFunc("POST /api/download/stop", s.handleDownloadSimple)
	mux.HandleFunc("POST /api/download/retry-failed", s.handleDownloadRetry)
	mux.HandleFunc("GET /api/sidebar", s.handleSidebar)
	mux.HandleFunc("POST /api/assets/", s.handleAssetStatus)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("GET /api/logs/export", s.handleLogsExport)
	mux.HandleFunc("POST /api/logs/clear", s.handleLogsClear)
	mux.HandleFunc("GET /api/upload/runs/{id}/failures", s.handleUploadRunFailures)
	mux.HandleFunc("GET /api/download/runs/{id}/failures", s.handleDownloadRunFailures)
	mux.HandleFunc("GET /api/synofoto/status", s.handleSynoStatus)
	mux.HandleFunc("POST /api/synofoto/test", s.handleSynoTest)
	mux.HandleFunc("GET /api/upload/status", s.handleUploadStatusCompat)
	mux.HandleFunc("GET /api/download/status", s.handleDownloadStatusCompat)
	mux.HandleFunc("GET /api/download/items", s.handleDownloadItems)
	mux.HandleFunc("POST /api/download/items/", s.handleDownloadItemStatus)
	mux.HandleFunc("GET /api/library/tree", s.handleLibraryTree)
	mux.HandleFunc("GET /api/library/files", s.handleLibraryFiles)
	mux.HandleFunc("GET /api/library/thumb", s.handleLibraryThumb)
	mux.HandleFunc("GET /api/synofoto/thumb", s.handleSynoThumb)
	mux.HandleFunc("GET /api/download/thumb", s.handleDownloadThumb)
	mux.HandleFunc("POST /api/library/upload-scope", s.handleLibraryUploadScope)
	mux.HandleFunc("GET /api/library/upload-scope", s.handleLibraryUploadScopeGet)
	mux.HandleFunc("POST /api/download/refresh-index", s.handleDownloadRefreshCompat)
	mux.HandleFunc("POST /api/pipeline/sync", s.handlePipelineSync)
	mux.HandleFunc("POST /api/settings/reset", s.handleSettingsReset)
	mux.HandleFunc("POST /api/system/factory-reset", s.handleFactoryReset)
	mux.HandleFunc("POST /api/settings/test-proxy", s.handleSettingsTestProxy)
	mux.HandleFunc("POST /api/alerts/test", s.handleAlertsTest)
	mux.HandleFunc("POST /api/auth/password", s.handleAuthPassword)
	mux.HandleFunc("POST /api/account/switch", s.handleAccountSwitch)
	mux.HandleFunc("POST /api/account/logout", s.handleAccountLogout)
	mux.HandleFunc("POST /api/account/login", s.handleAccountLogin)
	staticRoot, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(staticRoot)))
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.json(w, 200, map[string]any{
		"ok": true, "version": config.Version, "uptime_sec": time.Since(s.start).Seconds(),
		"db": "monitor-v1.db", "read_only": s.env.ReadOnly, "goamd64": "v2",
	})
}

func (s *server) handleConfig(w http.ResponseWriter, r *http.Request) {
	s.json(w, 200, map[string]any{
		"version": config.Version, "goamd64": "v2",
		"upload_block": s.env.RealUploadBlock(), "download_block": s.env.RealDownloadBlock(),
		"upload_enabled": s.env.UploadEnabled, "download_enabled": s.env.DownloadEnabled,
		"read_only": s.env.ReadOnly,
	})
}

func (s *server) handleOverviewLegacy(w http.ResponseWriter, r *http.Request) {
	snap := s.hub.Load()
	s.json(w, 200, map[string]any{
		"version": config.Version, "gen": snap.Gen,
		"local_count": snap.LocalCount, "remote_count": snap.RemoteCount,
		"upload_queue": len(snap.UploadQueue), "download_queue": len(snap.DownloadList),
		"read_only": s.env.ReadOnly, "live": s.hub.Live(),
		"action_label": map[string]string{"idle": "刷新索引", "busy": "正在刷新…"},
	})
}

func (s *server) handleOverviewLive(w http.ResponseWriter, r *http.Request) {
	s.json(w, 200, s.buildLiveView())
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.json(w, 500, map[string]string{"detail": "SSE unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsubscribe := s.hub.Subscribe()
	defer unsubscribe()
	if liveRaw, err := json.Marshal(s.buildLiveView()); err == nil {
		fmt.Fprintf(w, "event: live\ndata: %s\n\n", liveRaw)
	}
	if snapRaw, err := json.Marshal(s.hub.Load()); err == nil {
		fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", snapRaw)
	}
	flusher.Flush()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case frame := <-ch:
			_, _ = w.Write(frame)
			flusher.Flush()
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func (s *server) startLiveBroadcaster(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastRaw []byte
	var lastSent time.Time
	var wasActive bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.hub.ClientCount() == 0 {
				lastRaw = nil
				lastSent = time.Time{}
				wasActive = false
				continue
			}
			active := s.hub.ProgressOf("index").Running ||
				s.hub.ProgressOf("remote").Running ||
				s.uploader.IsActive() ||
				s.downloader.IsActive() ||
				s.services.scopeDirty() ||
				s.getAutoUploadIn() > 0 ||
				s.getAutoDownloadIn() > 0 ||
				s.getPreSyncKind() != ""
			dirty := liveDirtyFlag.Swap(false)
			if !active && !wasActive && !dirty {
				continue
			}
			raw, err := json.Marshal(s.buildLiveView())
			if err != nil {
				continue
			}
			if !bytes.Equal(raw, lastRaw) || active != wasActive || dirty || (active && time.Since(lastSent) >= time.Second) {
				s.hub.BroadcastRaw("live", raw)
				lastRaw = raw
				lastSent = time.Now()
			}
			wasActive = active
		}
	}
}

var liveDirtyFlag atomic.Bool

func (s *server) handleIndexRefresh(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	var req struct {
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	kind := req.Kind
	if kind == "" {
		kind = "manual"
	}
	s.monitor.Trigger(monitor.Trigger{Kind: kind, Reason: req.Reason})
	s.json(w, 202, map[string]any{"accepted": true, "running": s.monitor.IsRunning()})
}

func (s *server) handleIndexCancel(w http.ResponseWriter, r *http.Request) {
	s.monitor.Cancel()
	// The index is now known to be incomplete. Recording that (rather than
	// only deleting the completion marker) keeps the half-written rows from
	// being mistaken for a finished index.
	_, _ = s.pool.Writer.ExecContext(r.Context(),
		"INSERT INTO settings (key, value, updated_at) VALUES ('index_state', 'incomplete', ?) "+
			"ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
		time.Now().UTC().Format(time.RFC3339))
	s.services.Invalidate()
	s.hub.SetProgress(hub.Progress{Kind: "index", Phase: "idle", Running: false})
	s.invalidateOverview()
	s.json(w, 200, map[string]any{"ok": true})
}

func (s *server) handleSynofotoSync(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	s.monitor.Trigger(monitor.Trigger{Kind: "synofoto", Reason: "同步群晖索引"})
	s.json(w, 202, map[string]any{"accepted": true})
}

func (s *server) handleGphotosSync(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	// R1: run the Google remote-index sync through the unified progress hub.
	go s.syncRemote()
	s.json(w, 202, map[string]any{"accepted": true})
}

func (s *server) handleGphotosCancel(w http.ResponseWriter, r *http.Request) {
	s.cancelRemoteSync()
	s.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "idle", Running: false})
	s.invalidateOverview()
	s.json(w, 200, map[string]any{"ok": true})
}

func (s *server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.Public(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	// The UI renders an "运行环境" card from s.env (read-only deployment facts).
	mounts := []map[string]any{}
	for _, name := range s.services.Mounts() {
		mounts = append(mounts, map[string]any{"name": name, "read_only": true})
	}
	minFreeGB := intOf(settings["download_min_free_gb"], 20)
	remoteIdxFile := ""
	if f := s.gphotos.IndexFile(r.Context()); f != "" && fileExists(f) {
		remoteIdxFile = f
	}
	settings["env"] = map[string]any{
		"library_root":      s.env.LibraryRoot,
		"read_only":         s.env.ReadOnly,
		"mounts":            mounts,
		"download_mount":    s.env.DownloadMount,
		"download_dir":      s.env.DownloadDir,
		"download_disk":     transfer.ProbeDisk(s.env.DownloadDir, minFreeGB),
		"remote_index_file": remoteIdxFile,
		"data_dir":          s.env.DataDir,
		"gotohp_available":  gotohp.Binary(s.env)["available"],
	}
	s.json(w, 200, settings)
}

var (
	uploadSettingKeys = map[string]bool{
		"album": true, "album_mode": true, "threads": true,
		"include_video": true, "live_photos": true,
		"auto_upload": true, "upload_window": true,
		"upload_include": true, "upload_exclude": true,
	}
	downloadSettingKeys = map[string]bool{
		"auto_download": true, "download_album": true, "download_date_from": true, "download_date_to": true,
		"download_window": true, "download_layout": true, "download_verify_sha1": true,
		"download_min_free_gb": true, "download_threads": true, "remote_index_path": true,
	}
)

func parseClockMinutes(raw string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 || len(parts[0]) == 0 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return 0, false
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil {
		return 0, false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil {
		return 0, false
	}
	for _, c := range parts[0] + parts[1] {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func validWindowSetting(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return true
	}
	parts := strings.Split(v, "-")
	if len(parts) != 2 {
		return false
	}
	s, ok1 := parseClockMinutes(parts[0])
	e, ok2 := parseClockMinutes(parts[1])
	return ok1 && ok2 && s != e
}

func (s *server) handleSettingsSet(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.fail(w, err)
		return
	}
	delete(body, "syno_logged_in")
	scopeChanged := false
	transferSettingChanged := false
	synoChanged := false
	synoCredChanged := false
	dateChanged := false
	for key := range body {
		if key == "include_video" || key == "live_photos" || key == "upload_include" || key == "upload_exclude" {
			scopeChanged = true
		}
		if uploadSettingKeys[key] || downloadSettingKeys[key] {
			transferSettingChanged = true
		}
		if key == "download_date_from" || key == "download_date_to" {
			dateChanged = true
		}
		if strings.HasPrefix(key, "syno_") {
			synoChanged = true
		}
		if key == "syno_url" || key == "syno_account" || key == "syno_password" || key == "syno_otp" || key == "syno_shared" {
			synoCredChanged = true
		}
	}
	if synoCredChanged {
		if curAll, err := s.store.All(r.Context()); err == nil && boolOf(curAll["syno_logged_in"], false) {
			s.json(w, 409, map[string]string{"detail": "群晖 Photos 已登录，请先注销后再修改账号信息"})
			return
		}
		body["syno_logged_in"] = false
	}
	if transferSettingChanged && s.isTransferBusy() {
		s.json(w, 409, map[string]string{"detail": "上传或下载进行中，暂不可修改上传与下载设置"})
		return
	}
	for _, wk := range []string{"upload_window", "download_window"} {
		if raw, ok := body[wk]; ok {
			if str, ok := raw.(string); !ok || !validWindowSetting(str) {
				s.json(w, 400, map[string]string{"detail": "时段格式不正确，或开始与结束时间不能相同"})
				return
			}
		}
	}
	if dateChanged {
		curAll, _ := s.store.All(r.Context())
		fromStr := stringOf(curAll["download_date_from"], "")
		toStr := stringOf(curAll["download_date_to"], "")
		if v, ok := body["download_date_from"]; ok {
			fromStr, _ = v.(string)
		}
		if v, ok := body["download_date_to"]; ok {
			toStr, _ = v.(string)
		}
		fromStr = strings.TrimSpace(fromStr)
		toStr = strings.TrimSpace(toStr)
		if fromStr != "" {
			if _, err := time.Parse("2006-01-02", fromStr); err != nil {
				s.json(w, 400, map[string]string{"detail": "开始日期格式不正确"})
				return
			}
		}
		if toStr != "" {
			if _, err := time.Parse("2006-01-02", toStr); err != nil {
				s.json(w, 400, map[string]string{"detail": "结束日期格式不正确"})
				return
			}
		}
		if fromStr != "" && toStr != "" && fromStr > toStr {
			s.json(w, 400, map[string]string{"detail": "开始日期不能晚于结束日期"})
			return
		}
	}
	for _, sk := range []string{"upload_speed_limit_mb", "download_speed_limit_mb"} {
		if raw, ok := body[sk]; ok {
			body[sk] = clampInt(intOf(raw, 0), 0, 500)
		}
	}
	if raw, ok := body["syno_enabled"]; ok && !boolOf(raw, false) {
		if s.isTransferBusy() || s.monitor.IsRunning() {
			s.json(w, 409, map[string]string{"detail": "任务或索引进行中，暂不可关闭群晖 Photos"})
			return
		}
		curSec := 0
		if v, exists := body["syno_watch_interval_sec"]; exists {
			curSec = intOf(v, 30)
		} else if curAll, err := s.store.All(r.Context()); err == nil {
			curSec = intOf(curAll["syno_watch_interval_sec"], 30)
		}
		if curSec > 0 && curSec < 300 {
			body["syno_watch_interval_sec"] = 300
		}
	}
	if raw, ok := body["syno_watch_interval_sec"]; ok {
		v := clampInt(intOf(raw, 30), 0, 86400)
		if v > 0 && v < 300 {
			synoOn := false
			if rOn, has := body["syno_enabled"]; has {
				synoOn = boolOf(rOn, false)
			} else if curAll, err := s.store.All(r.Context()); err == nil {
				synoOn = boolOf(curAll["syno_enabled"], false)
			}
			if !synoOn {
				v = 300
			}
		}
		body["syno_watch_interval_sec"] = v
	}
	if raw, ok := body["remote_sync_interval_min"]; ok {
		body["remote_sync_interval_min"] = clampInt(intOf(raw, 0), 0, 10080)
	}
	for key, value := range body {
		if err := s.store.Set(r.Context(), key, value); err != nil {
			s.fail(w, err)
			return
		}
	}
	if raw, ok := body["upload_speed_limit_mb"]; ok && s.uploader != nil {
		s.uploader.SetSpeedLimitMB(intOf(raw, 0))
	}
	if raw, ok := body["download_speed_limit_mb"]; ok && s.downloader != nil {
		s.downloader.SetSpeedLimitMB(intOf(raw, 0))
	}
	if synoChanged {
		s.setupSynoClient()
	}
	if s.monitor != nil {
		watchNotify := synoChanged
		if !watchNotify {
			for _, wk := range []string{"syno_watch", "syno_watch_interval_sec", "auto_upload", "upload_window"} {
				if _, ok := body[wk]; ok {
					watchNotify = true
					break
				}
			}
		}
		if watchNotify {
			s.monitor.NotifyConfigChanged()
		}
	}
	for _, rk := range []string{"remote_sync_interval_min", "auto_download"} {
		if _, ok := body[rk]; ok {
			s.notifyRemoteSyncConfig()
			break
		}
	}
	s.services.Invalidate()
	s.invalidateOverview()
	if scopeChanged {
		s.services.MarkScopeDirty()
		s.monitor.Trigger(monitor.Trigger{Kind: "scope-rehash", Reason: "上传范围变更补算"})
	}
	s.json(w, 200, map[string]any{"ok": true, "scope_rehash": scopeChanged})
}

func inClockWindow(window string, now time.Time) bool {
	window = strings.TrimSpace(window)
	if window == "" || !strings.Contains(window, "-") {
		return true
	}
	parts := strings.SplitN(window, "-", 2)
	s, ok1 := parseClockMinutes(parts[0])
	e, ok2 := parseClockMinutes(parts[1])
	if !ok1 || !ok2 {
		return true
	}
	minutes := now.Hour()*60 + now.Minute()
	if s <= e {
		return minutes >= s && minutes < e
	}
	return minutes >= s || minutes < e
}

func (s *server) getAutoUploadIn() int {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	return s.autoUploadIn
}

func (s *server) setAutoUploadIn(sec int) {
	s.autoMu.Lock()
	s.autoUploadIn = sec
	s.autoMu.Unlock()
}

func (s *server) getAutoDownloadIn() int {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	return s.autoDownloadIn
}

func (s *server) setAutoDownloadIn(sec int) {
	s.autoMu.Lock()
	s.autoDownloadIn = sec
	s.autoMu.Unlock()
}

func (s *server) setManualStopCooldown(kind string, d time.Duration) {
	s.autoMu.Lock()
	until := time.Now().Add(d)
	if kind == "upload" {
		s.uploadCooldownUntil = until
		s.autoUploadIn = 0
	} else if kind == "download" {
		s.downloadCooldownUntil = until
		s.autoDownloadIn = 0
	}
	s.autoMu.Unlock()
}

func (s *server) clearManualStopCooldown(kind string) {
	s.autoMu.Lock()
	if kind == "upload" {
		s.uploadCooldownUntil = time.Time{}
	} else if kind == "download" {
		s.downloadCooldownUntil = time.Time{}
	}
	s.autoMu.Unlock()
}

func (s *server) inCooldown(kind string, now time.Time) bool {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if kind == "upload" {
		return !s.uploadCooldownUntil.IsZero() && now.Before(s.uploadCooldownUntil)
	}
	if kind == "download" {
		return !s.downloadCooldownUntil.IsZero() && now.Before(s.downloadCooldownUntil)
	}
	return false
}

func (s *server) getPreSyncKind() string {
	s.preSyncMu.Lock()
	defer s.preSyncMu.Unlock()
	return s.preSyncKind
}

func (s *server) isTransferBusyLocked() bool {
	if s.uploader != nil && s.uploader.IsActive() {
		return true
	}
	if s.downloader != nil && s.downloader.IsActive() {
		return true
	}
	return s.preSyncKind != ""
}

func (s *server) isTransferBusy() bool {
	s.preSyncMu.Lock()
	defer s.preSyncMu.Unlock()
	return s.isTransferBusyLocked()
}

func (s *server) cancelPreSync(kind string) bool {
	s.preSyncMu.Lock()
	defer s.preSyncMu.Unlock()
	if s.preSyncKind == "" || (kind != "" && s.preSyncKind != kind) {
		return false
	}
	if s.preSyncCancel != nil {
		s.preSyncCancel()
	}
	s.preSyncKind = ""
	s.preSyncCancel = nil
	return true
}

func (s *server) uploadStatusWithPreSync(ctx context.Context) map[string]any {
	st := s.uploader.StatusPayload(ctx)
	if s.getPreSyncKind() == "upload" {
		if str, _ := st["state"].(string); str == "" || str == "idle" {
			st["state"] = "running"
			st["phase"] = "pre_sync"
		}
	}
	return st
}

func (s *server) downloadStatusWithPreSync(ctx context.Context) map[string]any {
	st := s.downloader.StatusPayload(ctx)
	if s.getPreSyncKind() == "download" {
		if str, _ := st["state"].(string); str == "" || str == "idle" {
			st["state"] = "running"
			st["phase"] = "pre_sync"
		}
	}
	return st
}

const preTransferFreshWindow = 5 * time.Minute

func parseSyncTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (s *server) isIndexFresh(ctx context.Context, maxAge time.Duration) (synoFresh, remoteFresh bool) {
	now := time.Now()
	var lastSyno time.Time
	if s.monitor != nil {
		lastSyno = s.monitor.LastCompletedAt()
	}
	if lastSyno.IsZero() {
		lastSyno = parseSyncTime(s.synoLastSync(ctx))
	}
	synoFresh = !lastSyno.IsZero() && now.Sub(lastSyno) <= maxAge

	remoteActive := s.services.accountActive(ctx) || fileExists(s.gphotos.IndexFile(ctx))
	if !remoteActive {
		remoteFresh = true
		return
	}
	lastRemote := parseSyncTime(s.gphotos.LastSync(ctx))
	remoteFresh = !lastRemote.IsZero() && now.Sub(lastRemote) <= maxAge
	return
}

func (s *server) ensureFreshIndex(ctx context.Context, maxAge time.Duration) error {
	synoFresh, remoteFresh := s.isIndexFresh(ctx, maxAge)
	if synoFresh && remoteFresh {
		return nil
	}
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	if !synoFresh && s.monitor != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.monitor.TriggerAndWait(ctx, monitor.Trigger{Kind: "pre-transfer", Reason: "传输前自动刷新索引"}); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}()
	}
	if !remoteFresh && (s.services.accountActive(ctx) || fileExists(s.gphotos.IndexFile(ctx))) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.syncRemoteWithReason(ctx, "传输前自动刷新云端索引"); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}()
	}
	wg.Wait()
	s.services.Invalidate()
	s.invalidateOverview()
	return firstErr
}

func (s *server) startUploadWithPreSync(ctx context.Context, mode string, limit int) error {
	if s.resetting.Load() {
		return errors.New("容器正在初始化，请稍候")
	}
	if s.downloader.IsActive() || s.getPreSyncKind() == "download" {
		return errors.New("云端下载进行中，暂不可开始上传")
	}
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		return errors.New("已有上传任务在进行")
	}
	s.clearManualStopCooldown("upload")
	if mode == "" {
		mode = "simulate"
	}
	if mode != "real" {
		all, _ := s.services.store.All(ctx)
		settings := s.services.PipelineSettings(ctx)
		snap := s.services.Snapshot(ctx)
		proxy := ""
		if boolOf(all["proxy_enabled"], true) {
			proxy = stringOf(all["proxy"], "")
		}
		s.preSyncMu.Lock()
		defer s.preSyncMu.Unlock()
		if s.isTransferBusyLocked() {
			return errors.New("已有上传或下载任务在进行")
		}
		return s.uploader.Start(ctx, transfer.StartOptions{
			Mode: mode, Limit: limit, AlbumMode: settings.AlbumMode,
			Album: stringOf(all["album"], ""), Proxy: proxy,
			Threads: intOf(all["threads"], 16), Live: settings.LivePhotos,
			Window: stringOf(all["upload_window"], ""), Units: snap.Units,
		})
	}
	if synoFresh, remoteFresh := s.isIndexFresh(ctx, preTransferFreshWindow); synoFresh && remoteFresh {
		all, _ := s.services.store.All(ctx)
		settings := s.services.PipelineSettings(ctx)
		snap := s.services.Snapshot(ctx)
		if len(snap.Units) == 0 {
			return nil
		}
		proxy := ""
		if boolOf(all["proxy_enabled"], true) {
			proxy = stringOf(all["proxy"], "")
		}
		s.preSyncMu.Lock()
		defer s.preSyncMu.Unlock()
		if s.isTransferBusyLocked() {
			return errors.New("已有上传或下载任务在进行")
		}
		return s.uploader.Start(ctx, transfer.StartOptions{
			Mode: mode, Limit: limit, AlbumMode: settings.AlbumMode,
			Album: stringOf(all["album"], ""), Proxy: proxy,
			Threads: intOf(all["threads"], 16), Live: settings.LivePhotos,
			Window: stringOf(all["upload_window"], ""), Units: snap.Units,
		})
	}
	s.preSyncMu.Lock()
	if s.isTransferBusyLocked() {
		s.preSyncMu.Unlock()
		return errors.New("已有上传或下载任务在进行")
	}
	s.preSyncID++
	myID := s.preSyncID
	preCtx, cancel := context.WithCancel(context.Background())
	s.preSyncKind = "upload"
	s.preSyncCancel = cancel
	s.preSyncMu.Unlock()
	s.invalidateOverview()
	if s.services != nil && s.services.log != nil {
		s.services.log.Info(context.Background(), "upload", "上传前自动刷新索引并核对最新清单…")
	}
	go func() {
		defer func() {
			s.preSyncMu.Lock()
			if s.preSyncID == myID {
				s.preSyncKind = ""
				s.preSyncCancel = nil
			}
			s.preSyncMu.Unlock()
			cancel()
			s.invalidateOverview()
		}()
		err := s.ensureFreshIndex(preCtx, preTransferFreshWindow)
		if err != nil {
			if preCtx.Err() == nil && s.services != nil && s.services.log != nil {
				s.services.log.Warn(context.Background(), "upload", "上传前自动刷新索引失败，已中止启动："+err.Error())
			}
			return
		}
		if preCtx.Err() != nil {
			return
		}
		all, _ := s.services.store.All(context.Background())
		settings := s.services.PipelineSettings(context.Background())
		snap := s.services.Snapshot(context.Background())
		if len(snap.Units) == 0 {
			if s.services != nil && s.services.log != nil {
				s.services.log.Info(context.Background(), "upload", "索引刷新完成，已全部同步，无需上传")
			}
			return
		}
		proxy := ""
		if boolOf(all["proxy_enabled"], true) {
			proxy = stringOf(all["proxy"], "")
		}
		s.preSyncMu.Lock()
		if preCtx.Err() != nil || s.preSyncID != myID || s.preSyncKind != "upload" || s.uploader.IsActive() || s.downloader.IsActive() {
			s.preSyncMu.Unlock()
			return
		}
		startErr := s.uploader.Start(context.Background(), transfer.StartOptions{
			Mode: mode, Limit: limit, AlbumMode: settings.AlbumMode,
			Album: stringOf(all["album"], ""), Proxy: proxy,
			Threads: intOf(all["threads"], 16), Live: settings.LivePhotos,
			Window: stringOf(all["upload_window"], ""), Units: snap.Units,
		})
		if s.preSyncID == myID {
			s.preSyncKind = ""
			s.preSyncCancel = nil
		}
		s.preSyncMu.Unlock()
		if startErr != nil && s.services != nil && s.services.log != nil {
			s.services.log.Warn(context.Background(), "upload", "预检完成后启动上传失败："+startErr.Error())
		}
	}()
	return nil
}

func (s *server) startDownloadWithPreSync(ctx context.Context, mode string, limit int) error {
	if s.resetting.Load() {
		return errors.New("容器正在初始化，请稍候")
	}
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		return errors.New("上传进行中，暂不可开始下载")
	}
	if s.downloader.IsActive() || s.getPreSyncKind() == "download" {
		return errors.New("已有下载任务在进行")
	}
	s.clearManualStopCooldown("download")
	if mode == "" {
		mode = "simulate"
	}
	if mode != "real" {
		s.preSyncMu.Lock()
		defer s.preSyncMu.Unlock()
		if s.isTransferBusyLocked() {
			return errors.New("已有上传或下载任务在进行")
		}
		return s.downloader.Start(ctx, mode, limit)
	}
	if synoFresh, remoteFresh := s.isIndexFresh(ctx, preTransferFreshWindow); synoFresh && remoteFresh {
		s.preSyncMu.Lock()
		defer s.preSyncMu.Unlock()
		if s.isTransferBusyLocked() {
			return errors.New("已有上传或下载任务在进行")
		}
		return s.downloader.Start(ctx, mode, limit)
	}
	s.preSyncMu.Lock()
	if s.isTransferBusyLocked() {
		s.preSyncMu.Unlock()
		return errors.New("已有上传或下载任务在进行")
	}
	s.preSyncID++
	myID := s.preSyncID
	preCtx, cancel := context.WithCancel(context.Background())
	s.preSyncKind = "download"
	s.preSyncCancel = cancel
	s.preSyncMu.Unlock()
	s.invalidateOverview()
	if s.services != nil && s.services.log != nil {
		s.services.log.Info(context.Background(), "download", "下载前自动刷新索引并核对最新清单…")
	}
	go func() {
		defer func() {
			s.preSyncMu.Lock()
			if s.preSyncID == myID {
				s.preSyncKind = ""
				s.preSyncCancel = nil
			}
			s.preSyncMu.Unlock()
			cancel()
			s.invalidateOverview()
		}()
		err := s.ensureFreshIndex(preCtx, preTransferFreshWindow)
		if err != nil {
			if preCtx.Err() == nil && s.services != nil && s.services.log != nil {
				s.services.log.Warn(context.Background(), "download", "下载前自动刷新索引失败，已中止启动："+err.Error())
			}
			return
		}
		if preCtx.Err() != nil {
			return
		}
		all, _ := s.services.store.All(context.Background())
		filtPending, filtFailed := s.downloader.FilteredCounts(context.Background(),
			stringOf(all["download_album"], ""), stringOf(all["download_date_from"], ""), stringOf(all["download_date_to"], ""))
		if filtPending+filtFailed == 0 {
			if s.services != nil && s.services.log != nil {
				s.services.log.Info(context.Background(), "download", "索引刷新完成，已没有待下载项")
			}
			return
		}
		s.preSyncMu.Lock()
		if preCtx.Err() != nil || s.preSyncID != myID || s.preSyncKind != "download" || s.uploader.IsActive() || s.downloader.IsActive() {
			s.preSyncMu.Unlock()
			return
		}
		startErr := s.downloader.Start(context.Background(), mode, limit)
		if s.preSyncID == myID {
			s.preSyncKind = ""
			s.preSyncCancel = nil
		}
		s.preSyncMu.Unlock()
		if startErr != nil && s.services != nil && s.services.log != nil {
			s.services.log.Warn(context.Background(), "download", "预检完成后启动下载失败："+startErr.Error())
		}
	}()
	return nil
}

func (s *server) notifyRemoteSyncConfig() {
	if s == nil || s.remoteSyncCfgCh == nil {
		return
	}
	select {
	case s.remoteSyncCfgCh <- struct{}{}:
	default:
	}
}

func (s *server) effectiveRemoteSyncInterval(ctx context.Context) time.Duration {
	if s == nil || s.services == nil || s.services.store == nil {
		return 0
	}
	all, err := s.services.store.All(ctx)
	if err != nil {
		return 0
	}
	mins := clampInt(intOf(all["remote_sync_interval_min"], 0), 0, 10080)
	if mins > 0 {
		return time.Duration(mins) * time.Minute
	}
	if boolOf(all["auto_download"], false) {
		// Auto-download manages cloud incremental refresh every 6h when set to manual-only.
		return 6 * time.Hour
	}
	return 0
}

func (s *server) remoteAutoSyncLoop(ctx context.Context) {
	if s.remoteSyncCfgCh == nil {
		s.remoteSyncCfgCh = make(chan struct{}, 1)
	}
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

	scheduleWait(s.effectiveRemoteSyncInterval(ctx))
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.remoteSyncCfgCh:
			scheduleWait(s.effectiveRemoteSyncInterval(ctx))
		case <-timerCh:
			interval := s.effectiveRemoteSyncInterval(ctx)
			if interval <= 0 {
				scheduleWait(0)
				continue
			}
			if s.isTransferBusy() || s.hub.ProgressOf("remote").Running {
				// Defer without interrupting active transfers.
				scheduleWait(5 * time.Minute)
				continue
			}
			if s.services.accountActive(ctx) || fileExists(s.gphotos.IndexFile(ctx)) {
				s.syncRemoteWithReason(ctx, "定时自动刷新云端索引")
			}
			scheduleWait(s.effectiveRemoteSyncInterval(ctx))
		}
	}
}

func (s *server) autoUploadLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.resetting.Load() {
				continue
			}
			if s.isTransferBusy() {
				s.setAutoUploadIn(0)
				s.setAutoDownloadIn(0)
				continue
			}
			all, err := s.services.store.All(ctx)
			if err != nil {
				s.setAutoUploadIn(0)
				s.setAutoDownloadIn(0)
				continue
			}
			now := time.Now()
			ready := s.services.readinessView(ctx)

			// 1. Upload has strict priority over download when both sides are enabled and ready.
			uploadEligible := false
			var snap *pipeline.Snapshot
			if boolOf(all["auto_upload"], false) &&
				s.env.RealUploadBlock() == "" &&
				!s.inCooldown("upload", now) &&
				inClockWindow(stringOf(all["upload_window"], ""), now) {
				if upReady, _ := ready["upload_ready"].(bool); upReady {
					snap = s.services.Snapshot(ctx)
					uploadEligible = len(snap.Units) > 0
				}
			}
			if uploadEligible {
				s.setAutoDownloadIn(0)
				cur := s.getAutoUploadIn()
				if cur <= 0 {
					s.setAutoUploadIn(15)
					continue
				}
				next := cur - 5
				if next > 0 {
					s.setAutoUploadIn(next)
					continue
				}
				s.setAutoUploadIn(0)
				_ = s.startUploadWithPreSync(ctx, "real", 0)
				continue
			}
			s.setAutoUploadIn(0)

			// 2. Auto-download when upload does not need to run and safety guards pass.
			downloadEligible := false
			if boolOf(all["auto_download"], false) &&
				s.env.RealDownloadBlock() == "" &&
				!s.inCooldown("download", now) &&
				inClockWindow(stringOf(all["download_window"], ""), now) {
				if dlReady, _ := ready["download_ready"].(bool); dlReady {
					minFreeGB := intOf(all["download_min_free_gb"], 20)
					disk := transfer.ProbeDisk(s.env.DownloadDir, minFreeGB)
					if disk.Writable && !disk.LowSpace {
						dlAlbum := stringOf(all["download_album"], "")
						dlFrom := stringOf(all["download_date_from"], "")
						dlTo := stringOf(all["download_date_to"], "")
						filtPending, _ := s.downloader.FilteredCounts(ctx, dlAlbum, dlFrom, dlTo)
						downloadEligible = filtPending > 0
					}
				}
			}
			if !downloadEligible {
				s.setAutoDownloadIn(0)
				continue
			}
			curDl := s.getAutoDownloadIn()
			if curDl <= 0 {
				s.setAutoDownloadIn(15)
				continue
			}
			nextDl := curDl - 5
			if nextDl > 0 {
				s.setAutoDownloadIn(nextDl)
				continue
			}
			s.setAutoDownloadIn(0)
			_ = s.startDownloadWithPreSync(ctx, "real", 0)
		}
	}
}

func (s *server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	set, err := s.auth.PWSet()
	loggedIn := false
	if c, cerr := r.Cookie(auth.Cookie); cerr == nil {
		loggedIn = s.auth.ValidSession(c.Value)
	}
	s.json(w, 200, map[string]any{
		"enabled": s.env.AuthEnabled, "password_set": set,
		"managed_by_env": s.auth.ManagedByEnv(), "logged_in": loggedIn,
		"error": errString(err),
	})
}

func (s *server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if s.auth.ManagedByEnv() {
		s.json(w, 403, map[string]string{"detail": "访问密码由环境变量管理，页面不能修改"})
		return
	}
	set, err := s.auth.PWSet()
	if err != nil {
		// Fail closed: a transient DB error must never reopen password setup.
		s.fail(w, err)
		return
	}
	if set {
		s.json(w, 409, map[string]string{"detail": "访问密码已设置"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.auth.SetPW(req.Password); err != nil {
		s.fail(w, err)
		return
	}
	if !s.issueSession(w, r) {
		return
	}
	s.json(w, 200, map[string]any{"ok": true})
}

func (s *server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	client := r.RemoteAddr
	if host, _, err := net.SplitHostPort(client); err == nil {
		client = host
	}
	if err := s.auth.ThrottleCheck(client); err != nil {
		s.json(w, 429, map[string]string{"detail": err.Error()})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.fail(w, err)
		return
	}
	ok, err := s.auth.CheckPW(req.Password)
	if err != nil || !ok {
		s.auth.RecordFailure(client)
		s.json(w, 401, map[string]string{"detail": "密码错误"})
		return
	}
	s.auth.RecordSuccess(client)
	if !s.issueSession(w, r) {
		return
	}
	s.json(w, 200, map[string]any{"ok": true})
}

// issueSession creates the session cookie and reports whether it succeeded.
func (s *server) issueSession(w http.ResponseWriter, r *http.Request) bool {
	tok, err := s.auth.CreateSession(r.RemoteAddr)
	if err != nil {
		s.fail(w, err)
		return false
	}
	http.SetCookie(w, &http.Cookie{Name: auth.Cookie, Value: tok, Path: "/", MaxAge: 30 * 86400, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return true
}

func (s *server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.Cookie); err == nil {
		s.auth.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: auth.Cookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	s.json(w, 200, map[string]any{"ok": true})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
