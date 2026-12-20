package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/transfer"
)

func serverTZLabel() string {
	now := time.Now()
	_, offset := now.Zone()
	tz := strings.TrimSpace(os.Getenv("TZ"))
	if tz == "" {
		tz = now.Location().String()
	}
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hours := offset / 3600
	mins := (offset % 3600) / 60
	var offStr string
	if mins == 0 {
		offStr = fmt.Sprintf("UTC%s%d", sign, hours)
	} else {
		offStr = fmt.Sprintf("UTC%s%d:%02d", sign, hours, mins)
	}
	if tz == "" || tz == "Local" {
		return offStr
	}
	return fmt.Sprintf("%s (%s)", tz, offStr)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// handleUploadInfo returns the upload page view from the in-memory snapshot.
func (s *server) handleUploadInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap := s.services.Snapshot(ctx)
	settings := s.services.PipelineSettings(ctx)
	all, _ := s.services.store.All(ctx)
	active := s.uploader.IsActive()
	size := int64(0)
	for _, u := range snap.Units {
		size += u.Size
	}
	failed := 0
	for _, row := range snap.Rows {
		if row.Status == "failed" {
			failed++
		}
	}
	stPayload := s.uploadStatusWithPreSync(ctx)
	s.json(w, 200, map[string]any{
		"queue": map[string]any{
			"units": len(snap.Units), "size": size, "size_text": humanBytes(size),
			"live": snap.Total.LiveUnits,
		},
		"failed_count":   failed,
		"include":        settings.UploadInclude,
		"exclude":        settings.UploadExclude,
		"album":          stringOf(all["album"], ""),
		"album_mode":     settings.AlbumMode,
		"include_video":  settings.IncludeVideo,
		"live_photos":    settings.LivePhotos,
		"threads":        intOf(all["threads"], 16),
		"threads_max":    16,
		"auto_upload":    boolOf(all["auto_upload"], false),
		"upload_window":  stringOf(all["upload_window"], ""),
		"server_tz":      serverTZLabel(),
		"status":         stPayload,
		"runs":           s.uploader.Runs(ctx, 10),
		"real_block":     s.env.RealUploadBlock(),
		"readiness":      s.services.readinessView(ctx),
		"auto_upload_in": s.getAutoUploadIn(),
		// R4: transfer settings controls are locked by the client whenever upload or download is active.
		"album_locked":    active || s.getPreSyncKind() == "upload",
		"transfer_active": s.isTransferBusy(),
		"live":            s.hub.ProgressOf("upload"),
	})
}

// handleUploadControl starts an upload batch with frozen album settings (R4).
func (s *server) handleUploadControl(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.downloader.IsActive() || s.getPreSyncKind() == "download" {
		s.json(w, 409, map[string]string{"detail": "云端下载进行中，暂不可开始上传"})
		return
	}
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		s.json(w, 409, map[string]string{"detail": "上传中不可修改相册设置"})
		return
	}
	var body struct {
		Mode  string `json:"mode"`
		Limit int    `json:"limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Mode == "" {
		body.Mode = "simulate"
	}
	if err := s.startUploadWithPreSync(ctx, body.Mode, body.Limit); err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 202, map[string]any{"accepted": true})
}

// handleUploadRetry restarts the upload with only the failed units.
func (s *server) handleUploadRetry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.downloader.IsActive() || s.getPreSyncKind() == "download" {
		s.json(w, 409, map[string]string{"detail": "云端下载进行中，暂不可开始上传"})
		return
	}
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		s.json(w, 409, map[string]string{"detail": "已有上传任务在进行"})
		return
	}
	var body struct {
		Mode  string `json:"mode"`
		Limit int    `json:"limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Mode == "" {
		body.Mode = "simulate"
	}
	all, _ := s.services.store.All(ctx)
	settings := s.services.PipelineSettings(ctx)
	snap := s.services.Snapshot(ctx)
	failed := map[int64]bool{}
	for _, row := range snap.Rows {
		if row.Status == "failed" {
			failed[row.ID] = true
		}
	}
	var units []pipeline.Unit
	for _, u := range snap.Units {
		for _, id := range u.PendingIDs {
			if failed[id] {
				units = append(units, u)
				break
			}
		}
	}
	if len(units) == 0 {
		s.json(w, 200, map[string]any{"accepted": false, "detail": "没有失败的项目需要重试"})
		return
	}
	proxy := ""
	if boolOf(all["proxy_enabled"], true) {
		proxy = stringOf(all["proxy"], "")
	}
	opts := transfer.StartOptions{
		Mode: body.Mode, Limit: body.Limit, AlbumMode: settings.AlbumMode,
		Album: stringOf(all["album"], ""), Proxy: proxy,
		Threads: intOf(all["threads"], 16), Live: settings.LivePhotos,
		Window: stringOf(all["upload_window"], ""), Units: units,
	}
	s.preSyncMu.Lock()
	defer s.preSyncMu.Unlock()
	if s.isTransferBusyLocked() {
		s.json(w, 409, map[string]string{"detail": "已有上传或下载任务在进行"})
		return
	}
	s.clearManualStopCooldown("upload")
	if err := s.uploader.Start(ctx, opts); err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 202, map[string]any{"accepted": true, "units": len(units)})
}

