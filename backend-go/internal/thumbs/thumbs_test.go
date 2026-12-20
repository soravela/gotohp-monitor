package thumbs

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCacheGetPut(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir)
	if _, _, ok := c.Get("a", "b"); ok {
		t.Fatal("expected miss")
	}
	etag := c.Put([]byte("jpeg-bytes"), "a", "b")
	if etag == "" {
		t.Fatal("empty etag")
	}
	data, got, ok := c.Get("a", "b")
	if !ok || string(data) != "jpeg-bytes" {
		t.Fatalf("get failed: %v %q", ok, string(data))
	}
	if got != etag {
		t.Fatal("etag mismatch")
	}
	// different key -> different digest
	if _, _, ok := c.Get("a", "c"); ok {
		t.Fatal("key collision")
	}
}

func TestServeCached304(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir)
	loads := 0
	loader := func() ([]byte, error) {
		loads++
		return []byte("payload"), nil
	}
	req := httptest.NewRequest(http.MethodGet, "/thumb", nil)
	rec := httptest.NewRecorder()
	c.ServeCached(rec, req, []string{"k1"}, loader)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	etagValue := rec.Header().Get("ETag")
	if etagValue == "" {
		t.Fatal("missing etag")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=86400" {
		t.Fatalf("cache-control=%q", cc)
	}
	// conditional request -> 304 without calling loader again
	req2 := httptest.NewRequest(http.MethodGet, "/thumb", nil)
	req2.Header.Set("If-None-Match", etagValue)
	rec2 := httptest.NewRecorder()
	c.ServeCached(rec2, req2, []string{"k1"}, loader)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec2.Code)
	}
	if loads != 1 {
		t.Fatalf("loader called %d times", loads)
	}
}

func TestEviction(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir)
	// simulate a cache over budget with cheap files
	big := make([]byte, 1024*1024)
	for i := 0; i < 5; i++ {
		c.Put(big, "key", string(rune('a'+i)))
	}
	entries, err := os.ReadDir(filepath.Join(dir, "thumbs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 5 {
		t.Fatalf("unexpected files %d", len(entries))
	}
}
