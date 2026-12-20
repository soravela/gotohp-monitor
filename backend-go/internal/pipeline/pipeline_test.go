package pipeline

import (
	"testing"

	"gotohp-monitor/internal/catalog"
)

func asset(id int64, rel, ext, kind, status, liveRole string, pair int64, size int64) Asset {
	dir := ""
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' {
			dir = rel[:i]
			break
		}
	}
	return Asset{ID: id, Rel: rel, Dir: dir, Name: rel, Ext: ext, Kind: kind, Status: status, LiveRole: liveRole, LivePairID: pair, Size: size}
}

func TestBuildUnitsPlainFiles(t *testing.T) {
	rows := []Asset{
		asset(1, "Photos/ajpg", "jpg", "photo", "pending", "", 0, 100),
		asset(2, "Photos/bjpg", "jpg", "photo", "uploaded", "", 0, 100),
		asset(3, "Photos/cmp4", "mp4", "video", "pending", "", 0, 100),
	}
	// Parity with Python app/catalog.py: uploaded files are skipped, and video
	// is out of scope while include_video is false -> exactly 1 unit.
	units := BuildUnits(rows, Settings{UploadInclude: []string{""}, LivePhotos: true}, nil)
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1 (uploaded skipped, video out of scope)", len(units))
	}
	if units[0].Size != 100 || len(units[0].PendingIDs) != 1 {
		t.Fatalf("unit0 = %+v", units[0])
	}
}

func TestBuildUnitsLivePair(t *testing.T) {
	rows := []Asset{
		asset(1, "Photos/ajpg", "jpg", "photo", "pending", "still", 2, 100),
		asset(2, "Photos/amov", "mov", "video", "pending", "video", 1, 50),
	}
	units := BuildUnits(rows, Settings{UploadInclude: []string{""}, LivePhotos: true, IncludeVideo: true}, nil)
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1 merged live unit", len(units))
	}
	u := units[0]
	if u.Kind != "live" {
		t.Fatalf("kind = %s, want live", u.Kind)
	}
	if len(u.AssetIDs) != 2 || u.Size != 150 {
		t.Fatalf("unit = %+v", u)
	}
}

func TestBuildUnitsLiveStillAlreadyUploaded(t *testing.T) {
	rows := []Asset{
		asset(1, "Photos/ajpg", "jpg", "photo", "uploaded", "still", 2, 100),
		asset(2, "Photos/amov", "mov", "video", "pending", "video", 1, 50),
	}
	units := BuildUnits(rows, Settings{UploadInclude: []string{""}, LivePhotos: true, IncludeVideo: true}, nil)
	if len(units) != 1 || units[0].Kind != "live" {
		t.Fatalf("units = %+v", units)
	}
	// only the video is pending -> size 50
	if units[0].Size != 50 {
		t.Fatalf("size = %d, want 50", units[0].Size)
	}
}

func TestBuildUnitsScopeExclusion(t *testing.T) {
	rows := []Asset{
		asset(1, "Photos/ajpg", "jpg", "photo", "pending", "", 0, 100),
		asset(2, "Private/bjpg", "jpg", "photo", "pending", "", 0, 100),
	}
	units := BuildUnits(rows, Settings{UploadInclude: []string{""}, UploadExclude: []string{"Private"}, LivePhotos: true}, nil)
	if len(units) != 1 {
		t.Fatalf("units = %d, want 1", len(units))
	}
	if units[0].AssetIDs[0] != 1 {
		t.Fatalf("wrong unit selected: %+v", units[0])
	}
}

func TestBuildUnitsEmptyInclude(t *testing.T) {
	rows := []Asset{asset(1, "Photos/ajpg", "jpg", "photo", "pending", "", 0, 100)}
	if u := BuildUnits(rows, Settings{UploadInclude: []string{}}, nil); len(u) != 0 {
		t.Fatalf("expected no units, got %d", len(u))
	}
}

