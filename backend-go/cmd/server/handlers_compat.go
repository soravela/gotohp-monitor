package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gotohp-monitor/internal/auth"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/monitor"
	"gotohp-monitor/internal/paths"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/synofoto"
)

func pathsClean(list []string) []string         { return paths.Clean(list) }
func pathsState(p string, i, e []string) string { return paths.State(p, i, e) }

func (s *server) handleSidebar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap := s.services.Snapshot(ctx)
	account := map[string]any{"active": nil}
	if email := s.currentAccount(); email != "" {
		account["active"] = email
	}
	s.json(w, 200, map[string]any{
		"local":    snap.Total.Files,
		"remote":   s.remoteCount(ctx),
		"upload":   map[string]any{"state": string(s.uploader.State()), "active": s.uploader.IsActive(), "queued": len(snap.Units)},
		"download": map[string]any{"state": string(s.downloader.State()), "active": s.downloader.IsActive(), "pending": s.pendingDownloadCount(ctx)},
		"account":  account,
		"version":  config.Version,
	})
}

func (s *server) remoteCount(ctx context.Context) int {
	var n int
	_ = s.pool.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_assets").Scan(&n)
	return n
}

func (s *server) pendingDownloadCount(ctx context.Context) int {
	var n int
	_ = s.pool.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_assets WHERE download_status='pending'").Scan(&n)
	return n
}

func (s *server) synoLastSync(ctx context.Context) string {
	var maxTS sql.NullString
	if err := s.pool.Reader.QueryRowContext(ctx,
		"SELECT MAX(updated_at) FROM assets WHERE deleted_at IS NULL AND source='synology'").Scan(&maxTS); err == nil && maxTS.Valid {
		return maxTS.String
	}
	snap := s.hub.Load()
	if !snap.BuiltAt.IsZero() {
		return snap.BuiltAt.UTC().Format(time.RFC3339)
	}
	return ""
}

func (s *server) logsQueryWhere(r *http.Request) (string, []any) {
	q := r.URL.Query()
	where, args := "1=1", []any{}
	if level := q.Get("level"); level != "" {
		where += " AND level=?"
		args = append(args, level)
	}
	if source := q.Get("source"); source != "" {
		where += " AND source=?"
		args = append(args, source)
	}
	if runIDStr := q.Get("run_id"); runIDStr != "" {
		if rid, err := strconv.ParseInt(runIDStr, 10, 64); err == nil && rid > 0 {
			where += " AND run_id=?"
			args = append(args, rid)
		}
	}
	if search := q.Get("q"); search != "" {
		where += " AND message LIKE ?"
		args = append(args, "%"+search+"%")
	}
	return where, args
}

// handleLogs returns a paginated log page: {items, total, page, pages, max_rows}.
func (s *server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := 1, 20
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}
	if v := q.Get("size"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			size = n
		}
	}
	where, args := s.logsQueryWhere(r)
	var total int
	_ = s.pool.Reader.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM logs WHERE "+where, args...).Scan(&total)
	if total > 500 {
		total = 500
	}
	pages := (total + size - 1) / size
	if pages < 1 {
		pages = 1
	}
	rows, err := s.pool.Reader.QueryContext(r.Context(),
		"SELECT id, ts, level, source, message, COALESCE(data,''), COALESCE(run_id,0) FROM logs WHERE "+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(append([]any{}, args...), size, (page-1)*size)...)
	if err != nil {
		s.json(w, 200, map[string]any{"items": []any{}, "total": 0, "page": page, "pages": 1, "max_rows": 500})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, runID int64
		var ts, level, source, message, data string
		if rows.Scan(&id, &ts, &level, &source, &message, &data, &runID) == nil {
			entry := map[string]any{"id": id, "ts": ts, "level": level, "source": source, "message": message}
			if data != "" {
				entry["data"] = data
			}
			if runID > 0 {
				entry["run_id"] = runID
			}
			out = append(out, entry)
		}
	}
	s.json(w, 200, map[string]any{"items": out, "total": total, "page": page, "pages": pages, "max_rows": 500})
}

