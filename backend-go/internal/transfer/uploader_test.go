package transfer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/hub"
	"gotohp-monitor/internal/pipeline"
)

func newTestUploader(t *testing.T) (*Uploader, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "db.sqlite")+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	env := config.Env{
		DataDir: dir, WorkDir: filepath.Join(dir, "work"),
		LibraryRoot:   filepath.Join(dir, "library"),
		GotohpCommand: []string{"gotohp-cli"},
	}
	return NewUploader(env, db, db, hub.New(), make([]byte, 32)), db
}

func TestUploaderRunsWithoutRequestContext(t *testing.T) {
	u, _ := newTestUploader(t)
	units := []pipeline.Unit{
		{Kind: "photo", Rels: []string{"Photos/a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}, Size: 10},
		{Kind: "photo", Rels: []string{"Photos/b.jpg"}, AssetIDs: []int64{2}, PendingIDs: []int64{2}, Size: 20},
	}
	// The context is cancelled immediately (as an HTTP request context would be).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := u.Start(ctx, StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	// The run must still complete all units.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := u.hub.Live(); p.Kind == "upload" && !p.Running && p.Done == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("upload did not complete: %+v", u.hub.Live())
}

func TestUploaderAlbumLockIsActiveWhileRunning(t *testing.T) {
	u, _ := newTestUploader(t)
	units := make([]pipeline.Unit, 0, 200)
	for i := 0; i < 200; i++ {
		units = append(units, pipeline.Unit{
			Kind: "photo", Rels: []string{"Photos/x.jpg"},
			AssetIDs: []int64{int64(i + 1)}, PendingIDs: []int64{int64(i + 1)}, Size: 10,
		})
	}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	// While running, IsActive must be true so the API rejects album changes.
	active := u.IsActive()
	_ = u.Stop()
	<-time.After(100 * time.Millisecond)
	if !active {
		t.Fatal("uploader should report active while running")
	}
	if u.IsActive() {
		t.Fatal("uploader should not be active after stop")
	}
}

func TestUploaderRejectsSecondStart(t *testing.T) {
	u, _ := newTestUploader(t)
	units := []pipeline.Unit{{Kind: "photo", Rels: []string{"Photos/a.jpg"}, AssetIDs: []int64{1}, PendingIDs: []int64{1}}}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err != nil {
		t.Fatal(err)
	}
	if err := u.Start(context.Background(), StartOptions{Mode: "simulate", Units: units}); err == nil {
		t.Fatal("second start must be rejected")
	}
	_ = u.Stop()
}

func TestUploadBatchSize(t *testing.T) {
	cases := []struct {
		threads int
		want    int
	}{
		{threads: 1, want: 50},
		{threads: 4, want: 128},
		{threads: 16, want: 500},
		{threads: 32, want: 500},
	}
	for _, tc := range cases {
		if got := uploadBatchSize(tc.threads); got != tc.want {
			t.Fatalf("uploadBatchSize(%d) = %d, want %d", tc.threads, got, tc.want)
		}
	}
}