func TestSnapshotStats(t *testing.T) {
	rows := []Asset{
		asset(1, "Photos/ajpg", "jpg", "photo", "pending", "", 0, 100),
		asset(2, "Photos/bjpg", "jpg", "photo", "uploaded", "", 0, 200),
		asset(3, "Other/cjpg", "jpg", "photo", "failed", "", 0, 50),
	}
	snap := BuildSnapshot(rows, Settings{UploadInclude: []string{""}, LivePhotos: true}, []string{"Photos", "Other"}, nil)
	if snap.Total.Files != 3 {
		t.Fatalf("files = %d", snap.Total.Files)
	}
	if snap.Total.Google != 1 || snap.Total.Queued != 1 || snap.Total.Failed != 1 {
		t.Fatalf("total = %+v", snap.Total)
	}
	if snap.Total.QueuedSize != 100 {
		t.Fatalf("queued size = %d", snap.Total.QueuedSize)
	}
	if snap.Total.Size != 350 {
		t.Fatalf("size = %d", snap.Total.Size)
	}
	if snap.MountStats["Photos"].Files != 2 {
		t.Fatalf("mount stats = %+v", snap.MountStats)
	}
}

func TestReadinessOrder(t *testing.T) {
	// not mounted & not configured -> upload blocked with mount hint
	r := ComputeReadiness(ReadinessInput{})
	if r.UploadReady {
		t.Fatal("upload must be blocked")
	}
	if r.UploadReason != "未挂载任何图库目录，请在 compose.yaml 挂载 /library" {
		t.Fatalf("reason = %q", r.UploadReason)
	}
	// mounted without Synology Photos -> works independently once local + remote synced
	rLocal := ComputeReadiness(ReadinessInput{HasMounts: true, SynoConfigured: false, SynoSynced: true, RemoteSynced: true, ProviderOK: true})
	if !rLocal.UploadReady || !rLocal.DownloadReady || !rLocal.Reconciled {
		t.Fatalf("mounted without synology should be ready: %+v", rLocal)
	}
	// mounted without Synology Photos, not yet scanned -> prompts local scan (not Synology setup)
	rLocalUnscanned := ComputeReadiness(ReadinessInput{HasMounts: true, SynoConfigured: false})
	if rLocalUnscanned.UploadReady || rLocalUnscanned.UploadReason != "请先点击「刷新索引」扫描本地图库" {
		t.Fatalf("unexpected local unscanned readiness: %+v", rLocalUnscanned)
	}
	// fully synced with Synology -> ready
	r2 := ComputeReadiness(ReadinessInput{SynoConfigured: true, SynoSynced: true, RemoteSynced: true, ProviderOK: true})
	if !r2.UploadReady || !r2.DownloadReady || !r2.Reconciled {
		t.Fatalf("should be ready: %+v", r2)
	}
	// running -> locked with ETA
	r3 := ComputeReadiness(ReadinessInput{SynoConfigured: true, SynoSynced: true, SynoRunning: true, SynoETA: 90})
	if r3.UploadReady {
		t.Fatal("must be locked while running")
	}
	if r3.UploadReason == "" {
		t.Fatal("reason missing")
	}
	// unhashed files block
	r4 := ComputeReadiness(ReadinessInput{SynoConfigured: true, SynoSynced: true, RemoteSynced: true, ProviderOK: true, UnhashedInScope: 5})
	if r4.UploadReady || r4.Reconciled {
		t.Fatal("unhashed must block")
	}
}

func TestFmtETA(t *testing.T) {
	if fmtETA(0) != "" {
		t.Fatal("0 should be empty")
	}
	if fmtETA(30) != "30 秒" {
		t.Fatalf("30 -> %q", fmtETA(30))
	}
	if fmtETA(120) != "2 分钟" {
		t.Fatalf("120 -> %q", fmtETA(120))
	}
	if fmtETA(7200) != "2 小时" {
		t.Fatalf("7200 -> %q", fmtETA(7200))
	}
}

// TestUploadExtsMatchesScannerSets guards against the two tables drifting
// apart again: whatever the scanner indexes, the upload filter must accept.
func TestUploadExtsMatchesScannerSets(t *testing.T) {
	photo, raw, video := catalog.Exts()
	up := uploadExts(true)
	for _, set := range []map[string]bool{photo, raw, video} {
		for e := range set {
			if !up[e] {
				t.Fatalf("scanner indexes .%s but upload filter rejects it", e)
			}
		}
	}
	noVideo := uploadExts(false)
	for e := range video {
		if noVideo[e] {
			t.Fatalf("video .%s accepted although video upload is off", e)
		}
	}
}
