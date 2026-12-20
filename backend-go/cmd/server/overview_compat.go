package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
)

func formatSynoProgress(p hub.Progress, lastSync string) map[string]any {
	out := map[string]any{
		"running":          p.Running,
		"phase":            p.Phase,
		"files":            p.Done,
		"total":            p.Total,
		"hashed":           p.Done,
		"hash_total":       p.Total,
		"hash_bytes_done":  p.BytesDone,
		"hash_bytes_total": p.BytesTotal,
		"folders_done":     p.FoldersDone,
		"folders_total":    p.FoldersTotal,
		"speed_bps":        p.SpeedBPS,
		"rate":             p.Rate,
		"eta_sec":          p.ETASec,
		"started_at":       p.StartedAt,
		"finished_at":      p.FinishedAt,
		"error":            p.Error,
	}
	if p.ETASec > 0 {
		out["eta_seconds"] = int64(p.ETASec)
	}
	if !p.Running && lastSync != "" {
		out["finished_at"] = lastSync
	}
	return out
}

func formatRemoteProgress(p hub.Progress) map[string]any {
	out := map[string]any{
		"running":       p.Running,
		"phase":         p.Phase,
		"items":         p.Done,
		"total":         p.Total,
		"items_per_sec": p.ItemsPerSec,
		"rate":          p.Rate,
		"eta_sec":       p.ETASec,
		"started_at":    p.StartedAt,
		"finished_at":   p.FinishedAt,
		"error":         p.Error,
	}
	if p.ETASec > 0 {
		out["eta_seconds"] = int64(p.ETASec)
	}
	// "finishing" marks the brief reconcile pass after all rows are written, so
	// the UI can label it instead of showing a full bar with no explanation.
	if p.Running && p.Total > 0 && p.Done >= p.Total {
		out["finishing"] = true
	}
	return out
}

// buildOverviewView constructs the UI-compatible overview payload from the
// in-memory pipeline snapshot (no heavy scans on the read path).
func (s *server) buildOverviewView() map[string]any {
	ctx := context.Background()
	snap := s.services.Snapshot(ctx)

	mounts := []map[string]any{}
	for _, name := range snap.Mounts {
		st := snap.MountStats[name]
		mounts = append(mounts, map[string]any{
			"name": name, "files": st.Files, "size": st.Size, "read_only": true,
			"stats": st, "is_download": s.env.DownloadMount != "" && name == s.env.DownloadMount,
		})
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i]["name"].(string) < mounts[j]["name"].(string) })

	account := map[string]any{"active": nil, "accounts": []any{}}
	acct := s.accountStatus(ctx)
	if acct.Active != "" {
		account["active"] = acct.Active
	}
	list := make([]any, 0, len(acct.Accounts))
	for _, a := range acct.Accounts {
		list = append(list, map[string]any{"email": a.Email, "active": a.Active})
	}
	account["accounts"] = list

	dlCounts := map[string]any{}
	rows, err := s.pool.Reader.Query("SELECT download_status, COUNT(*) FROM remote_assets GROUP BY download_status")
	if err == nil {
		for rows.Next() {
			var st string
			var n int
			if rows.Scan(&st, &n) == nil {
				dlCounts[st] = n
			}
		}
		rows.Close()
	}

	readiness := s.services.readinessView(ctx)
	total := snap.Total
	synoProg := s.hub.ProgressOf("index")
	remoteProg := s.hub.ProgressOf("remote")
	synoLast := s.synoLastSync(ctx)

	upload := s.uploadStatusWithPreSync(ctx)
	downloadStatus := s.downloadStatusWithPreSync(ctx)
	mountStats := map[string]any{}
	for name, st := range snap.MountStats {
		mountStats[name] = st
	}

	autoRefresh := s.autoRefreshPolicy(ctx)
	return map[string]any{
		"version": config.Version, "mounts": mounts, "download_mount": s.env.DownloadMount,
		"account": account,
		"library": map[string]any{"total": total, "mounts": mountStats},
		"upload":  upload,
		"syno":    formatSynoProgress(synoProg, synoLast),
		"download": map[string]any{
			"counts":   dlCounts,
			"provider": remoteProvider(s),
			// account_signed_in reflects the real credential, which is what
			// "signed in" means to the user. Provider only says whether a
			// cloud source is configured, so it must not drive this label.
			"account_signed_in": s.currentAccount() != "",
			"last_sync":         s.gphotos.LastSync(ctx),
			"status":            downloadStatus,
			"progress":          formatRemoteProgress(remoteProg),
		},
		"readiness":        readiness,
		"auto_upload_in":   s.getAutoUploadIn(),
		"auto_download_in": s.getAutoDownloadIn(),
		"auto_refresh":     autoRefresh,
		"safety": map[string]any{
			"real_block": s.env.RealUploadBlock(), "download_block": s.env.RealDownloadBlock(),
		},
		"logs_24h":     s.services.log.Counts24h(),
		"gen":          snapGen(s),
		"action_label": map[string]string{"idle": "刷新索引", "busy": "正在刷新…"},
	}
}

func snapGen(s *server) uint64 { return uint64(s.hub.Load().Gen) }

func (s *server) currentAccount() string {
	return s.accountStatus(context.Background()).Active
}

