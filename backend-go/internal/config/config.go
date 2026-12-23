// Package config loads deployment-level environment variables, matching Python app/config.py.
package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const Version = "0.9.1"

// Env mirrors app.config.Env. Derived paths are methods rather than duplicated fields.
type Env struct {
	DataDir         string
	WorkDir         string
	LibraryRoot     string
	GotohpCommand   []string
	GotohpConfig    string
	ReadOnly        bool
	UploadEnabled   bool
	DownloadEnabled bool
	AuthEnabled     bool
	WebPW           string
	Background      bool
	TZ              string
	LogLevel        string
	SimulateDelay   float64
	DefaultProxy    string
	DownloadDir     string
	DownloadMount   string
	RemoteIndexFile string
	// IgnoreDirs are directory names never descended into while scanning
	// (Synology system folders by default). Extends, never replaces, the
	// built-in list.
	IgnoreDirs []string
	// MediaExts holds the configurable media extension sets (no leading dot).
	MediaExts          MediaExtSets
	GpmcCommand        []string
	GpmcConfig         string
	SynofotoTimeout    float64
	SynofotoVerifyTLS  bool
	TransferMaxRetries int
}

func (e Env) DBPath() string        { return filepath.Join(e.DataDir, "monitor-v1.db") }
func (e Env) BackupDir() string     { return filepath.Join(e.DataDir, "backups") }
func (e Env) SecretKeyPath() string { return filepath.Join(e.DataDir, ".secret.key") }
func (e Env) LogDir() string        { return filepath.Join(e.DataDir, "logs") }
func (e Env) GotohpHome() string    { return filepath.Join(e.WorkDir, "gotohp-home") }
func (e Env) ImportDir() string     { return filepath.Dir(e.RemoteIndexFile) }

// MediaExtSets is the configurable set of media extensions.
type MediaExtSets struct {
	Photo []string
	RAW   []string
	Video []string
}

// DefaultIgnoreDirs are always skipped in addition to Env.IgnoreDirs.
var DefaultIgnoreDirs = []string{
	"@eaDir", "#recycle", "#snapshot", ".@__thumb",
	"@SynoResource", ".SynologyWorkingDirectory", "@Recently-Snapshot",
}

// DefaultMediaExts matches the sets that were previously hard-coded.
var DefaultMediaExts = MediaExtSets{
	Photo: []string{"heic", "heif", "jpg", "jpeg", "png", "gif", "webp", "avif", "tif", "tiff", "bmp"},
	RAW:   []string{"dng", "arw", "cr2", "cr3", "nef", "raf", "orf", "rw2"},
	Video: []string{"mov", "mp4", "m4v", "3gp", "avi", "mkv", "mts", "m2ts", "webm"},
}

// csvOr returns the parsed env value, or def when it is unset or empty.
func csvOr(raw string, def []string) []string {
	parsed := ParseCSVList(raw)
	if len(parsed) == 0 {
		return def
	}
	return parsed
}

// ParseCSVList splits a comma-separated env value, trimming and dropping blanks.
func ParseCSVList(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (e Env) RealUploadBlock() string {
	if e.ReadOnly {
		return "READ_ONLY=true"
	}
	if !e.UploadEnabled {
		return "UPLOAD_ENABLED=false"
	}
	return ""
}

func (e Env) RealDownloadBlock() string {
	if !e.DownloadEnabled {
		return "DOWNLOAD_ENABLED=false"
	}
	return ""
}

func envBool(name string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if v == "" {
		return def
	}
	return v != "0" && v != "false" && v != "no" && v != "off"
}

func envFloat(name string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

func envInt(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func splitCommand(s string, fallback []string) []string {
	parts := strings.Fields(s) // deployment values are simple CLI strings; shlex parity via shell quoting not required for Phase 0
	if len(parts) == 0 {
		return fallback
	}
	return parts
}

func Load() Env {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	command := splitCommand(os.Getenv("GOTOHP_COMMAND"), []string{"/opt/gotohp/gotohp-cli"})
	gotohpConfig := os.Getenv("GOTOHP_CONFIG")
	if gotohpConfig == "" {
		gotohpConfig = filepath.Join(dataDir, "gotohp", "gotohp.config")
	}
	remoteIndex := os.Getenv("REMOTE_INDEX_FILE")
	if remoteIndex == "" {
		remoteIndex = filepath.Join(dataDir, "import", "remote-index.json")
	}
	gpmcConfig := os.Getenv("GPMC_CONFIG")
	if gpmcConfig == "" {
		gpmcConfig = filepath.Join(dataDir, "gotohp", "gotohp.config")
	}
	downloadDir := os.Getenv("DOWNLOAD_DIR")
	if downloadDir == "" {
		downloadDir = "/download_target"
	}
	downloadMount := os.Getenv("DOWNLOAD_MOUNT")
	if downloadMount == "" {
		downloadMount = "FromGoogle"
	}
	tz := os.Getenv("TZ")
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	logLevel := strings.ToUpper(os.Getenv("LOG_LEVEL"))
	if logLevel == "" {
		logLevel = "INFO"
	}
	return Env{
		DataDir:         dataDir,
		WorkDir:         envOr("WORK_DIR", "work"),
		LibraryRoot:     envOr("LIBRARY_ROOT", "/library"),
		GotohpCommand:   command,
		GotohpConfig:    gotohpConfig,
		ReadOnly:        envBool("READ_ONLY", false),
		UploadEnabled:   envBool("UPLOAD_ENABLED", true),
		DownloadEnabled: envBool("DOWNLOAD_ENABLED", true),
		AuthEnabled:     envBool("AUTH_ENABLED", true),
		WebPW:           os.Getenv("WEB_PASSWORD"),
		Background:      envBool("BACKGROUND_TASKS", true),
		TZ:              tz,
		LogLevel:        logLevel,
		SimulateDelay:   envFloat("SIMULATE_DELAY", 0.3),
		DefaultProxy:    strings.TrimSpace(os.Getenv("PROXY")),
		DownloadDir:     downloadDir,
		DownloadMount:   downloadMount,
		RemoteIndexFile: remoteIndex,
		IgnoreDirs:      ParseCSVList(os.Getenv("IGNORE_DIRS")),
		MediaExts: MediaExtSets{
			Photo: csvOr(os.Getenv("MEDIA_PHOTO_EXTS"), DefaultMediaExts.Photo),
			RAW:   csvOr(os.Getenv("MEDIA_RAW_EXTS"), DefaultMediaExts.RAW),
			Video: csvOr(os.Getenv("MEDIA_VIDEO_EXTS"), DefaultMediaExts.Video),
		},
		GpmcCommand:        strings.Fields(os.Getenv("GPMC_COMMAND")),
		GpmcConfig:         gpmcConfig,
		SynofotoTimeout:    envFloat("SYNOFOTO_TIMEOUT", 5.0),
		SynofotoVerifyTLS:  envBool("SYNOFOTO_VERIFY_TLS", false),
		TransferMaxRetries: envInt("TRANSFER_MAX_RETRIES", 3),
	}
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
