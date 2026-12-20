package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/accounts"
	"gotohp-monitor/internal/alerts"
	"gotohp-monitor/internal/auth"
	"gotohp-monitor/internal/catalog"
	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
	"gotohp-monitor/internal/db"
	"gotohp-monitor/internal/gphotos"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/monitor"
	"gotohp-monitor/internal/pipeline"
	"gotohp-monitor/internal/store"
	"gotohp-monitor/internal/transfer"
)

// newTestServer builds a server backed by a throwaway SQLite database.
func newTestServer(t *testing.T) (*server, *http.ServeMux) {
	t.Helper()
	dir := t.TempDir()
	key, err := crypto.LoadKey(filepath.Join(dir, ".secret.key"))
	if err != nil {
		t.Fatalf("load key: %v", err)
	}
	pool, err := db.Init(filepath.Join(dir, "monitor-v1.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	h := hub.New()
	env := config.Env{DataDir: dir, LibraryRoot: filepath.Join(dir, "library"), DownloadMount: "FromGoogle"}
	s := &server{
		env:      env,
		pool:     pool,
		hub:      h,
		store:    store.New(env, pool.Writer, pool.Reader, key),
		key:      key,
		start:    time.Now(),
		services: NewServices(env, pool.Writer, pool.Reader, h, key),
	}
	s.monitor = monitor.New(env, pool.Writer, pool.Reader, h)
	s.uploader = transfer.NewUploader(env, pool.Writer, pool.Reader, h, key)
	s.downloader = transfer.NewDownloader(env, pool.Writer, pool.Reader, h)
	s.auth = auth.NewManager(env, pool.Writer)
	s.auth.SetReader(pool.Reader)
	s.gphotos = gphotos.New(env, pool.Writer, pool.Reader, h)
	s.alerts = alerts.New(env, s.services.store, s.services.log)
	s.accounts = accounts.New(env, key)
	s.services.SetAccountManager(s.accounts)
	mux := http.NewServeMux()
	s.routes(mux)
	return s, mux
}

func do(t *testing.T, mux *http.ServeMux, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// The frontend sends PUT /api/settings; before the fix the server only
// registered POST, so every settings change answered 404.
func TestSettingsAcceptsPutAndPost(t *testing.T) {
	_, mux := newTestServer(t)
	for _, method := range []string{"PUT", "POST"} {
		rec, _ := do(t, mux, method, "/api/settings", `{"threads":8}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /api/settings = %d, want 200 (body=%s)", method, rec.Code, rec.Body.String())
		}
	}
}

// The frontend posts {path, on} to toggle a folder in the upload scope; before
// the fix only a GET handler existed, so the tree checkboxes did nothing.
func TestUploadScopePostTogglesFolder(t *testing.T) {
	_, mux := newTestServer(t)
	// Turning a folder OFF must add an exclude rule for it.
	rec, out := do(t, mux, "POST", "/api/library/upload-scope", `{"path":"MobileBackup","on":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/library/upload-scope = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if !hasString(out["exclude"], "MobileBackup") {
		t.Fatalf("MobileBackup missing from exclude: %v", out["exclude"])
	}
	// Turning it back ON must remove that exclude rule again.
	rec, out = do(t, mux, "POST", "/api/library/upload-scope", `{"path":"MobileBackup","on":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-enable = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if hasString(out["exclude"], "MobileBackup") {
		t.Fatalf("MobileBackup still excluded: %v", out["exclude"])
	}
	// The GET variant must keep working (it feeds the tree view).
	rec2, out2 := do(t, mux, "GET", "/api/library/upload-scope", "")
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /api/library/upload-scope = %d", rec2.Code)
	}
	if _, ok := out2["include"]; !ok {
		t.Fatal("GET /api/library/upload-scope must return include/exclude")
	}
}

// The frontend reads res.items / res.total / res.page / res.pages from
// /api/logs; before the fix the handler returned a bare array.
func TestLogsReturnsPagedShape(t *testing.T) {
	_, mux := newTestServer(t)
	rec, out := do(t, mux, "GET", "/api/logs", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/logs = %d", rec.Code)
	}
	for _, key := range []string{"items", "total", "page", "pages"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("/api/logs is missing %q (body=%s)", key, rec.Body.String())
		}
	}
	if _, ok := out["items"].([]any); !ok {
		t.Fatal("items must be an array")
	}
}

// The frontend reads dlInfo.summary.* on the download page; before the fix the
// handler returned a flat object with no summary at all.
func TestDownloadReturnsSummaryShape(t *testing.T) {
	_, mux := newTestServer(t)
	rec, out := do(t, mux, "GET", "/api/download", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/download = %d", rec.Code)
	}
	summary, ok := out["summary"].(map[string]any)
	if !ok {
		t.Fatalf("/api/download has no summary (body=%s)", rec.Body.String())
	}
	for _, key := range []string{"counts", "last_sync", "provider", "progress"} {
		if _, ok := summary[key]; !ok {
			t.Fatalf("summary is missing %q", key)
		}
	}
}

// The frontend calls POST /api/assets/{id}/status; before the fix the route did
// not exist at all (404), so "ignore" / "retry" buttons did nothing.
func TestAssetStatusRouteExists(t *testing.T) {
	_, mux := newTestServer(t)
	rec, _ := do(t, mux, "POST", "/api/assets/999/status", `{"status":"ignored"}`)
	// 404 means "asset not found"; the route must exist, so it must NOT be
	// the router's own "page not found" body.
	if rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "page not found") {
		t.Fatalf("asset status route is missing (body=%s)", rec.Body.String())
	}
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d (body=%s)", rec.Code, rec.Body.String())
	}
}

// The frontend sends {current, new} when changing the page password; before the
// fix the handler read a "password" field, so the new password was rejected
// with "密码至少 6 位" and the current password was never verified.
func TestAuthPasswordVerifiesCurrentPassword(t *testing.T) {
	s, mux := newTestServer(t)
	s.env.AuthEnabled = true
	if err := s.auth.SetPW("old-password"); err != nil {
		t.Fatalf("set pw: %v", err)
	}
	// A wrong current password must be refused.
	rec, _ := do(t, mux, "POST", "/api/auth/password", `{"current":"wrong","new":"new-password"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current password = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}
	// The correct current password must be accepted.
	rec2, _ := do(t, mux, "POST", "/api/auth/password", `{"current":"old-password","new":"new-password"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("correct current password = %d, want 200 (body=%s)", rec2.Code, rec2.Body.String())
	}
	ok, err := s.auth.CheckPW("new-password")
	if err != nil || !ok {
		t.Fatalf("the new password was not stored (ok=%v err=%v)", ok, err)
	}
}

// The pipeline endpoint must honour the scope: "remote" refreshes the Google
// index, "syno" the local one. Before the fix the scope was ignored entirely.
func TestPipelineSyncRejectsUnknownScope(t *testing.T) {
	_, mux := newTestServer(t)
	rec, _ := do(t, mux, "POST", "/api/pipeline/sync", `{"scope":"nonsense"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown scope = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	// "remote" with no Google account and no offline index cannot do anything;
	// the caller is told why instead of getting a 200 for a sync that never ran.
	rec2, _ := do(t, mux, "POST", "/api/pipeline/sync", `{"scope":"remote"}`)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("remote scope without a source = %d, want 409 (body=%s)", rec2.Code, rec2.Body.String())
	}
	// "syno" only touches the local index, so it needs no Google account.
	rec3, out3 := do(t, mux, "POST", "/api/pipeline/sync", `{"scope":"syno"}`)
	if rec3.Code != http.StatusOK || out3["scope"] != "syno" || out3["remote_skipped"] != false {
		t.Fatalf("syno scope = %d %v", rec3.Code, out3)
	}
	// "both" on a server without Google refreshes the local index and reports
	// that the remote leg was skipped, so the UI can explain it.
	rec4, out4 := do(t, mux, "POST", "/api/pipeline/sync", `{"scope":"both"}`)
	if rec4.Code != http.StatusOK || out4["remote_started"] != false || out4["remote_skipped"] != true {
		t.Fatalf("both scope without a source = %d %v", rec4.Code, out4)
	}
}

// The settings page must never receive a decrypted secret.
func TestSettingsGetDoesNotLeakSecrets(t *testing.T) {
	_, mux := newTestServer(t)
	rec, _ := do(t, mux, "GET", "/api/settings", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SUPER-SECRET") {
		t.Fatal("/api/settings leaked a secret")
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if v, ok := out["bark_key"].(string); !ok || v != "" {
		t.Fatalf("bark_key must be blank in the response, got %v", out["bark_key"])
	}
	if _, ok := out["bark_key_set"]; !ok {
		t.Fatal("bark_key_set must be present so the UI can show '已设置'")
	}
}

var _ = context.Background
var _ = sql.ErrNoRows

// hasString reports whether a JSON array contains the given string.
func hasString(v any, want string) bool {
	arr, _ := v.([]any)
	for _, item := range arr {
		if str, _ := item.(string); str == want {
			return true
		}
	}
	return false
}

// The library thumbnail endpoint must not read files outside the library root.
func TestLibraryThumbRejectsPathTraversal(t *testing.T) {
	s, mux := newTestServer(t)
	// A secret file outside the library root.
	secret := filepath.Join(s.env.DataDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	for _, rel := range []string{
		"../secret.txt",
		"../../etc/passwd",
		"Photos/../../secret.txt",
	} {
		req := httptest.NewRequest("GET", "/api/library/thumb?rel="+url.QueryEscape(rel), nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "TOP-SECRET") {
			t.Fatalf("path traversal succeeded for rel=%q", rel)
		}
	}
}

func TestSidebarAndNewEndpointContracts(t *testing.T) {
	s, mux := newTestServer(t)

	// /api/sidebar must return upload/download objects with .state/.active.
	rec, out := do(t, mux, "GET", "/api/sidebar", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sidebar = %d", rec.Code)
	}
	up, ok := out["upload"].(map[string]any)
	if !ok || up["state"] != "idle" {
		t.Fatalf("sidebar.upload invalid: %#v", out["upload"])
	}
	dn, ok := out["download"].(map[string]any)
	if !ok || dn["state"] != "idle" {
		t.Fatalf("sidebar.download invalid: %#v", out["download"])
	}

	// /api/logs/export returns text/plain log attachment.
	s.services.log.Info(context.Background(), "system", "export-check")
	expRec := httptest.NewRecorder()
	mux.ServeHTTP(expRec, httptest.NewRequest("GET", "/api/logs/export", nil))
	if expRec.Code != http.StatusOK || !strings.Contains(expRec.Body.String(), "export-check") {
		t.Fatalf("GET /api/logs/export = %d body=%q", expRec.Code, expRec.Body.String())
	}

	// /api/upload/runs/1/failures and /api/download/runs/1/failures return 200 JSON array.
	for _, ep := range []string{"/api/upload/runs/1/failures", "/api/download/runs/1/failures"} {
		fRec := httptest.NewRecorder()
		mux.ServeHTTP(fRec, httptest.NewRequest("GET", ep, nil))
		if fRec.Code != http.StatusOK || strings.TrimSpace(fRec.Body.String()) != "[]" {
			t.Fatalf("GET %s = %d body=%s", ep, fRec.Code, fRec.Body.String())
		}
	}

	// /api/alerts/test reads JSON body channel and returns top-level email object.
	aRec, aOut := do(t, mux, "POST", "/api/alerts/test", `{"channel":"email"}`)
	if aRec.Code != http.StatusOK {
		t.Fatalf("POST /api/alerts/test = %d", aRec.Code)
	}
	if _, ok := aOut["email"].(map[string]any); !ok {
		t.Fatalf("/api/alerts/test missing top-level email key: %#v", aOut)
	}

	// store.Public must show proxy host while redacting embedded proxy password.
	if err := s.services.store.Set(context.Background(), "proxy", "http://u:SUPER-SECRET@127.0.0.1:7890"); err != nil {
		t.Fatal(err)
	}
	_, setOut := do(t, mux, "GET", "/api/settings", "")
	proxyVal, _ := setOut["proxy"].(string)
	if strings.Contains(proxyVal, "SUPER-SECRET") || !strings.Contains(proxyVal, "127.0.0.1:7890") {
		t.Fatalf("masked proxy = %q, want redacted password + visible host", proxyVal)
	}

	// CountUnhashed must return 0 once all local assets are hashed, even if pending remote_assets exist.
	_, err := s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, sha1, filename, size, download_status, synced_at) VALUES ('mk-1','sha-remote','x.jpg',100,'pending','2026-12-16T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, sha1, status, source, first_seen_at, updated_at) VALUES ('Photos/a.jpg','Photos','a.jpg','jpg','photo',10,1,'sha-local','pending','synology','2026-12-16T00:00:00Z','2026-12-16T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	p0, p1, err := pipeline.CountUnhashed(context.Background(), s.pool.Reader, []string{"Photos"}, []string{""}, nil)
	if err != nil || p0 != 0 || p1 != 0 {
		t.Fatalf("CountUnhashed = (%d, %d, %v), want (0, 0, nil)", p0, p1, err)
	}
	// Fresh server overview action_label must be 刷新索引.
	_, ov := do(t, mux, "GET", "/api/overview", "")
	lbl, _ := ov["action_label"].(map[string]any)
	if lbl["idle"] != "刷新索引" {
		t.Fatalf("action_label = %#v", lbl)
	}
}

func TestCountUnhashedMatchingAndConvergence(t *testing.T) {
	s, _ := newTestServer(t)
	ctx := context.Background()

	// Seed pending/probable_dup remote assets and one already-downloaded remote asset (ignored by P1).
	_, err := s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, sha1, filename, size, taken_at, download_status, synced_at) VALUES
		('mk-size', 'sr1', 'remote1.jpg', 1234, 1700000100, 'pending', '2026-12-16T00:00:00Z'),
		('mk-name', 'sr2', 'MixedCase.HEIC', 2000, 1700000200, 'probable_dup', '2026-12-16T00:00:00Z'),
		('mk-time', 'sr3', 'remote3.jpg', 3000, 1700000300, 'pending', '2026-12-16T00:00:00Z'),
		('mk-done', 'sr4', 'already.jpg', 4000, 1700000400, 'downloaded', '2026-12-16T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	// Unhashed local assets:
	// 1. match by size (1234)
	// 2. match by lowercase filename (mixedcase.heic)
	// 3. match by taken_at ±2s (1700000302)
	// 4 & 5. local duplicate sizes (5555, 5555)
	// 6. unhashed asset with no match (taken_at 1700000303 -> diff 3s, size 7777, name nomatch.jpg)
	// 7. unhashed outside include scope, matches remote 'downloaded' only -> not in p0 or p1
	_, err = s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, taken_at, sha1, status, source, first_seen_at, updated_at) VALUES
		('Photos/u1.jpg', 'Photos', 'u1.jpg', 'jpg', 'photo', 1234, 1, 1700000999, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Photos/mixedcase.heic', 'Photos', 'mixedcase.heic', 'heic', 'photo', 9999, 1, 1700000999, NULL, 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Photos/u3.jpg', 'Photos', 'u3.jpg', 'jpg', 'photo', 8888, 1, 1700000302, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Photos/dup1.jpg', 'Photos', 'dup1.jpg', 'jpg', 'photo', 5555, 1, 1700000999, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Photos/dup2.jpg', 'Photos', 'dup2.jpg', 'jpg', 'photo', 5555, 1, 1700000999, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Photos/nomatch.jpg', 'Photos', 'nomatch.jpg', 'jpg', 'photo', 7777, 1, 1700000303, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('Other/already.jpg', 'Other', 'already.jpg', 'jpg', 'photo', 4000, 1, 1700000400, '', 'pending', 'synology', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	p0, p1, err := pipeline.CountUnhashed(ctx, s.pool.Reader, []string{"Photos", "Other"}, []string{"Photos"}, nil)
	if err != nil {
		t.Fatalf("CountUnhashed error: %v", err)
	}
	if p0 != 6 {
		t.Fatalf("inScope p0 = %d, want 6", p0)
	}
	if p1 != 5 {
		t.Fatalf("dl p1 = %d, want 5 (size + name + taken_at±2s + 2 local dup sizes)", p1)
	}

	// Populating SHA1 on all assets must converge both counts to 0.
	if _, err := s.pool.Writer.Exec(`UPDATE assets SET sha1 = 'hashed-' || id`); err != nil {
		t.Fatal(err)
	}
	p0, p1, err = pipeline.CountUnhashed(ctx, s.pool.Reader, []string{"Photos", "Other"}, []string{"Photos"}, nil)
	if err != nil || p0 != 0 || p1 != 0 {
		t.Fatalf("after hashing CountUnhashed = (%d, %d, %v), want (0, 0, nil)", p0, p1, err)
	}
}

func TestFromGoogleExcludedInTreeByDefault(t *testing.T) {
	s, mux := newTestServer(t)
	if err := os.MkdirAll(filepath.Join(s.env.LibraryRoot, "FromGoogle"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.services.Invalidate()

	_, scopeOut := do(t, mux, "GET", "/api/library/upload-scope", "")
	if ex, ok := scopeOut["exclude"].([]any); !ok || len(ex) != 1 || ex[0] != "FromGoogle" {
		t.Fatalf("default exclude = %#v, want [\"FromGoogle\"] (FromGoogle excluded)", scopeOut["exclude"])
	}

	_, treeOut := do(t, mux, "GET", "/api/library/tree", "")
	children, _ := treeOut["children"].([]any)
	foundFG := false
	for _, c := range children {
		m, _ := c.(map[string]any)
		if m["name"] == "FromGoogle" {
			foundFG = true
			if m["upload"] != "off" {
				t.Fatalf("FromGoogle upload state = %v, want off", m["upload"])
			}
		}
	}
	if !foundFG {
		t.Fatalf("FromGoogle missing from /api/library/tree children: %#v", children)
	}

	_, upOut := do(t, mux, "GET", "/api/upload", "")
	if _, ok := upOut["transfer_active"].(bool); !ok {
		t.Fatalf("/api/upload missing boolean transfer_active: %#v", upOut)
	}
	if tz, _ := upOut["server_tz"].(string); tz == "" {
		t.Fatalf("/api/upload missing server_tz: %#v", upOut)
	}
	_, dlOut := do(t, mux, "GET", "/api/download", "")
	if _, ok := dlOut["transfer_active"].(bool); !ok {
		t.Fatalf("/api/download missing boolean transfer_active: %#v", dlOut)
	}
	if tz, _ := dlOut["server_tz"].(string); tz == "" {
		t.Fatalf("/api/download missing server_tz: %#v", dlOut)
	}

	// Same-start-and-end window must be rejected (HTTP 400).
	wRec, _ := do(t, mux, "PUT", "/api/settings", `{"upload_window":"08:00-08:00"}`)
	if wRec.Code != http.StatusBadRequest {
		t.Fatalf("equal upload_window = %d, want 400", wRec.Code)
	}
	wRecBad, _ := do(t, mux, "PUT", "/api/settings", `{"download_window":"25:00-07:00"}`)
	if wRecBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid download_window = %d, want 400", wRecBad.Code)
	}
	wRecOK, _ := do(t, mux, "PUT", "/api/settings", `{"upload_window":"22:30-06:00"}`)
	if wRecOK.Code != http.StatusOK {
		t.Fatalf("cross-midnight upload_window = %d, want 200", wRecOK.Code)
	}

	// Inverted date range must be rejected (HTTP 400), single-sided allowed (HTTP 200).
	dRecBad, _ := do(t, mux, "PUT", "/api/settings", `{"download_date_from":"2026-12-01","download_date_to":"2026-01-01"}`)
	if dRecBad.Code != http.StatusBadRequest {
		t.Fatalf("inverted date range = %d, want 400", dRecBad.Code)
	}
	dRecOne, _ := do(t, mux, "PUT", "/api/settings", `{"download_date_from":"2026-01-01","download_date_to":""}`)
	if dRecOne.Code != http.StatusOK {
		t.Fatalf("single-sided date range = %d, want 200", dRecOne.Code)
	}
}

func TestUploadDownloadMutualExclusionReturns409(t *testing.T) {
	s, mux := newTestServer(t)
	s.env.SimulateDelay = 2.0
	s.uploader = transfer.NewUploader(s.env, s.pool.Writer, s.pool.Reader, s.hub, s.key)
	s.downloader = transfer.NewDownloader(s.env, s.pool.Writer, s.pool.Reader, s.hub)
	t.Cleanup(func() {
		_ = s.uploader.Stop()
		_ = s.downloader.Stop()
		deadline := time.Now().Add(2 * time.Second)
		for (s.uploader.IsActive() || s.downloader.IsActive()) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	})

	// Insert one asset and start simulate upload; downloader endpoints must return 409.
	if _, err := s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, sha1, status, source, first_seen_at, updated_at) VALUES ('Photos/a.jpg','Photos','a.jpg','jpg','photo',10,1,'sha1','pending','synology','2026-12-16T00:00:00Z','2026-12-16T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	err := s.uploader.Start(context.Background(), transfer.StartOptions{
		Mode: "simulate",
		Units: []pipeline.Unit{{
			Kind: "photo", Rels: []string{"Photos/a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}, Size: 10,
		}},
	})
	if err != nil {
		t.Fatalf("uploader.Start: %v", err)
	}
	dlRec, _ := do(t, mux, "POST", "/api/download/start", `{"mode":"simulate"}`)
	if dlRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/download/start during upload = %d, want 409", dlRec.Code)
	}
	dlRetryRec, _ := do(t, mux, "POST", "/api/download/retry-failed", `{"mode":"simulate"}`)
	if dlRetryRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/download/retry-failed during upload = %d, want 409", dlRetryRec.Code)
	}
	_ = s.uploader.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for s.uploader.IsActive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// Insert one pending remote item and start simulate download; uploader endpoints must return 409.
	if _, err := s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, sha1, filename, size, download_status, synced_at) VALUES ('mk-mutex','sr1','r.jpg',10,'pending','2026-12-16T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := s.downloader.Start(context.Background(), "simulate", 0); err != nil {
		t.Fatalf("downloader.Start: %v", err)
	}
	upRec, _ := do(t, mux, "POST", "/api/upload/start", `{"mode":"simulate"}`)
	if upRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/upload/start during download = %d, want 409", upRec.Code)
	}
	upRetryRec, _ := do(t, mux, "POST", "/api/upload/retry-failed", `{"mode":"simulate"}`)
	if upRetryRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/upload/retry-failed during download = %d, want 409", upRetryRec.Code)
	}
}

func TestEventsEndpointStreamsNamedLiveFrames(t *testing.T) {
	s, mux := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest("GET", "/api/events", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(rec, req)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	body := rec.Body.String()
	if !strings.Contains(body, "event: live\ndata: ") || !strings.Contains(body, "event: snapshot\ndata: ") {
		t.Fatalf("SSE output missing named events: %q", body)
	}
	if rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", rec.Header().Get("X-Accel-Buffering"))
	}

	// Clear logs must wipe rows cleanly.
	_, _ = s.pool.Writer.Exec(`INSERT INTO logs (ts, level, source, message) VALUES ('2026-12-16T00:00:00Z','info','system','hello')`)
	clrRec, clrOut := do(t, mux, "POST", "/api/logs/clear", "")
	if clrRec.Code != http.StatusOK || clrOut["ok"] != true {
		t.Fatalf("POST /api/logs/clear = %d (%v)", clrRec.Code, clrOut)
	}
	_, lgOut := do(t, mux, "GET", "/api/logs", "")
	if n, _ := lgOut["total"].(float64); n != 0 {
		t.Fatalf("logs total after clear = %v, want 0", n)
	}
}

func TestSpeedLimitLiveSettingsBypass409AndHotUpdate(t *testing.T) {
	s, mux := newTestServer(t)
	s.env.SimulateDelay = 0.05
	s.downloader = transfer.NewDownloader(s.env, s.pool.Writer, s.pool.Reader, s.hub)

	// Start an active simulate download.
	if _, err := s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, sha1, filename, size, download_status, synced_at) VALUES ('mk-live-limit','s1','a.jpg',10,'pending','2026-12-16T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := s.downloader.Start(context.Background(), "simulate", 0); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = s.downloader.Stop()
		for i := 0; i < 40 && s.downloader.IsActive(); i++ {
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// Regular download settings remain locked (409) while active.
	lockRec, _ := do(t, mux, "PUT", "/api/settings", `{"download_threads":8}`)
	if lockRec.Code != http.StatusConflict {
		t.Fatalf("PUT /api/settings download_threads while active = %d, want 409", lockRec.Code)
	}

	// Speed limits & watch settings bypass the transfer lock and update live limiters (clamped [0, 500]).
	okRec, _ := do(t, mux, "PUT", "/api/settings", `{"upload_speed_limit_mb":12,"download_speed_limit_mb":999,"syno_watch_interval_sec":0,"syno_watch":false}`)
	if okRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings live speed limits = %d, want 200 (body=%s)", okRec.Code, okRec.Body.String())
	}
	if got := s.uploader.SpeedLimitMB(); got != 12 {
		t.Fatalf("uploader SpeedLimitMB = %d, want 12", got)
	}
	if got := s.downloader.SpeedLimitMB(); got != 500 {
		t.Fatalf("downloader SpeedLimitMB = %d, want 500 (clamped)", got)
	}

	// GET /api/settings reflects persisted values cleanly.
	getRec, getOut := do(t, mux, "GET", "/api/settings", "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d", getRec.Code)
	}
	if getOut["upload_speed_limit_mb"] != float64(12) || getOut["download_speed_limit_mb"] != float64(500) || getOut["syno_watch_interval_sec"] != float64(0) {
		t.Fatalf("unexpected settings payload: %v", getOut)
	}
	_ = s.downloader.Stop()
	for i := 0; i < 40 && s.downloader.IsActive(); i++ {
		time.Sleep(15 * time.Millisecond)
	}

	// Saving unverified Synology credentials via PUT /api/settings (even attempting syno_logged_in:true)
	// must NOT activate Synology mode until POST /api/synofoto/login verifies them.
	unverifiedRec, _ := do(t, mux, "PUT", "/api/settings", `{"syno_enabled":true,"syno_logged_in":true,"syno_url":"http://nas.local:5000","syno_account":"photo","syno_password":"bad","syno_watch":true,"syno_watch_interval_sec":30}`)
	if unverifiedRec.Code != http.StatusOK {
		t.Fatalf("PUT unverified syno = %d (%s)", unverifiedRec.Code, unverifiedRec.Body.String())
	}
	if _, ovU := do(t, mux, "GET", "/api/overview", ""); ovU != nil {
		ar, _ := ovU["auto_refresh"].(map[string]any)
		if ar["watch_mode"] != "local" || ar["effective_syno_sec"] != float64(300) {
			t.Fatalf("unverified syno creds must stay local 300s, got %#v", ar)
		}
	}
	// Simulated verified Synology login enables 30s polling and locks credential edits; logout resets state cleanly.
	_ = s.store.Set(context.Background(), "syno_logged_in", true)
	s.setupSynoClient()
	s.invalidateOverview()
	synoLockRec, _ := do(t, mux, "PUT", "/api/settings", `{"syno_password":"newpw"}`)
	if synoLockRec.Code != http.StatusConflict {
		t.Fatalf("PUT syno_password while logged in = %d, want 409", synoLockRec.Code)
	}
	synoLoginLockRec, _ := do(t, mux, "POST", "/api/synofoto/login", `{"url":"http://nas.local:5000","account":"other"}`)
	if synoLoginLockRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/synofoto/login while logged in = %d, want 409", synoLoginLockRec.Code)
	}
	if _, ov1 := do(t, mux, "GET", "/api/overview", ""); ov1 != nil {
		ar, _ := ov1["auto_refresh"].(map[string]any)
		if ar["watch_mode"] != "synology" || ar["effective_syno_sec"] != float64(30) {
			t.Fatalf("expected synology 30s auto_refresh, got %#v", ar)
		}
	}
	// Seed rows that belong to the account about to be signed out: a folder
	// cache and per-asset item ids. Both are account-specific and must go.
	_, _ = s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, status, source, syno_item_id, syno_cache_key, first_seen_at, updated_at) VALUES ('Moments/s.jpg','Moments','s.jpg','jpg','photo',1,1,'pending','synology',4242,'ck-old','2026-12-17T00:00:00Z','2026-12-17T00:00:00Z')`)
	_, _ = s.pool.Writer.Exec(`INSERT INTO syno_folders (id, parent_id, rel, updated_at) VALUES (7, 0, 'Moments', '2026-12-17T00:00:00Z')`)
	// Logging out from Synology clears account/password, disables 30s, downgrades to 300s local watch,
	// and forgets the account-specific ids so a different account starts clean.
	outRec, outBody := do(t, mux, "POST", "/api/synofoto/logout", "")
	if outRec.Code != http.StatusOK || outBody["logged_in"] != false {
		t.Fatalf("POST /api/synofoto/logout = %d (%v)", outRec.Code, outBody)
	}
	_, getOut2 := do(t, mux, "GET", "/api/settings", "")
	if getOut2["syno_logged_in"] != false || getOut2["syno_account"] != "" || getOut2["syno_watch_interval_sec"] != float64(300) {
		t.Fatalf("expected logout cleanup + 300s downgrade, got %#v", getOut2)
	}
	_, ov2 := do(t, mux, "GET", "/api/overview", "")
	if ar2, _ := ov2["auto_refresh"].(map[string]any); ar2["watch_mode"] != "local" || ar2["effective_syno_sec"] != float64(300) {
		t.Fatalf("expected local 300s auto_refresh after syno logout, got %#v", ar2)
	}
	var itemID sql.NullInt64
	var cacheKey sql.NullString
	if err := s.pool.Reader.QueryRow("SELECT syno_item_id, syno_cache_key FROM assets WHERE rel='Moments/s.jpg'").Scan(&itemID, &cacheKey); err != nil {
		t.Fatal(err)
	}
	if itemID.Valid || cacheKey.Valid {
		t.Fatalf("account-specific ids survived logout: item=%v cache=%v", itemID, cacheKey)
	}
	var folders int
	_ = s.pool.Reader.QueryRow("SELECT COUNT(*) FROM syno_folders").Scan(&folders)
	if folders != 0 {
		t.Fatalf("syno_folders survived logout: %d rows", folders)
	}
}

func TestFactoryResetWipesStateAndPreservesLibrary(t *testing.T) {
	s, mux := newTestServer(t)
	s.env.WorkDir = filepath.Join(s.env.DataDir, "work")
	s.env.GotohpConfig = filepath.Join(s.env.DataDir, "gotohp", "gotohp.config")
	s.env.AuthEnabled = true

	// Re-init downloader/uploader with realistic paths and check 409 while active first.
	libPhoto := filepath.Join(s.env.LibraryRoot, "Moments", "a.jpg")
	if err := os.MkdirAll(filepath.Dir(libPhoto), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libPhoto, []byte("keep-my-photo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(s.env.GotohpConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.env.GotohpConfig, []byte("secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	workFile := filepath.Join(s.env.WorkDir, "thumbs", "t.jpg")
	if err := os.MkdirAll(filepath.Dir(workFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workFile, []byte("thumb"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed tables.
	_ = s.store.Set(context.Background(), "upload_speed_limit_mb", 15)
	_ = s.auth.SetPW("secret123")
	_, _ = s.auth.CreateSession("test-agent")
	_, _ = s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, status, source, first_seen_at, updated_at) VALUES ('Moments/a.jpg','Moments','a.jpg','jpg','photo',13,1,'queued','synology','2026-12-16T00:00:00Z','2026-12-16T00:00:00Z')`)
	_, _ = s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, filename, size, download_status, synced_at) VALUES ('mk-fr','a.jpg',13,'pending','2026-12-16T00:00:00Z')`)
	_, _ = s.pool.Writer.Exec(`INSERT INTO syno_folders (id, parent_id, rel, updated_at) VALUES (1,0,'Moments','2026-12-16T00:00:00Z')`)
	_, _ = s.pool.Writer.Exec(`INSERT INTO logs (ts, level, source, message) VALUES ('2026-12-16T00:00:00Z','info','system','old')`)

	// Active download must return 409.
	s.env.SimulateDelay = 0.5
	s.downloader = transfer.NewDownloader(s.env, s.pool.Writer, s.pool.Reader, s.hub)
	if err := s.downloader.Start(context.Background(), "simulate", 0); err != nil {
		t.Fatal(err)
	}
	busyRec, _ := do(t, mux, "POST", "/api/system/factory-reset", "")
	if busyRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/system/factory-reset while active = %d, want 409", busyRec.Code)
	}
	busyLogoutRec, _ := do(t, mux, "POST", "/api/synofoto/logout", "")
	if busyLogoutRec.Code != http.StatusConflict {
		t.Fatalf("POST /api/synofoto/logout while active = %d, want 409", busyLogoutRec.Code)
	}
	busyDisableRec, _ := do(t, mux, "PUT", "/api/settings", `{"syno_enabled":false}`)
	if busyDisableRec.Code != http.StatusConflict {
		t.Fatalf("PUT syno_enabled=false while active = %d, want 409", busyDisableRec.Code)
	}
	_ = s.downloader.Stop()
	for i := 0; i < 40 && s.downloader.IsActive(); i++ {
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	// Cancel endpoints always succeed even when idle.
	for _, ep := range []string{"/api/index/cancel", "/api/gphotos/cancel"} {
		cRec, _ := do(t, mux, "POST", ep, "")
		if cRec.Code != http.StatusOK {
			t.Fatalf("POST %s = %d", ep, cRec.Code)
		}
	}

	// Active background index scan must be automatically canceled and awaited by factory-reset.
	s.monitor.Trigger(monitor.Trigger{Kind: "manual", Reason: "test before reset"})
	for i := 0; i < 20 && !s.monitor.IsRunning(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	// Reset during or right after index trigger succeeds cleanly without 409.
	rec, out := do(t, mux, "POST", "/api/system/factory-reset", "")
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("POST /api/system/factory-reset = %d (%s)", rec.Code, rec.Body.String())
	}

	for _, tbl := range []string{"assets", "remote_assets", "runs", "download_runs", "download_ledger", "settings", "secrets", "sessions", "syno_folders", "remote_sync_state"} {
		var cnt int
		if err := s.pool.Writer.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("table %s has %d rows after factory reset, want 0", tbl, cnt)
		}
	}
	if _, err := os.Stat(s.env.GotohpConfig); !os.IsNotExist(err) {
		t.Fatalf("gotohp.config still exists after factory reset")
	}
	if _, err := os.Stat(workFile); !os.IsNotExist(err) {
		t.Fatalf("work cache file still exists after factory reset")
	}
	data, err := os.ReadFile(libPhoto)
	if err != nil || string(data) != "keep-my-photo" {
		t.Fatalf("library photo altered! err=%v data=%q", err, string(data))
	}
	setCookie := strings.Join(rec.Header()["Set-Cookie"], ";")
	if !strings.Contains(setCookie, "Max-Age=0") && !strings.Contains(setCookie, "Max-Age=-1") {
		t.Fatalf("expected session cookie expiration in Set-Cookie, got %q", setCookie)
	}
}

func TestStartupRecoveryCleansInterruptedRunsItemsAndTempFiles(t *testing.T) {
	s, _ := newTestServer(t)
	dlDir := t.TempDir()
	s.env.DownloadDir = dlDir

	// Seed active runs, downloading asset, orphaned .gotohp-tmp-* staging file, and real photo.
	_, err := s.pool.Writer.Exec(`INSERT INTO runs (id, started_at, updated_at, mode, status, threads) VALUES (101, '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z', 'real', 'running', 16)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.pool.Writer.Exec(`INSERT INTO download_runs (id, started_at, updated_at, mode, status) VALUES (202, '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z', 'real', 'paused')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.pool.Writer.Exec(`INSERT INTO remote_assets (media_key, filename, size, download_status, synced_at) VALUES ('mk-rec', 'a.jpg', 100, 'downloading', '2026-12-17T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	tmpFile := filepath.Join(dlDir, ".gotohp-tmp-crash")
	keepFile := filepath.Join(dlDir, "keep.jpg")
	if err := os.WriteFile(tmpFile, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("real-photo"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.recoverOnStartup(context.Background())

	var upSt, dlSt, itemSt string
	_ = s.pool.Writer.QueryRow(`SELECT status FROM runs WHERE id=101`).Scan(&upSt)
	_ = s.pool.Writer.QueryRow(`SELECT status FROM download_runs WHERE id=202`).Scan(&dlSt)
	_ = s.pool.Writer.QueryRow(`SELECT download_status FROM remote_assets WHERE media_key='mk-rec'`).Scan(&itemSt)
	if upSt != "interrupted" {
		t.Fatalf("upload run status = %q, want interrupted", upSt)
	}
	if dlSt != "interrupted" {
		t.Fatalf("download run status = %q, want interrupted", dlSt)
	}
	if itemSt != "pending" {
		t.Fatalf("remote_assets status = %q, want pending", itemSt)
	}
	if _, err := os.Stat(tmpFile); !os.IsNotExist(err) {
		t.Fatalf("orphaned staging file still exists: %v", err)
	}
	if raw, err := os.ReadFile(keepFile); err != nil || string(raw) != "real-photo" {
		t.Fatalf("real photo altered! err=%v", err)
	}
}

func TestStaticI18nServedAndWired(t *testing.T) {
	_, mux := newTestServer(t)

	recJS, _ := do(t, mux, "GET", "/i18n.js", "")
	if recJS.Code != http.StatusOK || !strings.Contains(recJS.Body.String(), "GM_I18N") || !strings.Contains(recJS.Body.String(), "detectBrowserLang") {
		t.Fatalf("GET /i18n.js = %d, missing GM_I18N", recJS.Code)
	}

	recHTML, _ := do(t, mux, "GET", "/", "")
	if recHTML.Code != http.StatusOK || !strings.Contains(recHTML.Body.String(), `/i18n.js`) || !strings.Contains(recHTML.Body.String(), `data-act=set-lang`) {
		t.Fatalf("GET / = %d, missing i18n script or lang switcher", recHTML.Code)
	}
}

func TestAutoRefreshDefaultsAndCooldown(t *testing.T) {
	s, mux := newTestServer(t)
	ctx := context.Background()

	// 1. Defaults: remote_sync_interval_min=0 and auto_download=false.
	all, err := s.services.store.All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := intOf(all["remote_sync_interval_min"], -1); got != 0 {
		t.Fatalf("default remote_sync_interval_min = %d, want 0", got)
	}
	if got := boolOf(all["auto_download"], true); got {
		t.Fatalf("default auto_download = true, want false")
	}
	if d := s.effectiveRemoteSyncInterval(ctx); d != 0 {
		t.Fatalf("effectiveRemoteSyncInterval when off = %v, want 0", d)
	}

	// 2. Auto-download enabled with manual remote sync defaults to 6h managed sync.
	rec, _ := do(t, mux, "PUT", "/api/settings", `{"auto_download":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT auto_download = %d: %s", rec.Code, rec.Body.String())
	}
	if d := s.effectiveRemoteSyncInterval(ctx); d != 6*time.Hour {
		t.Fatalf("effectiveRemoteSyncInterval with auto_download = %v, want 6h", d)
	}

	// 3. Explicit interval overrides managed 6h and clamps to 10080 max.
	rec, _ = do(t, mux, "PUT", "/api/settings", `{"remote_sync_interval_min":60}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT remote_sync_interval_min = %d: %s", rec.Code, rec.Body.String())
	}
	if d := s.effectiveRemoteSyncInterval(ctx); d != 60*time.Minute {
		t.Fatalf("effectiveRemoteSyncInterval explicit = %v, want 60m", d)
	}

	// 4. Cooldown blocks immediate re-trigger until cleared.
	now := time.Now()
	s.setManualStopCooldown("upload", 10*time.Minute)
	if !s.inCooldown("upload", now) || s.inCooldown("download", now) {
		t.Fatalf("expected upload in cooldown and download not in cooldown")
	}
	s.clearManualStopCooldown("upload")
	if s.inCooldown("upload", now) {
		t.Fatalf("expected upload cooldown cleared")
	}

	// 5. Static HTML wires both controls and overview exposes auto_refresh.
	recHTML, _ := do(t, mux, "GET", "/", "")
	body := recHTML.Body.String()
	if !strings.Contains(body, "remote_sync_interval_min") || !strings.Contains(body, "auto_download") {
		t.Fatalf("HTML missing remote_sync_interval_min or auto_download control")
	}
	_, ov := do(t, mux, "GET", "/api/overview", "")
	if _, ok := ov["auto_refresh"]; !ok {
		t.Fatalf("GET /api/overview missing auto_refresh field")
	}
}

func TestPreSyncFreshnessCheckAndCancel(t *testing.T) {
	s, mux := newTestServer(t)
	ctx := context.Background()

	// 1. Freshly initialized server has no sync timestamps -> stale.
	synoFresh, remoteFresh := s.isIndexFresh(ctx, 5*time.Minute)
	if synoFresh || !remoteFresh {
		t.Fatalf("expected synoFresh=false remoteFresh=true (no remote account), got syno=%v remote=%v", synoFresh, remoteFresh)
	}

	// 2. Active pre_sync sets status phase="pre_sync" and blocks concurrent transfers.
	preCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.preSyncMu.Lock()
	s.preSyncKind = "upload"
	s.preSyncCancel = cancel
	s.preSyncMu.Unlock()

	if !s.isTransferBusy() {
		t.Fatalf("expected isTransferBusy()=true during pre_sync")
	}
	st := s.uploadStatusWithPreSync(ctx)
	if st["state"] != "running" || st["phase"] != "pre_sync" {
		t.Fatalf("unexpected uploadStatusWithPreSync: %+v", st)
	}
	// Concurrent download start must be rejected while upload pre_sync runs.
	rec, _ := do(t, mux, "POST", "/api/download/start", `{"mode":"real"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /api/download/start during upload pre_sync = %d, want 409", rec.Code)
	}

	// 3. Cancel clears pre_sync state and cancels context.
	if !s.cancelPreSync("upload") {
		t.Fatalf("cancelPreSync returned false")
	}
	if preCtx.Err() == nil || s.isTransferBusy() {
		t.Fatalf("expected pre_sync context cancelled and transfer no longer busy")
	}

	// 4. Static HTML wires pre_sync phase and live settings sf-state patch.
	recHTML, _ := do(t, mux, "GET", "/", "")
	html := recHTML.Body.String()
	if !strings.Contains(html, "pre_sync") || !strings.Contains(html, "patchHtml($('#sf-state')") {
		t.Fatalf("HTML missing pre_sync phase or #sf-state live patch")
	}
}

func TestStartUploadWithPreSyncStaleDoesNotDeadlock(t *testing.T) {
	s, mux := newTestServer(t)

	doneCh := make(chan int, 1)
	go func() {
		rec, _ := do(t, mux, "POST", "/api/upload/start", `{"mode":"real"}`)
		doneCh <- rec.Code
	}()

	select {
	case code := <-doneCh:
		if code != http.StatusAccepted {
			t.Fatalf("POST /api/upload/start = %d, want 202", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("POST /api/upload/start deadlocked on preSyncMu")
	}

	// Cleanly wait for the pre-sync monitor cycle to settle before TempDir/DB teardown.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !s.isTransferBusy() && !s.monitor.IsRunning() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.cancelPreSync("upload")
	s.monitor.Cancel()
	_ = s.uploader.Stop()
}

// TestIndexedBadgeRequiresCompletedScan pins the overview badge: rows in the
// database are not enough (a canceled scan writes most of them). A completed
// scan shows "indexed"; canceling must flip it back even though rows remain.
func TestIndexedBadgeRequiresCompletedScan(t *testing.T) {
	s, mux := newTestServer(t)
	if s.services.synoSynced() {
		t.Fatal("empty library reported as indexed")
	}
	_, _ = s.pool.Writer.Exec(`INSERT INTO assets (rel, dir, name, ext, kind, size, mtime_ns, status, source, first_seen_at, updated_at) VALUES ('Moments/a.jpg','Moments','a.jpg','jpg','photo',1,1,'pending','synology','2026-12-17T00:00:00Z','2026-12-17T00:00:00Z')`)
	// Legacy install: rows but no marker and no scan running -> indexed.
	if !s.services.synoSynced() {
		t.Fatal("legacy populated index reported as not indexed")
	}
	cancelRec, _ := do(t, mux, "POST", "/api/index/cancel", "")
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("POST /api/index/cancel = %d", cancelRec.Code)
	}
	// Rows are still there, but a cancel proves the scan never finished.
	if s.services.synoSynced() {
		t.Fatal("canceled scan with rows reported as indexed")
	}
	if err := s.store.Set(context.Background(), "index_state", "completed"); err != nil {
		t.Fatal(err)
	}
	if !s.services.synoSynced() {
		t.Fatal("completed marker ignored")
	}
}

// TestMountsHideIgnoredDirs pins that the selectable mount list applies the
// scanner's skip rule: Synology's @eaDir must never be offered as an upload
// folder, and a directory added through IGNORE_DIRS must disappear too.
func TestMountsHideIgnoredDirs(t *testing.T) {
	s, _ := newTestServer(t)
	root := t.TempDir()
	for _, d := range []string{"Moments", "@eaDir", "#recycle", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Services keeps its own copy of env, so point it at the fixture root.
	s.env.LibraryRoot = root
	s.services = NewServices(s.env, s.pool.Writer, s.pool.Reader, s.hub, s.key)
	got := s.services.Mounts()
	want := map[string]bool{"Moments": true}
	if len(got) != len(want) {
		t.Fatalf("Mounts() = %v, want only %v", got, want)
	}
	for _, m := range got {
		if !want[m] {
			t.Fatalf("Mounts() exposed excluded directory %q", m)
		}
	}

	catalog.Configure(config.Env{IgnoreDirs: []string{"Moments"}})
	t.Cleanup(func() { catalog.Configure(config.Env{}) })
	if got := s.services.Mounts(); len(got) != 0 {
		t.Fatalf("IGNORE_DIRS entry still listed as a mount: %v", got)
	}
}