func remoteProvider(s *server) string {
	if name := s.gphotos.ProviderName(); name != "" {
		return name
	}
	return ""
}

// handleOverview serves the cached overview view (pure memory, < 1 ms).
func (s *server) handleOverview(w http.ResponseWriter, r *http.Request) {
	s.json(w, 200, s.cachedOverview())
}

func (s *server) cachedLiveMeta(ctx context.Context) (string, map[string]any) {
	s.liveMetaMu.Lock()
	if s.liveMetaReadiness != nil && time.Since(s.liveMetaAt) < time.Second {
		synoLast, readiness := s.liveMetaSynoLast, s.liveMetaReadiness
		s.liveMetaMu.Unlock()
		return synoLast, readiness
	}
	s.liveMetaMu.Unlock()

	synoLast := s.synoLastSync(ctx)
	readiness := s.services.readinessView(ctx)

	s.liveMetaMu.Lock()
	s.liveMetaSynoLast = synoLast
	s.liveMetaReadiness = readiness
	s.liveMetaAt = time.Now()
	s.liveMetaMu.Unlock()
	return synoLast, readiness
}

func (s *server) autoRefreshPolicy(ctx context.Context) map[string]any {
	all, _ := s.services.store.All(ctx)
	synoWatch := boolOf(all["syno_watch"], true)
	synoSec := intOf(all["syno_watch_interval_sec"], 30)
	if !synoWatch || synoSec < 0 {
		synoSec = 0
	}
	synoConfigured := synoActiveConfig(all)
	watchMode := "local"
	if synoConfigured {
		watchMode = "synology"
	}
	autoUp := boolOf(all["auto_upload"], false)
	effSynoSec := synoSec
	if autoUp && effSynoSec == 0 {
		effSynoSec = 60
	}
	if !synoConfigured && effSynoSec > 0 && effSynoSec < 300 {
		effSynoSec = 300
	}
	remoteMin := clampInt(intOf(all["remote_sync_interval_min"], 0), 0, 10080)
	autoDl := boolOf(all["auto_download"], false)
	effRemoteMin := int(s.effectiveRemoteSyncInterval(ctx) / time.Minute)
	return map[string]any{
		"syno_watch":               synoWatch,
		"syno_watch_interval_sec":  synoSec,
		"effective_syno_sec":       effSynoSec,
		"watch_mode":               watchMode,
		"remote_sync_interval_min": remoteMin,
		"effective_remote_min":     effRemoteMin,
		"auto_upload":              autoUp,
		"auto_download":            autoDl,
	}
}

// buildLiveView returns the isolated 100ms live status payload with 1s cached SQLite metadata.
func (s *server) buildLiveView() map[string]any {
	ctx := context.Background()
	live := s.hub.Live()
	synoProg := s.hub.ProgressOf("index")
	remoteProg := s.hub.ProgressOf("remote")
	synoLast, readiness := s.cachedLiveMeta(ctx)
	return map[string]any{
		"syno":              formatSynoProgress(synoProg, synoLast),
		"download_progress": formatRemoteProgress(remoteProg),
		"upload":            s.uploadStatusWithPreSync(ctx),
		"download":          s.downloadStatusWithPreSync(ctx),
		"readiness":         readiness,
		"auto_upload_in":    s.getAutoUploadIn(),
		"auto_download_in":  s.getAutoDownloadIn(),
		"auto_refresh":      s.autoRefreshPolicy(ctx),
		"transfer_active":   s.isTransferBusy(),
		"kind":              live.Kind, "phase": live.Phase, "running": live.Running,
		"done": live.Done, "total": live.Total, "rate": live.Rate, "eta_sec": live.ETASec,
	}
}

// handleLibraryTree returns the folder tree with per-directory statistics.
func (s *server) handleLibraryTree(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap := s.services.Snapshot(ctx)
	path := r.URL.Query().Get("path")
	settings := s.services.PipelineSettings(ctx)
	include := pathsClean(toStrings(settings.UploadInclude))
	exclude := pathsClean(toStrings(settings.UploadExclude))

	children := snap.Tree(path)
	for _, node := range children {
		node["upload"] = pathsState(node["path"].(string), include, exclude)
	}
	selfStats := snap.SubtreeByDir[path]
	self := map[string]any{
		"path": path, "name": path, "has_children": len(children) > 0,
		"stats": selfStats, "upload": pathsState(path, include, exclude),
	}
	loose := snap.LooseByDir[path]
	downloadUpload := pathsState(s.env.DownloadMount, include, exclude)
	s.json(w, 200, map[string]any{
		"path": path, "self": self, "children": children,
		"loose_files":           loose,
		"download_mount":        s.env.DownloadMount,
		"download_mount_upload": downloadUpload,
	})
}

// handleLibraryFiles returns the paginated file list.
func (s *server) handleLibraryFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap := s.services.Snapshot(ctx)
	q := r.URL.Query()
	page := 1
	size := 100
	if v := q.Get("page"); v != "" {
		page = intOf(v, 1)
	}
	if v := q.Get("size"); v != "" {
		size = intOf(v, 100)
	}
	items, total := snap.Files(q.Get("path"), q.Get("status"), q.Get("q"), page, size)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeJSON(w, map[string]any{"items": items, "total": total, "page": page, "size": size})
}

func writeJSON(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}
