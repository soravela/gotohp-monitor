package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gotohp-monitor/internal/paths"
	"gotohp-monitor/internal/synofoto"
	"gotohp-monitor/internal/thumbs"
)

var previewExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true,
	".webp": true, ".avif": true, ".bmp": true,
}

const maxDirectPreviewBytes = 15 * 1024 * 1024

// synoActiveConfig reports whether Synology Photos enhancement is enabled, logged in, and has credentials.
func synoActiveConfig(all map[string]any) bool {
	return boolOf(all["syno_enabled"], false) &&
		boolOf(all["syno_logged_in"], false) &&
		stringOf(all["syno_url"], "") != "" &&
		stringOf(all["syno_account"], "") != "" &&
		stringOf(all["syno_password"], "") != ""
}

// setupSynoClient builds or clears the DSM client from the stored settings.
func (s *server) setupSynoClient() {
	all, err := s.services.store.All(s.requestCtx())
	if err != nil {
		return
	}
	if !synoActiveConfig(all) {
		s.synoMu.Lock()
		s.synoRef = nil
		s.synoMu.Unlock()
		s.monitor.SetSynoClient(nil)
		return
	}
	url := stringOf(all["syno_url"], "")
	account := stringOf(all["syno_account"], "")
	password := stringOf(all["syno_password"], "")
	otp := stringOf(all["syno_otp"], "")
	shared := boolOf(all["syno_shared"], false)
	client, err := synofoto.NewClient(s.env, url, account, password, otp, shared, s.pool.Writer, s.pool.Reader)
	if err != nil {
		return
	}
	s.synoMu.Lock()
	s.synoRef = client
	s.synoMu.Unlock()
	s.monitor.SetSynoClient(client)
}

// synoClient returns the configured DSM client (nil when not configured).
func (s *server) synoClient() *synofoto.Client {
	s.synoMu.RLock()
	defer s.synoMu.RUnlock()
	return s.synoRef
}

// requestCtx returns a bounded context for background work. Remote thumbnail
// fetches share a 3-slot semaphore; without a deadline one stalled Google or
// DSM request could hold a slot forever and block every thumbnail.
func (s *server) requestCtx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	// The caller only needs the context to expire; releasing the timer right
	// after the deadline keeps the resources bounded without a leaked cancel.
	time.AfterFunc(20*time.Second, cancel)
	return ctx
}

// handleSynoThumb serves a DSM thumbnail through the disk LRU cache.
func (s *server) handleSynoThumb(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	size := r.URL.Query().Get("size")
	if size != "xl" && size != "m" {
		size = "sm"
	}
	if id == "" {
		http.Error(w, "缺少 id", http.StatusBadRequest)
		return
	}
	parts := []string{"synofoto", id, size}
	s.thumbCache.ServeCached(w, r, parts, func() ([]byte, error) {
		return s.fetchSynoThumb(id, size)
	})
}

// handleLibraryThumb serves a local thumbnail through the disk LRU cache.
// Prefers Synology @eaDir thumbnails and never serves raw HEIC/RAW/video blobs.
func (s *server) handleLibraryThumb(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("rel")
	if rel == "" {
		http.Error(w, "缺少 rel", http.StatusBadRequest)
		return
	}
	safe, err := paths.Norm(rel)
	if err != nil || safe == "" {
		http.Error(w, "路径不合法", http.StatusBadRequest)
		return
	}
	root := filepath.Clean(s.env.LibraryRoot)
	fullPath := filepath.Join(root, filepath.FromSlash(safe))
	if fullPath != root && !strings.HasPrefix(fullPath, root+string(filepath.Separator)) {
		http.Error(w, "路径不合法", http.StatusBadRequest)
		return
	}
	thumbPath := resolveLocalThumbPath(fullPath)
	if thumbPath == "" {
		http.Error(w, "没有缩略图", http.StatusNotFound)
		return
	}
	parts := []string{"library", safe, "sm"}
	s.thumbCache.ServeCached(w, r, parts, func() ([]byte, error) {
		return os.ReadFile(thumbPath)
	})
}

func resolveLocalThumbPath(target string) string {
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		return ""
	}
	eaBase := filepath.Join(filepath.Dir(target), "@eaDir", filepath.Base(target))
	for _, name := range []string{"SYNOPHOTO_THUMB_S.jpg", "SYNOPHOTO_THUMB_M.jpg", "SYNOPHOTO_THUMB_B.jpg"} {
		cand := filepath.Join(eaBase, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	ext := strings.ToLower(filepath.Ext(target))
	if previewExts[ext] && info.Size() <= maxDirectPreviewBytes {
		return target
	}
	return ""
}

// handleDownloadThumb serves a Google Photos thumbnail through the cache.
func (s *server) handleDownloadThumb(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	size := r.URL.Query().Get("size")
	if size != "xl" {
		size = "sm"
	}
	if key == "" || strings.HasPrefix(key, "sha1:") || strings.HasPrefix(key, "file:") {
		http.Error(w, "缺少有效云端媒体标识", http.StatusBadRequest)
		return
	}
	parts := []string{"gphotos", key, size}
	s.thumbCache.ServeCached(w, r, parts, func() ([]byte, error) {
		return s.fetchRemoteThumb(key, size)
	})
}

func (s *server) fetchSynoThumb(id, size string) ([]byte, error) {
	client := s.synoClient()
	if client == nil {
		return nil, errNotConfigured
	}
	var cacheKey string
	_ = s.pool.Reader.QueryRow("SELECT COALESCE(syno_cache_key,'') FROM assets WHERE syno_item_id=? LIMIT 1", id).Scan(&cacheKey)
	return client.FetchThumbnail(s.requestCtx(), id, size, cacheKey)
}

func (s *server) fetchRemoteThumb(key, size string) ([]byte, error) {
	return s.gphotos.FetchThumbnail(s.requestCtx(), key, size)
}

var errNotConfigured = &configError{"群晖 Photos 未配置"}

type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

var _ = thumbs.MaxConcurrent
