package gotohp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gotohp-monitor/internal/config"
	"gotohp-monitor/internal/crypto"
)

func testEnv(t *testing.T) (config.Env, []byte) {
	t.Helper()
	dir := t.TempDir()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	env := config.Env{
		DataDir: dir, WorkDir: filepath.Join(dir, "work"),
		GotohpCommand: []string{"gotohp-cli"},
		GotohpConfig:  filepath.Join(dir, "gotohp.config"),
	}
	return env, key
}

func TestUploadCommandMatchesPython(t *testing.T) {
	env, _ := testEnv(t)
	cmd, err := UploadCommand(env, []string{"/library/a.jpg"}, 4, "", "", true, "/tmp/cfg")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd, " ")
	for _, want := range []string{
		"gotohp-cli upload /library/a.jpg",
		"--events-jsonl", "--no-tui", "--threads 4", "--config /tmp/cfg",
		"--pair-live-photos", "--ignore-apple-metadata", "--update-existing-photos-to-live", "--upload-incomplete-live-photos",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("command %q missing %q", joined, want)
		}
	}
	// no --saver (original quality) and no album (root by default)
	if strings.Contains(joined, "--saver") || strings.Contains(joined, "--album") {
		t.Fatalf("unexpected flags: %q", joined)
	}
}

func TestUploadCommandRejectsDelete(t *testing.T) {
	env, _ := testEnv(t)
	env.GotohpCommand = []string{"gotohp-cli", "-d"}
	if _, err := UploadCommand(env, []string{"/a.jpg"}, 1, "", "", true, "/tmp/c"); err == nil {
		t.Fatal("must reject -d")
	}
	env.GotohpCommand = []string{"gotohp-cli"}
	cmd, err := UploadCommand(env, []string{"/a.jpg"}, 1, "", "", true, "/tmp/c")
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range cmd {
		if arg == "-d" || strings.HasPrefix(arg, "--delete") {
			t.Fatalf("forbidden arg %q", arg)
		}
	}
}

func TestUploadCommandAlbumAndProxy(t *testing.T) {
	env, _ := testEnv(t)
	cmd, _ := UploadCommand(env, []string{"/a.jpg"}, 2, "http://proxy", "MyAlbum", false, "/tmp/c")
	joined := strings.Join(cmd, " ")
	if !strings.Contains(joined, "--album MyAlbum") || !strings.Contains(joined, "--proxy http://proxy") {
		t.Fatalf("command = %q", joined)
	}
	if strings.Contains(joined, "--pair-live-photos") {
		t.Fatal("live pairing must be off")
	}
}

func TestCredentialRoundTripAndWipe(t *testing.T) {
	env, key := testEnv(t)
	if err := WriteConfig(env, key, "Token=aas_et/secret"); err != nil {
		t.Fatal(err)
	}
	// stored value must be encrypted, not plaintext
	raw, _ := os.ReadFile(env.GotohpConfig)
	if strings.Contains(string(raw), "aas_et") {
		t.Fatal("credential stored in plaintext")
	}
	plain, err := ReadConfig(env, key)
	if err != nil || plain != "Token=aas_et/secret" {
		t.Fatalf("read back = %q err=%v", plain, err)
	}
	cred, err := NewTempCredential(env, key)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(cred.Path)
	if !strings.Contains(string(body), "aas_et") {
		t.Fatal("temp credential missing plaintext")
	}
	dir := filepath.Dir(cred.Path)
	cred.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("temp credential dir must be removed")
	}
	// the encrypted config must still be readable
	plain2, err := ReadConfig(env, key)
	if err != nil || plain2 != "Token=aas_et/secret" {
		t.Fatalf("after wipe read = %q err=%v", plain2, err)
	}
}

func TestWriteConfigEmptyRemoves(t *testing.T) {
	env, key := testEnv(t)
	if err := WriteConfig(env, key, "x"); err != nil {
		t.Fatal(err)
	}
	if err := WriteConfig(env, key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(env.GotohpConfig); !os.IsNotExist(err) {
		t.Fatal("config should be removed")
	}
}

func TestCryptoInteropWithGotohpConfig(t *testing.T) {
	env, key := testEnv(t)
	token, err := crypto.Encrypt(key, "Token=aas_et/x")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.GotohpConfig, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadConfig(env, key)
	if err != nil || got != "Token=aas_et/x" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestErrorClassConflict409AndRetryable(t *testing.T) {
	msg := "commit Live Photo: commit failed after 1 attempt(s): request failed with status 409: \x08\n\x12\x1aThe operation was aborted."
	if got := ErrorClass(msg); got != "conflict" {
		t.Fatalf("ErrorClass(409) = %q, want conflict", got)
	}
	if !IsRetryable("conflict") {
		t.Fatal("conflict error class must be retryable")
	}
}

func TestErrorClassRejectedAndNotRetryable(t *testing.T) {
	msg := "error committing file: commit failed after 1 attempt(s): failed to parse accepted response: upload rejected by API: media key is empty or missing"
	if got := ErrorClass(msg); got != "rejected" {
		t.Fatalf("ErrorClass(rejected) = %q, want rejected", got)
	}
	if got := ErrorClass("Live Photo media key not received"); got != "rejected" {
		t.Fatalf("ErrorClass(Live Photo media key not received) = %q, want rejected", got)
	}
	if got := ErrorClass("/lib/corrupt_file.jpg: connection refused"); got != "network" {
		t.Fatalf("ErrorClass(network on corrupt filename) = %q, want network", got)
	}
	if IsRetryable("rejected") {
		t.Fatal("rejected error class must not be retryable")
	}
}

func TestEventWorkerIDAndNormalizeProgressStatus(t *testing.T) {
	if wid, ok := EventWorkerID(map[string]any{"WorkerID": float64(5)}); !ok || wid != 5 {
		t.Fatalf("EventWorkerID = (%d, %v), want (5, true)", wid, ok)
	}
	if wid, ok := EventWorkerID(map[string]any{}); ok || wid != -1 {
		t.Fatalf("missing EventWorkerID = (%d, %v), want (-1, false)", wid, ok)
	}
	if lbl, term := NormalizeProgressStatus("Checking if file exists in library..."); term || lbl != "查重中" {
		t.Fatalf("NormalizeProgressStatus(checking) = (%q, %v)", lbl, term)
	}
	if lbl, term := NormalizeProgressStatus("Hashing..."); term || lbl != "计算哈希" {
		t.Fatalf("NormalizeProgressStatus(hashing) = (%q, %v)", lbl, term)
	}
	if _, term := NormalizeProgressStatus("done"); !term {
		t.Fatal("done status must be terminal")
	}
	if _, term := NormalizeProgressStatus("upload error: 409"); !term {
		t.Fatal("upload error status must be terminal")
	}
}
