// Package thumbs is a Go port of Python app/thumbs.py: a 200 MB disk LRU cache
// for thumbnails, plus 3-way concurrency limiting so we never hammer DSM/Google.
package thumbs

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	CacheMaxBytes  = 200 * 1024 * 1024
	evictTargetPct = 0.85
	// MaxConcurrent limits upstream fetches (design: 3-way thumbnail limit).
	MaxConcurrent = 3
)

var fetchSem = make(chan struct{}, MaxConcurrent)

type Cache struct {
	dir string
	mu  sync.Mutex
}

func NewCache(workDir string) *Cache {
	dir := filepath.Join(workDir, "thumbs")
	_ = os.MkdirAll(dir, 0o755)
	return &Cache{dir: dir}
}

// ensureDir re-creates the cache directory; a factory reset wipes /work while
// the process keeps running, so a single MkdirAll at startup is not enough.
func (c *Cache) ensureDir() {
	_ = os.MkdirAll(c.dir, 0o755)
}

func (c *Cache) keyHash(parts ...string) string {
	raw := ""
	for i, p := range parts {
		if i > 0 {
			raw += "|"
		}
		raw += p
	}
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func etag(digest string) string { return `"` + digest[:16] + `"` }

func (c *Cache) path(digest string) string { return filepath.Join(c.dir, digest+".jpg") }

// Get returns cached bytes and refreshes the mtime for LRU ordering.
func (c *Cache) Get(parts ...string) ([]byte, string, bool) {
	digest := c.keyHash(parts...)
	p := c.path(digest)
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return nil, "", false
	}
	_ = os.Chtimes(p, time.Now(), time.Now())
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, "", false
	}
	return data, etag(digest), true
}

// ExistsAndTouch reports cache presence without reading the payload.
func (c *Cache) ExistsAndTouch(parts ...string) bool {
	digest := c.keyHash(parts...)
	p := c.path(digest)
	if info, err := os.Stat(p); err != nil || info.IsDir() {
		return false
	}
	_ = os.Chtimes(p, time.Now(), time.Now())
	return true
}

// Put stores data atomically and trims the cache when over budget.
func (c *Cache) Put(data []byte, parts ...string) string {
	digest := c.keyHash(parts...)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureDir()
	tmp := filepath.Join(c.dir, "."+digest+"."+strconv.Itoa(os.Getpid())+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return etag(digest)
	}
	if err := os.Rename(tmp, c.path(digest)); err != nil {
		_ = os.Remove(tmp)
	}
	c.evictIfNeeded()
	return etag(digest)
}

// evictIfNeeded removes the oldest entries until below 85% of the budget.
func (c *Cache) evictIfNeeded() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type item struct {
		path  string
		size  int64
		mtime time.Time
	}
	list := make([]item, 0, len(entries))
	var total int64
	for _, e := range entries {
		if e.IsDir() || len(e.Name()) > 0 && e.Name()[0] == '.' {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, item{filepath.Join(c.dir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= CacheMaxBytes {
		return
	}
	// oldest first
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			if list[j].mtime.Before(list[i].mtime) {
				list[i], list[j] = list[j], list[i]
			}
		}
	}
	target := int64(float64(CacheMaxBytes) * evictTargetPct)
	for _, it := range list {
		if total <= target {
			break
		}
		if err := os.Remove(it.path); err == nil {
			total -= it.size
		}
	}
}

// ServeCached serves from cache, honouring If-None-Match (304) and limiting
// concurrent upstream loads.
func (c *Cache) ServeCached(w http.ResponseWriter, r *http.Request, parts []string, loader func() ([]byte, error)) {
	digest := c.keyHash(parts...)
	etagValue := etag(digest)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("ETag", etagValue)
	if r != nil && r.Header.Get("If-None-Match") == etagValue {
		if c.ExistsAndTouch(parts...) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if data, _, ok := c.Get(parts...); ok {
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	// A cancelled request must not keep waiting for a fetch slot, otherwise
	// a few stalled remote fetches wedge every thumbnail endpoint.
	select {
	case fetchSem <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	data, err := loader()
	<-fetchSem
	if err != nil {
		http.Error(w, "thumbnail unavailable", http.StatusNotFound)
		return
	}
	c.Put(data, parts...)
	w.Header().Set("Content-Type", "image/jpeg")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