// handleLogsExport downloads matching logs as a plain-text log file.
func (s *server) handleLogsExport(w http.ResponseWriter, r *http.Request) {
	where, args := s.logsQueryWhere(r)
	rows, err := s.pool.Reader.QueryContext(r.Context(),
		"SELECT ts, level, source, message, COALESCE(data,''), COALESCE(run_id,0) FROM logs WHERE "+where+" ORDER BY id DESC LIMIT 2000",
		args...)
	var sb strings.Builder
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var ts, level, source, message, data string
			var runID int64
			if rows.Scan(&ts, &level, &source, &message, &data, &runID) == nil {
				line := fmt.Sprintf("%s [%s] %s: %s", ts, strings.ToUpper(level), source, message)
				if runID > 0 {
					line += fmt.Sprintf(" (run=#%d)", runID)
				}
				if data != "" {
					line += " | " + data
				}
				sb.WriteString(line + "\n")
			}
		}
	}
	stamp := time.Now().Format("20060102-150405")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=gotohp-monitor-%s.log", stamp))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}

func (s *server) handleLogsClear(w http.ResponseWriter, r *http.Request) {
	if _, err := s.pool.Writer.ExecContext(r.Context(), "DELETE FROM logs"); err != nil {
		s.fail(w, err)
		return
	}
	s.invalidateOverview()
	s.json(w, 200, map[string]any{"ok": true})
}

func (s *server) handleSynoStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	settings, _ := s.store.All(ctx)
	enabled := boolOf(settings["syno_enabled"], false)
	loggedIn := boolOf(settings["syno_logged_in"], false)
	configured := synoActiveConfig(settings)
	var albumsCount, assetsCount int
	_ = s.pool.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM syno_albums").Scan(&albumsCount)
	_ = s.pool.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets WHERE deleted_at IS NULL AND source='synology'").Scan(&assetsCount)
	lastSync := s.synoLastSync(ctx)
	prog := formatSynoProgress(s.hub.ProgressOf("index"), lastSync)
	s.json(w, 200, map[string]any{
		"enabled":    enabled,
		"logged_in":  loggedIn,
		"configured": configured,
		"busy":       s.isTransferBusy() || s.monitor.IsRunning(),
		"account":    stringOf(settings["syno_account"], ""),
		"url":        stringOf(settings["syno_url"], ""),
		"shared":     boolOf(settings["syno_shared"], false),
		"has_mounts": len(s.services.Mounts()) > 0,
		"progress":   prog,
		"albums":     albumsCount,
		"assets":     assetsCount,
		"last_sync":  lastSync,
		"syno_watch": settings["syno_watch"],
	})
}

