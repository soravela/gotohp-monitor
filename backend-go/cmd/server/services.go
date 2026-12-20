package main

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"gotohp-monitor/internal/accounts"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/gphotos"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/logs"
	"gotohp-monitor/internal/paths"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/store"
)

// Services wires the shared runtime state: DB, settings, snapshot cache, logger.
type Services struct {
	env      config.Env
	pool     *dbPool
	store    *store.Store
	hub      *hub.Hub
	log      *logs.Logger
	accounts *accounts.Manager

	mu          sync.RWMutex
	snapBuildMu sync.Mutex
	snapshot    *pipeline.Snapshot
	snapAt      time.Time
	snapKey     string
	dirty       bool

	unhashedMu      sync.Mutex
	unhashedAt      time.Time
	unhashedKey     string
	unhashedInScope int
	unhashedDl      int
}

type dbPool struct {
	Writer *sql.DB
	Reader *sql.DB
}

// SetAccountManager attaches the Google account manager so the readiness view
// can tell whether a remote index provider is available.
func (s *Services) SetAccountManager(m *accounts.Manager) {
	s.mu.Lock()
	s.accounts = m
	s.mu.Unlock()
}

func NewServices(env config.Env, writer, reader *sql.DB, h *hub.Hub, key []byte) *Services {
	return &Services{
		env: env, pool: &dbPool{Writer: writer, Reader: reader},
		store: store.New(env, writer, reader, key), hub: h,
		log: logs.NewWithReader(writer, reader, true),
	}
}

// PipelineSettings reads the settings subset the pipeline needs.
func (s *Services) PipelineSettings(ctx context.Context) pipeline.Settings {
	all, err := s.store.All(ctx)
	if err != nil {
		return pipeline.Settings{UploadInclude: []string{""}, LivePhotos: true, AlbumMode: "root"}
	}
	include := toStrings(all["upload_include"])
	exclude := toStrings(all["upload_exclude"])
	return pipeline.Settings{
		UploadInclude: include,
		UploadExclude: exclude,
		IncludeVideo:  boolOf(all["include_video"], true),
		LivePhotos:    boolOf(all["live_photos"], true),
		AlbumMode:     stringOf(all["album_mode"], "root"),
	}
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	}
	return nil
}

func boolOf(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	}
	return def
}