func (s *server) handleUploadSimple(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.URL.Path {
	case "/api/upload/pause":
		err = s.uploader.Pause()
	case "/api/upload/resume":
		err = s.uploader.Resume()
	case "/api/upload/stop":
		if s.cancelPreSync("upload") {
			s.setManualStopCooldown("upload", 10*time.Minute)
			s.json(w, 200, map[string]any{"ok": true, "state": "idle"})
			return
		}
		err = s.uploader.Stop()
		if err == nil {
			s.setManualStopCooldown("upload", 10*time.Minute)
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 200, map[string]any{"ok": true, "state": string(s.uploader.State())})
}

func (s *server) handleDownloadInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	all, _ := s.services.store.All(ctx)
	counts := map[string]int{}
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
	albums := []map[string]any{}
	aRows, aErr := s.pool.Reader.QueryContext(ctx,
		"SELECT remote_album, COUNT(*) AS n FROM remote_assets WHERE COALESCE(remote_album,'') <> '' GROUP BY remote_album ORDER BY n DESC, remote_album")
	if aErr == nil {
		defer aRows.Close()
		for aRows.Next() {
			var album string
			var n int
			if aRows.Scan(&album, &n) == nil {
				albums = append(albums, map[string]any{"remote_album": album, "n": n})
			}
		}
	}
	dlAlbum := stringOf(all["download_album"], "")
	dlFrom := stringOf(all["download_date_from"], "")
	dlTo := stringOf(all["download_date_to"], "")
	filtPending, filtFailed := s.downloader.FilteredCounts(ctx, dlAlbum, dlFrom, dlTo)
	minFreeGB := intOf(all["download_min_free_gb"], 20)
	disk := transfer.ProbeDisk(s.env.DownloadDir, minFreeGB)

	remoteProg := s.hub.ProgressOf("remote")
	summary := map[string]any{
		"counts": counts, "last_sync": s.gphotos.LastSync(ctx),
		"provider": remoteProvider(s),
		"progress": formatRemoteProgress(remoteProg),
		"albums":   albums,
	}
	s.json(w, 200, map[string]any{
		"summary":    summary,
		"status":     s.downloadStatusWithPreSync(ctx),
		"runs":       s.downloader.Runs(ctx, 10),
		"real_block": s.env.RealDownloadBlock(),
		"dir":        s.env.DownloadDir,
		"mount":      s.env.DownloadMount,
		"disk":       disk,
		"readiness":  s.services.readinessView(ctx),
		"filtered":   map[string]any{"pending": filtPending, "failed": filtFailed},
		"settings": map[string]any{
			"album": dlAlbum, "date_from": dlFrom, "date_to": dlTo,
			"auto_download":        boolOf(all["auto_download"], false),
			"window":               stringOf(all["download_window"], ""),
			"verify_sha1":          boolOf(all["download_verify_sha1"], true),
			"min_free_gb":          minFreeGB,
			"threads":              clampInt(intOf(all["download_threads"], 16), 1, 16),
			"threads_max":          16,
			"remote_index_path":    stringOf(all["remote_index_path"], ""),
			"layout":               stringOf(all["download_layout"], "ym"),
			"remote_index_default": s.env.RemoteIndexFile,
			"remote_index_active":  s.gphotos.IndexFile(ctx),
		},
		"threads":          clampInt(intOf(all["download_threads"], 16), 1, 16),
		"threads_max":      16,
		"auto_download_in": s.getAutoDownloadIn(),
		"collision_copy":   "正在核对疑似重复文件，完成后解锁下载",
		"server_tz":        serverTZLabel(),
		"transfer_active":  s.isTransferBusy(),
		"live":             remoteProg,
	})
}