func (s *server) handleSynoLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.isTransferBusy() || s.monitor.IsRunning() {
		s.json(w, 409, map[string]string{"detail": "任务或索引进行中，暂不可登录或切换群晖账号"})
		return
	}
	if curAll, err := s.services.store.All(ctx); err == nil && boolOf(curAll["syno_logged_in"], false) {
		s.json(w, 409, map[string]string{"detail": "群晖 Photos 已登录，请先注销后再切换账号"})
		return
	}
	var body struct {
		URL      *string `json:"url"`
		Account  *string `json:"account"`
		Password *string `json:"password"`
		OTP      *string `json:"otp"`
		Shared   *bool   `json:"shared"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.URL != nil {
		_ = s.store.Set(ctx, "syno_url", strings.TrimSpace(*body.URL))
	}
	if body.Account != nil {
		_ = s.store.Set(ctx, "syno_account", strings.TrimSpace(*body.Account))
	}
	if body.Password != nil && *body.Password != "" {
		_ = s.store.Set(ctx, "syno_password", *body.Password)
	}
	if body.OTP != nil {
		_ = s.store.Set(ctx, "syno_otp", strings.TrimSpace(*body.OTP))
	}
	if body.Shared != nil {
		_ = s.store.Set(ctx, "syno_shared", *body.Shared)
	}

	all, err := s.services.store.All(ctx)
	if err != nil {
		s.json(w, 200, map[string]any{"ok": false, "logged_in": false, "error": err.Error()})
		return
	}
	synoURL := stringOf(all["syno_url"], "")
	synoAcct := stringOf(all["syno_account"], "")
	synoPass := stringOf(all["syno_password"], "")
	client, err := synofoto.NewClient(
		s.env,
		synoURL,
		synoAcct,
		synoPass,
		stringOf(all["syno_otp"], ""),
		boolOf(all["syno_shared"], false),
		s.pool.Writer, s.pool.Reader,
	)
	if err != nil {
		_ = s.store.Set(ctx, "syno_logged_in", false)
		s.setupSynoClient()
		s.monitor.NotifyConfigChanged()
		s.services.Invalidate()
		s.invalidateOverview()
		s.json(w, 200, map[string]any{"ok": false, "logged_in": false, "error": err.Error(), "steps": []any{}, "warnings": []any{}})
		return
	}
	res := client.Test(ctx, s.services.Mounts())
	ok, _ := res["ok"].(bool)
	if ok {
		_ = s.store.Set(ctx, "syno_enabled", true)
		_ = s.store.Set(ctx, "syno_logged_in", true)
		_ = s.store.Set(ctx, "syno_otp", "")
		s.services.log.Info(ctx, "synofoto", "群晖 Photos 登录成功："+synoAcct)
	} else {
		_ = s.store.Set(ctx, "syno_logged_in", false)
		errMsg, _ := res["error"].(string)
		if errMsg != "" {
			s.services.log.Warn(ctx, "synofoto", "群晖 Photos 登录失败："+errMsg)
		}
	}
	s.setupSynoClient()
	s.monitor.NotifyConfigChanged()
	s.services.Invalidate()
	s.invalidateOverview()
	res["logged_in"] = ok
	res["account"] = synoAcct
	res["url"] = synoURL
	res["shared"] = boolOf(all["syno_shared"], false)
	s.json(w, 200, res)
}

func (s *server) handleSynoLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.isTransferBusy() || s.monitor.IsRunning() {
		s.json(w, 409, map[string]string{"detail": "任务或索引进行中，暂不可注销群晖账号"})
		return
	}
	_ = s.store.Set(ctx, "syno_logged_in", false)
	_ = s.store.Set(ctx, "syno_account", "")
	_ = s.store.Set(ctx, "syno_password", "")
	_ = s.store.Set(ctx, "syno_otp", "")
	if curAll, err := s.store.All(ctx); err == nil {
		if sec := intOf(curAll["syno_watch_interval_sec"], 300); sec > 0 && sec < 300 {
			_ = s.store.Set(ctx, "syno_watch_interval_sec", 300)
		}
	}
	_, _ = s.pool.Writer.ExecContext(ctx, "DELETE FROM syno_album_items")
	_, _ = s.pool.Writer.ExecContext(ctx, "DELETE FROM syno_albums")
	// syno_item_id and syno_cache_key are specific to the account that was
	// just signed out. Kept, they would make thumbnails resolve against the
	// wrong library (or nothing) once another account is configured, until a
	// full rescan happens to overwrite them.
	_, _ = s.pool.Writer.ExecContext(ctx, "DELETE FROM syno_folders")
	_, _ = s.pool.Writer.ExecContext(ctx, "UPDATE assets SET syno_item_id=NULL, syno_cache_key=NULL, updated_at=? WHERE syno_item_id IS NOT NULL OR syno_cache_key IS NOT NULL", time.Now().UTC().Format(time.RFC3339))
	s.setupSynoClient()
	s.monitor.NotifyConfigChanged()
	s.services.Invalidate()
	s.invalidateOverview()
	s.services.log.Info(ctx, "synofoto", "已注销群晖 Photos 账号，切换为本地目录扫描模式")
	s.json(w, 200, map[string]any{"ok": true, "logged_in": false})
}

func (s *server) handleSynoTest(w http.ResponseWriter, r *http.Request) {
	s.handleSynoLogin(w, r)
}

func (s *server) handleUploadStatusCompat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.json(w, 200, map[string]any{
		"status":          s.uploadStatusWithPreSync(ctx),
		"runs":            s.uploader.Runs(ctx, 10),
		"readiness":       s.services.readinessView(ctx),
		"auto_upload_in":  s.getAutoUploadIn(),
		"transfer_active": s.isTransferBusy(),
		"live":            s.hub.ProgressOf("upload"),
	})
}

func (s *server) handleDownloadStatusCompat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts := map[string]any{}
	rows, err := s.pool.Reader.QueryContext(ctx, "SELECT download_status, COUNT(*) FROM remote_assets GROUP BY download_status")
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var status string
			var n int
			if rows.Scan(&status, &n) == nil {
				counts[status] = n
			}
		}
	}
	remoteProg := s.hub.ProgressOf("remote")
	s.json(w, 200, map[string]any{
		"summary":          map[string]any{"counts": counts, "last_sync": s.gphotos.LastSync(ctx)},
		"progress":         formatRemoteProgress(remoteProg),
		"status":           s.downloadStatusWithPreSync(ctx),
		"readiness":        s.services.readinessView(ctx),
		"runs":             s.downloader.Runs(ctx, 10),
		"auto_download_in": s.getAutoDownloadIn(),
		"transfer_active":  s.isTransferBusy(),
	})
}

func (s *server) handleDownloadItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := q.Get("status")
	search := q.Get("q")
	page, size := 1, 50
	if v := q.Get("page"); v != "" {
		fmt.Sscanf(v, "%d", &page)
	}
	if v := q.Get("size"); v != "" {
		fmt.Sscanf(v, "%d", &size)
	}
	if page < 1 {
		page = 1
	}
	if size <= 0 || size > 200 {
		size = 50
	}
	where, args := "1=1", []any{}
	if status != "" {
		where += " AND download_status=?"
		args = append(args, status)
	}
	if search != "" {
		where += " AND (filename LIKE ? OR media_key LIKE ?)"
		args = append(args, "%"+search+"%", "%"+search+"%")
	}
	var total int
	_ = s.pool.Reader.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM remote_assets WHERE "+where, args...).Scan(&total)
	query := "SELECT media_key, COALESCE(filename,''), COALESCE(size,0), download_status, COALESCE(sha1,''), COALESCE(taken_at,0), is_live, COALESCE(remote_album,''), COALESCE(local_rel,''), COALESCE(last_error,''), COALESCE(url,'') FROM remote_assets WHERE " + where + " ORDER BY COALESCE(taken_at,0) DESC, synced_at DESC LIMIT ? OFFSET ?"
	args = append(args, size, (page-1)*size)
	rows, err := s.pool.Reader.QueryContext(r.Context(), query, args...)
	if err != nil {
		s.json(w, 200, map[string]any{"items": []any{}, "total": 0})
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var mediaKey, filename, st, sha1, album, localRel, lastErr, urlStr string
		var sizeBytes, takenAt int64
		var isLive int
		if rows.Scan(&mediaKey, &filename, &sizeBytes, &st, &sha1, &takenAt, &isLive, &album, &localRel, &lastErr, &urlStr) == nil {
			items = append(items, map[string]any{
				"media_key": mediaKey, "filename": filename, "size": sizeBytes, "download_status": st,
				"sha1": sha1, "taken_at": takenAt, "is_live": isLive != 0,
				"remote_album": album, "local_rel": localRel, "last_error": lastErr,
				"has_url": urlStr != "",
			})
		}
	}
	s.json(w, 200, map[string]any{"items": items, "total": total, "page": page, "size": size})
}

func (s *server) handleDownloadItemStatus(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/api/download/items/")
	key = strings.TrimSuffix(key, "/status")
	var body struct {
		Status string `json:"status"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Status != "ignored" && body.Status != "pending" {
		s.json(w, 400, map[string]string{"detail": "状态只能是 ignored 或 pending"})
		return
	}
	var errMsg any
	if body.Status == "pending" {
		errMsg = "manual_pending"
	}
	res, err := s.pool.Writer.ExecContext(r.Context(),
		"UPDATE remote_assets SET download_status=?, last_error=? WHERE media_key=?",
		body.Status, errMsg, key)
	if err != nil {
		s.fail(w, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		s.json(w, 404, map[string]string{"detail": "云端索引里没有这一项"})
		return
	}
	s.invalidateOverview()
	s.json(w, 200, map[string]any{"media_key": key, "status": body.Status})
}

func (s *server) handleLibraryUploadScopeGet(w http.ResponseWriter, r *http.Request) {
	settings, _ := s.store.All(r.Context())
	s.json(w, 200, map[string]any{"include": settings["upload_include"], "exclude": settings["upload_exclude"]})
}

func (s *server) handleLibraryUploadScope(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.isTransferBusy() {
		s.json(w, 409, map[string]string{"detail": "上传或下载进行中，暂不可修改上传目录"})
		return
	}
	var body struct {
		Path string `json:"path"`
		On   bool   `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.fail(w, err)
		return
	}
	settings, _ := s.store.All(ctx)
	include := toStrings(settings["upload_include"])
	exclude := toStrings(settings["upload_exclude"])
	include, exclude = paths.Toggle(include, exclude, body.Path, body.On)
	if err := s.store.Set(ctx, "upload_include", include); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.Set(ctx, "upload_exclude", exclude); err != nil {
		s.fail(w, err)
		return
	}
	inScope, _, _ := pipeline.CountUnhashed(ctx, s.pool.Reader, s.services.Mounts(), include, exclude)
	if inScope > 0 {
		s.services.MarkScopeDirty()
		s.invalidateOverview()
		s.monitor.Trigger(monitor.Trigger{Kind: "scope-rehash", Reason: "上传范围变更补算"})
	} else {
		s.services.Invalidate()
		s.invalidateOverview()
	}
	s.services.log.Info(ctx, "upload", "上传范围变更："+body.Path)
	s.json(w, 200, map[string]any{"include": include, "exclude": exclude, "rehash_triggered": inScope > 0})
}

func (s *server) handleAssetStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := strings.TrimPrefix(r.URL.Path, "/api/assets/")
	key = strings.TrimSuffix(key, "/status")
	id, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
	if err != nil {
		s.json(w, 400, map[string]string{"detail": "文件编号不对"})
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Status != "ignored" && body.Status != "pending" {
		s.json(w, 400, map[string]string{"detail": "状态只能设为 ignored 或 pending"})
		return
	}
	var rel, status string
	err = s.pool.Reader.QueryRowContext(ctx,
		"SELECT rel, status FROM assets WHERE id = ? AND deleted_at IS NULL", id).Scan(&rel, &status)
	if errors.Is(err, sql.ErrNoRows) {
		s.json(w, 404, map[string]string{"detail": "文件不存在"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if status == "uploaded" || status == "remote_duplicate" {
		s.json(w, 409, map[string]string{"detail": "已上传的文件不能改状态"})
		return
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	if body.Status == "pending" {
		_, err = s.pool.Writer.ExecContext(ctx,
			"UPDATE assets SET status='pending', reason='retry', last_error=NULL, updated_at=? WHERE id=?", stamp, id)
	} else {
		_, err = s.pool.Writer.ExecContext(ctx,
			"UPDATE assets SET status='ignored', updated_at=? WHERE id=?", stamp, id)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.services.Invalidate()
	s.invalidateOverview()
	s.services.log.Info(ctx, "upload", "更新文件状态："+rel)
	s.json(w, 200, map[string]any{"id": id, "status": body.Status})
}

func (s *server) handleDownloadRefreshCompat(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	go s.syncRemote()
	s.json(w, 200, map[string]any{"started": true})
}

func (s *server) cancelRemoteSync() {
	s.remoteCancelMu.Lock()
	cancel := s.remoteCancel
	s.remoteCancel = nil
	s.remoteCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *server) syncRemote() {
	_ = s.syncRemoteWithReason(context.Background(), "")
}

func (s *server) syncRemoteWithReason(ctx context.Context, reason string) error {
	if s.resetting.Load() {
		return errors.New("容器正在初始化，请稍候")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.gphotos == nil {
		s.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "error", Running: false, Error: "云端同步组件未初始化"})
		return errors.New("云端同步组件未初始化")
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.remoteCancelMu.Lock()
	prevCancel := s.remoteCancel
	s.remoteCancelID++
	myID := s.remoteCancelID
	s.remoteCancel = cancel
	s.remoteCancelMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	defer func() {
		s.remoteCancelMu.Lock()
		if s.remoteCancelID == myID {
			s.remoteCancel = nil
		}
		s.remoteCancelMu.Unlock()
		cancel()
	}()
	if reason != "" && s.services != nil && s.services.log != nil {
		s.services.log.Info(runCtx, "download", reason)
	}
	n, err := s.gphotos.Sync(runCtx)
	if err != nil {
		if runCtx.Err() != nil {
			s.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "idle", Running: false})
			if s.services != nil {
				s.services.Invalidate()
				if s.services.log != nil {
					s.services.log.Info(context.Background(), "download", "已取消 Google 云端索引同步")
				}
			}
			s.invalidateOverview()
		} else if s.services != nil && s.services.log != nil {
			s.services.log.Warn(context.Background(), "download", "Google 云端索引刷新失败："+err.Error())
		}
		return err
	}
	if s.services != nil && s.services.log != nil {
		s.services.log.Info(context.Background(), "download", fmt.Sprintf("Google 云端索引同步完成：%d 项", n))
	}
	s.hub.Update(func(snap *hub.CatalogSnapshot) {
		snap.RemoteCount = s.gphotos.Count(context.Background())
	})
	s.services.Invalidate()
	s.invalidateOverview()
	return nil
}

// handlePipelineSync refreshes the index for the requested scope.
// scope: both (default) | syno | remote.
func (s *server) handlePipelineSync(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	ctx := r.Context()
	var body struct {
		Scope string `json:"scope"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	scope := strings.TrimSpace(body.Scope)
	if scope == "" {
		scope = "both"
	}
	remoteAvailable := s.services.accountActive(ctx) || len(s.env.GpmcCommand) > 0 || fileExists(s.gphotos.IndexFile(ctx))
	remoteStarted := false
	switch scope {
	case "both":
		s.monitor.Trigger(monitor.Trigger{Kind: "manual", Reason: "同步并对账"})
		if remoteAvailable {
			go s.syncRemote()
			remoteStarted = true
		}
	case "syno":
		s.monitor.Trigger(monitor.Trigger{Kind: "synofoto", Reason: "同步群晖索引"})
	case "remote":
		if !remoteAvailable {
			s.json(w, 409, map[string]string{"detail": "未登录 Google 账号或未导入云端索引，无法刷新云端"})
			return
		}
		go s.syncRemote()
		remoteStarted = true
	default:
		s.json(w, 400, map[string]string{"detail": "范围只能是 both / syno / remote"})
		return
	}
	// remote_skipped tells the UI why the Google index did not refresh, so an
	// unsigned-in user is told instead of seeing nothing happen.
	s.json(w, 200, map[string]any{"started": true, "scope": scope, "remote_started": remoteStarted, "remote_skipped": scope != "syno" && !remoteStarted})
}

func (s *server) handleSettingsReset(w http.ResponseWriter, r *http.Request) {
	if s.resetting.Load() {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	// Wiping settings mid-transfer would silently drop speed limits, Synology
	// credentials and upload scope that the running task depends on.
	if s.isTransferBusy() || s.getPreSyncKind() != "" {
		s.json(w, 409, map[string]string{"detail": "上传或下载进行中，暂不可恢复初始设置"})
		return
	}
	if s.monitor.IsRunning() {
		s.json(w, 409, map[string]string{"detail": "索引扫描进行中，暂不可恢复初始设置"})
		return
	}
	if _, err := s.pool.Writer.ExecContext(r.Context(), "DELETE FROM settings"); err != nil {
		s.fail(w, err)
		return
	}
	// Synology albums belong to the account that was just forgotten.
	_, _ = s.pool.Writer.ExecContext(r.Context(), "DELETE FROM syno_album_items")
	_, _ = s.pool.Writer.ExecContext(r.Context(), "DELETE FROM syno_albums")
	if old := s.synoClient(); old != nil {
		old.Logout(context.Background())
	}
	s.uploader.SetSpeedLimitMB(0)
	s.downloader.SetSpeedLimitMB(0)
	s.setAutoUploadIn(0)
	s.setAutoDownloadIn(0)
	s.setupSynoClient()
	s.monitor.NotifyConfigChanged()
	s.notifyRemoteSyncConfig()
	s.services.Invalidate()
	s.invalidateOverview()
	s.json(w, 200, map[string]any{"ok": true})
}

// handleFactoryReset wipes all container database state, credentials, and caches while leaving
// /library/* and /download_target photo files untouched. Active index scans are canceled and
// awaited cleanly before wiping; active uploads/downloads still block the reset.
func (s *server) handleFactoryReset(w http.ResponseWriter, r *http.Request) {
	if s.uploader.IsActive() || s.downloader.IsActive() {
		s.json(w, 409, map[string]string{"detail": "请先停止正在进行的上传或下载任务后再初始化容器"})
		return
	}
	if !s.resetting.CompareAndSwap(false, true) {
		s.json(w, 409, map[string]string{"detail": "容器正在初始化，请稍候"})
		return
	}
	defer s.resetting.Store(false)

	s.cancelPreSync("")
	if s.uploader.IsActive() || s.downloader.IsActive() {
		s.json(w, 409, map[string]string{"detail": "请先停止正在进行的上传或下载任务后再初始化容器"})
		return
	}
	s.monitor.Cancel()
	s.cancelRemoteSync()

	// Wait for the real workers, not the hub flags (a cancel request clears the
	// hub flag before the gpmc subprocess has actually exited).
	deadline := time.Now().Add(15 * time.Second)
	for s.monitor.IsRunning() || (s.gphotos != nil && s.gphotos.Syncing()) || s.getPreSyncKind() != "" {
		if time.Now().After(deadline) {
			s.json(w, 409, map[string]string{"detail": "正在中止索引任务超时，请稍后再试"})
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	tx, err := s.pool.Writer.BeginTx(r.Context(), nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	tables := []string{
		"syno_album_items", "syno_albums", "syno_folders",
		"run_items", "runs",
		"download_items", "download_runs", "download_ledger", "download_partials",
		"remote_assets", "remote_sync_state",
		"assets", "logs", "settings", "secrets", "sessions",
	}
	for _, tbl := range tables {
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM "+tbl); err != nil {
			_ = tx.Rollback()
			s.fail(w, err)
			return
		}
	}
	_, _ = tx.ExecContext(r.Context(), "DELETE FROM sqlite_sequence")
	if err := tx.Commit(); err != nil {
		s.fail(w, err)
		return
	}

	if s.env.GotohpConfig != "" {
		_ = os.Remove(s.env.GotohpConfig)
		gpDir := filepath.Dir(s.env.GotohpConfig)
		if s.env.DataDir != "" {
			if rel, relErr := filepath.Rel(s.env.DataDir, gpDir); relErr == nil && !strings.HasPrefix(rel, "..") && rel != "." {
				clearDirContents(gpDir)
			}
		}
	}
	clearDirContents(s.env.WorkDir)
	clearDirContents(s.env.LogDir())
	// gpmc keeps a per-account cache under /data/gpmc; it belongs to the account
	// that was just signed out and would otherwise survive the reset.
	clearDirContents(filepath.Join(s.env.DataDir, "gpmc"))

	s.setAutoUploadIn(0)
	s.setAutoDownloadIn(0)
	s.uploader.SetSpeedLimitMB(0)
	s.downloader.SetSpeedLimitMB(0)
	s.monitor.ResetCompletedAt()
	s.setupSynoClient()
	s.monitor.NotifyConfigChanged()
	s.notifyRemoteSyncConfig()
	s.hub.SetProgress(hub.Progress{Kind: "index", Phase: "idle", Running: false})
	s.hub.SetProgress(hub.Progress{Kind: "remote", Phase: "idle", Running: false})
	s.hub.Update(func(snap *hub.CatalogSnapshot) {
		snap.BuiltAt = time.Time{}
		snap.LocalCount = 0
		snap.RemoteCount = 0
		snap.DirStats = nil
		snap.UploadQueue = nil
		snap.DownloadList = nil
		snap.SetupOK = false
	})
	s.services.ClearScopeDirty()
	s.services.Invalidate()
	s.invalidateOverview()
	s.services.log.Info(context.Background(), "system", "容器已初始化，恢复为首次启动状态")

	http.SetCookie(w, &http.Cookie{
		Name:     auth.Cookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	s.json(w, 200, map[string]any{"ok": true, "reauth": s.env.AuthEnabled})
}

func clearDirContents(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func (s *server) handleSettingsTestProxy(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var body struct {
		Proxy string `json:"proxy"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	proxyStr := strings.TrimSpace(body.Proxy)
	if proxyStr == "" || strings.Contains(proxyStr, ":***@") {
		if all, err := s.services.store.All(ctx); err == nil {
			stored := strings.TrimSpace(stringOf(all["proxy"], ""))
			if proxyStr != "" && stored != "" {
				proxyStr = stored
			} else if proxyStr == "" && boolOf(all["proxy_enabled"], true) {
				proxyStr = stored
			}
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if proxyStr != "" {
		u, err := url.Parse(proxyStr)
		if err != nil {
			s.json(w, 200, map[string]any{"ok": false, "error": "代理地址格式不对：" + err.Error()})
			return
		}
		tr.Proxy = http.ProxyURL(u)
	} else {
		tr.Proxy = nil
	}
	client := &http.Client{Transport: tr, Timeout: 8 * time.Second}
	t0 := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.google.com/generate_204", nil)
	if err != nil {
		s.json(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	resp, err := client.Do(req)
	ms := time.Since(t0).Milliseconds()
	if err != nil {
		s.json(w, 200, map[string]any{"ok": false, "ms": ms, "error": err.Error()})
		return
	}
	_ = resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	errMsg := ""
	if !ok {
		errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	s.json(w, 200, map[string]any{"ok": ok, "status": resp.StatusCode, "ms": ms, "error": errMsg})
}

func (s *server) handleAlertsTest(w http.ResponseWriter, r *http.Request) {
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		var body struct {
			Channel string `json:"channel"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		channel = strings.TrimSpace(body.Channel)
	}
	if channel == "" {
		channel = "all"
	}
	out := s.alerts.Test(r.Context(), channel)
	failed := false
	resp := map[string]any{"result": out}
	for k, v := range out {
		resp[k] = v
		if m, ok := v.(map[string]any); ok {
			if okv, _ := m["ok"].(bool); !okv {
				failed = true
			}
		}
	}
	resp["ok"] = !failed
	s.json(w, 200, resp)
}

func (s *server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.fail(w, err)
		return
	}
	if !s.env.AuthEnabled {
		s.json(w, 403, map[string]string{"detail": "未启用访问密码，不能在页面修改"})
		return
	}
	ok, err := s.auth.CheckPW(body.Current)
	if err != nil || !ok {
		s.json(w, 401, map[string]string{"detail": "当前密码不对"})
		return
	}
	if err := s.auth.SetPW(body.New); err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 200, map[string]any{"ok": true})
}
