package synofoto

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gotohp-monitor/internal/config"
)

func TestDSMAuthSharedSpaceRetryAndTest(t *testing.T) {
	var authCalls int32
	var entryCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Fatalf("password/sid must not sit in query string: %s", r.URL.RawQuery)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		api := r.FormValue("api")
		method := r.FormValue("method")
		switch r.URL.Path {
		case "/webapi/auth.cgi":
			if method == "login" {
				n := atomic.AddInt32(&authCalls, 1)
				sid := "sid-1"
				if n > 1 {
					sid = "sid-2"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data":    map[string]any{"sid": sid, "synotoken": "tok"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case "/webapi/entry.cgi":
			n := atomic.AddInt32(&entryCalls, 1)
			if n == 1 && r.FormValue("_sid") == "sid-1" {
				// Simulate expired session once to test auto-relogin.
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": map[string]any{"code": 119}})
				return
			}
			if api == "SYNO.FotoTeam.Browse.Folder" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"total":   1,
						"folders": []map[string]any{{"id": 10, "name": "/Photos", "parent_id": 0}},
					},
				})
				return
			}
			if api == "SYNO.FotoTeam.Browse.Item" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"total": 1,
						"items": []map[string]any{{
							"id": 99, "filename": "a.jpg", "folder_id": 10,
							"additional": map[string]any{"thumbnail": map[string]any{"cache_key": "ck-99"}},
						}},
					},
				})
				return
			}
			if api == "SYNO.FotoTeam.Thumbnail" {
				if r.FormValue("cache_key") != "ck-99" {
					t.Fatalf("missing cache_key: %v", r.Form)
				}
				_, _ = w.Write([]byte("JPEG-DATA"))
				return
			}
			if api == "SYNO.Foto.Browse.Album" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data":    map[string]any{"total": 2, "albums": []map[string]any{{"id": 1, "name": "Family"}}},
				})
				return
			}
			t.Fatalf("unexpected API call: %s.%s", api, method)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(config.Env{SynofotoTimeout: 5}, srv.URL, "syno", "secret", "", true, nil, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	items, err := client.FetchItems(context.Background(), 500)
	if err != nil {
		t.Fatalf("FetchItems: %v", err)
	}
	if len(items) != 1 || items[0].Rel != "Photos/a.jpg" || items[0].CacheKey != "ck-99" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if atomic.LoadInt32(&authCalls) != 2 {
		t.Fatalf("expected relogin after 119, authCalls=%d", authCalls)
	}
	thumb, err := client.FetchThumbnail(context.Background(), "99", "sm", "ck-99")
	if err != nil || string(thumb) != "JPEG-DATA" {
		t.Fatalf("FetchThumbnail got (%q, %v)", string(thumb), err)
	}

	probe := client.Test(context.Background(), []string{"Photos"})
	if ok, _ := probe["ok"].(bool); !ok {
		t.Fatalf("Test failed: %+v", probe)
	}
	if !strings.Contains(srv.URL, "http") || probe["mapped_folders"] != 1 || probe["albums"] != 2 {
		t.Fatalf("unexpected probe: %+v", probe)
	}
}

func TestDSMDataListFoldersAndAlbumsParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		api := r.FormValue("api")
		switch r.URL.Path {
		case "/webapi/auth.cgi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"sid": "sid-list", "synotoken": "tok"},
			})
		case "/webapi/entry.cgi":
			switch api {
			case "SYNO.Foto.Browse.Folder":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"list": []map[string]any{
							{"id": 1, "name": "/Moments", "parent_id": 0},
							{"id": 2, "name": "/PhotoLibrary", "parent_id": 0},
						},
					},
				})
			case "SYNO.Foto.Browse.Album":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"list": []map[string]any{
							{"id": 11, "name": "Trip", "type": "normal", "item_count": 3},
							{"id": 12, "name": "Family", "type": "normal", "item_count": 5},
						},
					},
				})
			default:
				t.Fatalf("unexpected API call: %s", api)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(config.Env{SynofotoTimeout: 5}, srv.URL, "syno", "secret", "", false, nil, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	probe := client.Test(context.Background(), []string{"Moments", "PhotoLibrary"})
	if ok, _ := probe["ok"].(bool); !ok {
		t.Fatalf("Test failed: %+v", probe)
	}
	if probe["folders"] != 2 || probe["mapped_folders"] != 2 || probe["albums"] != 2 {
		t.Fatalf("expected folders=2 mapped=2 albums=2 from data.list, got %+v", probe)
	}
	if warnings, ok := probe["warnings"].(*[]string); ok && len(*warnings) != 0 {
		t.Fatalf("expected zero warnings, got %+v", *warnings)
	}
}