func stringOf(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

// Mounts lists the library mount names (read-only roots under /library).
func (s *Services) Mounts() []string {
	entries, err := readDirNames(s.env.LibraryRoot)
	if err != nil {
		return nil
	}
	return entries
}

// Snapshot returns the cached in-memory catalog snapshot, rebuilding only when
// settings changed or Invalidate() cleared snapAt. Uses double-checked locking
// so concurrent page requests never stampede SQLite.
func (s *Services) Snapshot(ctx context.Context) *pipeline.Snapshot {
	settings := s.PipelineSettings(ctx)
	key := settingsKey(settings)
	s.mu.RLock()
	if s.snapshot != nil && s.snapKey == key && !s.snapAt.IsZero() {
		snap := s.snapshot
		s.mu.RUnlock()
		return snap
	}
	s.mu.RUnlock()

	s.snapBuildMu.Lock()
	defer s.snapBuildMu.Unlock()
	s.mu.RLock()
	if s.snapshot != nil && s.snapKey == key && !s.snapAt.IsZero() {
		snap := s.snapshot
		s.mu.RUnlock()
		return snap
	}
	s.mu.RUnlock()
	return s.buildSnapshotLocked(ctx, settings, key)
}

// RefreshSnapshot rebuilds the catalog snapshot in the background and swaps it
// atomically without clearing snapAt first, so concurrent read handlers keep
// serving the previous in-memory snapshot in <1ms during active syncs.
func (s *Services) RefreshSnapshot(ctx context.Context) *pipeline.Snapshot {
	settings := s.PipelineSettings(ctx)
	key := settingsKey(settings)
	s.snapBuildMu.Lock()
	defer s.snapBuildMu.Unlock()
	return s.buildSnapshotLocked(ctx, settings, key)
}

func (s *Services) buildSnapshotLocked(ctx context.Context, settings pipeline.Settings, key string) *pipeline.Snapshot {
	mounts := s.Mounts()
	rows, err := pipeline.LoadAssets(ctx, s.pool.Reader, mounts)
	if err != nil {
		s.mu.RLock()
		snap := s.snapshot
		s.mu.RUnlock()
		if snap != nil {
			return snap
		}
		return &pipeline.Snapshot{}
	}
	var albums map[int64]string
	if settings.AlbumMode == "albums" {
		albums, _ = pipeline.AlbumMap(ctx, s.pool.Reader)
	}
	snap := pipeline.BuildSnapshot(rows, settings, mounts, albums)
	s.mu.Lock()
	s.snapshot = snap
	s.snapAt = time.Now()
	s.snapKey = key
	s.mu.Unlock()
	return snap
}

// Invalidate forces the next Snapshot call to rebuild.
func (s *Services) Invalidate() {
	s.mu.Lock()
	s.snapAt = time.Time{}
	s.mu.Unlock()
	s.unhashedMu.Lock()
	s.unhashedAt = time.Time{}
	s.unhashedMu.Unlock()
}

func settingsKey(s pipeline.Settings) string {
	return stringOf(strings.Join(toStrings(s.UploadInclude), ","), "") + "|" +
		stringOf(strings.Join(toStrings(s.UploadExclude), ","), "") + "|" +
		boolKey(s.IncludeVideo) + "|" + boolKey(s.LivePhotos) + "|" + s.AlbumMode
}

func boolKey(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (s *Services) countUnhashedCached(ctx context.Context, include, exclude []string) (int, int) {
	key := strings.Join(include, ",") + "|" + strings.Join(exclude, ",")
	s.unhashedMu.Lock()
	if !s.unhashedAt.IsZero() && s.unhashedKey == key && time.Since(s.unhashedAt) < 2*time.Second {
		inSc, inDl := s.unhashedInScope, s.unhashedDl
		s.unhashedMu.Unlock()
		return inSc, inDl
	}
	s.unhashedMu.Unlock()

	inSc, inDl, err := pipeline.CountUnhashed(ctx, s.pool.Reader, s.Mounts(), include, exclude)
	if err != nil {
		return 0, 0
	}
	s.unhashedMu.Lock()
	s.unhashedAt = time.Now()
	s.unhashedKey = key
	s.unhashedInScope = inSc
	s.unhashedDl = inDl
	s.unhashedMu.Unlock()
	return inSc, inDl
}

// readinessView computes the readiness payload used by the overview/upload/download views.
func (s *Services) readinessView(ctx context.Context) map[string]any {
	synoProg := s.hub.ProgressOf("index")
	remoteProg := s.hub.ProgressOf("remote")
	synoRunning := synoProg.Running
	remoteRunning := remoteProg.Running
	settings := s.PipelineSettings(ctx)
	all, _ := s.store.All(ctx)
	mounts := s.Mounts()
	hasMounts := len(mounts) > 0
	synoConfigured := synoActiveConfig(all)
	synoSynced := s.synoSynced()
	remoteSynced := s.remoteSynced()
	idxFile := s.env.RemoteIndexFile
	if all, err := s.store.All(ctx); err == nil {
		if v := strings.TrimSpace(stringOf(all["remote_index_path"], "")); v != "" {
			if resolved, ok := gphotos.SafeIndexPath(s.env.DataDir, v); ok {
				idxFile = resolved
			}
		}
	}
	providerOK := (idxFile != "" && fileExists(idxFile)) || len(s.env.GpmcCommand) > 0 || s.accountActive(ctx)
	inScope, inDl := s.countUnhashedCached(ctx, settings.UploadInclude, settings.UploadExclude)
	r := pipeline.ComputeReadiness(pipeline.ReadinessInput{
		HasMounts:      hasMounts,
		SynoConfigured: synoConfigured, SynoSynced: synoSynced, SynoRunning: synoRunning,
		SynoETA: synoProg.ETASec, RemoteRunning: remoteRunning, RemoteETA: remoteProg.ETASec,
		RemoteSynced: remoteSynced, ProviderOK: providerOK,
		ProviderErr:     providerErr(providerOK),
		ScopeDirty:      s.scopeDirty(),
		UnhashedInScope: inScope, UnhashedDownloadCandidates: inDl,
	})
	return map[string]any{
		"ready": r.Ready, "reconciled": r.Reconciled,
		"has_mounts": hasMounts, "syno_configured": synoConfigured,
		"syno_synced": r.SynoSynced, "remote_synced": r.RemoteSynced,
		"syno_running": r.SynoRunning, "remote_running": r.RemoteRunning,
		"scope_dirty":                  r.ScopeDirty,
		"unhashed_in_scope":            r.UnhashedInScope,
		"unhashed_download_candidates": r.UnhashedDownloadCandidates,
		"upload_ready":                 r.UploadReady, "upload_reason": r.UploadReason,
		"download_ready": r.DownloadReady, "download_reason": r.DownloadReason,
	}
}

func providerErr(ok bool) string {
	if ok {
		return ""
	}
	return "请先登录 Google 账号或导入云端索引"
}

// synoSynced reports whether a library scan has ever run to completion.
// Row counts cannot answer this: a canceled scan has already inserted most of
// the library, which used to make a half-finished index look "indexed".
func (s *Services) synoSynced() bool {
	ctx := context.Background()
	var value string
	err := s.pool.Reader.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='index_state'").Scan(&value)
	if err == nil {
		switch strings.TrimSpace(value) {
		case "completed":
			return true
		case "incomplete":
			// A scan was canceled after writing rows; those rows must not be
			// mistaken for a finished index.
			return false
		}
	}
	// Installations scanned before the marker existed: a populated index with
	// no scan currently running is treated as completed so they are not asked
	// to re-scan tens of thousands of files for nothing.
	if s.hub.ProgressOf("index").Running {
		return false
	}
	var n int
	_ = s.pool.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets WHERE deleted_at IS NULL").Scan(&n)
	return n > 0
}

func (s *Services) remoteSynced() bool {
	var n int
	_ = s.pool.Reader.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM remote_assets").Scan(&n)
	return n > 0
}

// accountActive reports whether a Google account is logged in. The account
// lives in the encrypted gotohp credential file, not in the secrets table
// (which only holds the web password), so the real credential file is read.
func (s *Services) accountActive(ctx context.Context) bool {
	s.mu.RLock()
	mgr := s.accounts
	s.mu.RUnlock()
	if mgr == nil {
		return false
	}
	return mgr.Status(ctx).Active != ""
}

func (s *Services) scopeDirty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dirty
}

// MarkScopeDirty flags that the upload scope changed and a re-hash is pending.
func (s *Services) MarkScopeDirty() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	s.Invalidate()
}

// ClearScopeDirty marks the re-hash as finished.
func (s *Services) ClearScopeDirty() {
	s.mu.Lock()
	s.dirty = false
	s.mu.Unlock()
}

// ScopeState returns the tree checkbox state for a directory path.
func (s *Services) ScopeState(ctx context.Context, path string) string {
	settings := s.PipelineSettings(ctx)
	return paths.State(path, paths.Clean(toStrings(settings.UploadInclude)), paths.Clean(toStrings(settings.UploadExclude)))
}