func (s *server) handleDownloadControl(w http.ResponseWriter, r *http.Request) {
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		s.json(w, 409, map[string]string{"detail": "上传进行中，暂不可开始下载"})
		return
	}
	var body struct {
		Mode  string `json:"mode"`
		Limit int    `json:"limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Mode == "" {
		body.Mode = "simulate"
	}
	if err := s.startDownloadWithPreSync(r.Context(), body.Mode, body.Limit); err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 202, map[string]any{"accepted": true})
}

// handleDownloadRetry restarts the download with only the failed remote items.
func (s *server) handleDownloadRetry(w http.ResponseWriter, r *http.Request) {
	if s.uploader.IsActive() || s.getPreSyncKind() == "upload" {
		s.json(w, 409, map[string]string{"detail": "上传进行中，暂不可开始下载"})
		return
	}
	if s.downloader.IsActive() || s.getPreSyncKind() == "download" {
		s.json(w, 409, map[string]string{"detail": "已有下载任务在进行"})
		return
	}
	var body struct {
		Mode  string `json:"mode"`
		Limit int    `json:"limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Mode == "" {
		body.Mode = "simulate"
	}
	s.preSyncMu.Lock()
	defer s.preSyncMu.Unlock()
	if s.isTransferBusyLocked() {
		s.json(w, 409, map[string]string{"detail": "已有上传或下载任务在进行"})
		return
	}
	var failed int
	_ = s.pool.Reader.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM remote_assets WHERE download_status='failed'").Scan(&failed)
	if failed == 0 {
		s.json(w, 200, map[string]any{"accepted": false, "detail": "没有失败的项目需要重试"})
		return
	}
	if _, err := s.pool.Writer.ExecContext(r.Context(), "UPDATE remote_assets SET download_status='pending' WHERE download_status='failed'"); err != nil {
		s.fail(w, err)
		return
	}
	s.clearManualStopCooldown("download")
	if err := s.downloader.Start(r.Context(), body.Mode, body.Limit); err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 202, map[string]any{"accepted": true, "failed": failed})
}

func (s *server) handleDownloadSimple(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.URL.Path {
	case "/api/download/pause":
		err = s.downloader.Pause()
	case "/api/download/resume":
		err = s.downloader.Resume()
	case "/api/download/stop":
		if s.cancelPreSync("download") {
			s.setManualStopCooldown("download", 10*time.Minute)
			s.json(w, 200, map[string]any{"ok": true, "state": "idle"})
			return
		}
		err = s.downloader.Stop()
		if err == nil {
			s.setManualStopCooldown("download", 10*time.Minute)
		}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, 200, map[string]any{"ok": true, "state": string(s.downloader.State())})
}

func (s *server) handleUploadRunFailures(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/api/upload/runs/")
	idStr = strings.TrimSuffix(idStr, "/failures")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || id <= 0 {
		s.json(w, 400, map[string]string{"detail": "运行编号不对"})
		return
	}
	s.json(w, 200, s.uploader.Failures(r.Context(), id))
}

func (s *server) handleDownloadRunFailures(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/api/download/runs/")
	idStr = strings.TrimSuffix(idStr, "/failures")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || id <= 0 {
		s.json(w, 400, map[string]string{"detail": "运行编号不对"})
		return
	}
	s.json(w, 200, s.downloader.Failures(r.Context(), id))
}

var _ = context.Background
var _ = pipeline.Unit{}