func TestCountUsesCountMethod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		api := r.FormValue("api")
		method := r.FormValue("method")
		w.Header().Set("Content-Type", "application/json")
		switch api {
		case "SYNO.API.Auth":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"sid": "s1", "synotoken": "t1"}})
		case "SYNO.Foto.Browse.Item":
			if method == "count" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"count": 42}})
				return
			}
			// Simulate DSM 7 list omitting total/count.
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{map[string]any{"id": 1, "filename": "a.jpg"}}}})
		default:
			t.Fatalf("unexpected API: %s %s", api, method)
		}
	}))
	defer srv.Close()

	client, err := NewClient(config.Env{SynofotoTimeout: 5}, srv.URL, "syno", "secret", "", false, nil, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	cnt, err := client.Count(context.Background())
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if cnt != 42 {
		t.Fatalf("Count() = %d, want 42", cnt)
	}
}

func TestWatchFingerprintDetectsNewItemsWithoutTotal(t *testing.T) {
	var topID int64 = 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		api := r.FormValue("api")
		method := r.FormValue("method")
		w.Header().Set("Content-Type", "application/json")
		switch api {
		case "SYNO.API.Auth":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"sid": "s1", "synotoken": "t1"}})
		case "SYNO.Foto.Browse.Item":
			if method == "count" {
				// Return error or zero to ensure fingerprint detects top item ID change.
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{
				map[string]any{"id": topID, "filename": "IMG.HEIC", "time": 1700000000},
			}}})
		}
	}))
	defer srv.Close()

	client, err := NewClient(config.Env{SynofotoTimeout: 5}, srv.URL, "syno", "secret", "", false, nil, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	fp1, err := client.WatchFingerprint(context.Background())
	if err != nil {
		t.Fatalf("fp1: %v", err)
	}
	topID = 101
	fp2, err := client.WatchFingerprint(context.Background())
	if err != nil {
		t.Fatalf("fp2: %v", err)
	}
	if fp1 == fp2 {
		t.Fatalf("WatchFingerprint did not change when top item changed: %q", fp1)
	}
}

func TestFetchItemsFallsBackToSequentialWhenTotalZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		api := r.FormValue("api")
		method := r.FormValue("method")
		w.Header().Set("Content-Type", "application/json")
		switch api {
		case "SYNO.API.Auth":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"sid": "s1", "synotoken": "t1"}})
		case "SYNO.Foto.Browse.Item":
			if method == "count" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
				return
			}
			limit := r.FormValue("limit")
			offset := r.FormValue("offset")
			if limit == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{map[string]any{"id": 1, "filename": "a.jpg"}}}})
				return
			}
			if offset == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{
					map[string]any{"id": 1, "filename": "a.jpg"},
					map[string]any{"id": 2, "filename": "b.jpg"},
				}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"list": []any{
				map[string]any{"id": 3, "filename": "c.jpg"},
			}}})
		}
	}))
	defer srv.Close()

	client, err := NewClient(config.Env{SynofotoTimeout: 5}, srv.URL, "syno", "secret", "", false, nil, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	items, err := client.FetchItems(context.Background(), 2)
	if err != nil {
		t.Fatalf("FetchItems: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("FetchItems returned %d items, want 3", len(items))
	}
}
