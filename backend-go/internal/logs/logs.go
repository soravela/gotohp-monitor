// Package logs provides a bounded in-memory ring buffer plus optional DB persistence.
// Mirrors Python app/logs.py levels/sources so the UI keeps working unchanged.
package logs

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

type Level int

const (
	Debug Level = 10
	Info  Level = 20
	Warn  Level = 30
	Error Level = 40
	Fatal Level = 50
)

var levelNames = map[Level]string{Debug: "debug", Info: "info", Warn: "warning", Error: "error", Fatal: "critical"}

func (l Level) String() string {
	if n, ok := levelNames[l]; ok {
		return n
	}
	return "info"
}

// ParseLevel maps UI level names to levels.
func ParseLevel(s string) Level {
	switch s {
	case "debug":
		return Debug
	case "warning":
		return Warn
	case "error":
		return Error
	case "critical":
		return Fatal
	default:
		return Info
	}
}

var sourceNames = map[string]string{
	"scan": "扫描", "synofoto": "群晖索引", "upload": "上传", "download": "下载",
	"system": "系统", "alerts": "告警", "gphotos": "云端索引", "monitor": "监控",
}

type Entry struct {
	ID      int64  `json:"id"`
	TS      string `json:"ts"`
	Level   string `json:"level"`
	Source  string `json:"source"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
	RunID   int64  `json:"run_id,omitempty"`
	Key     string `json:"key,omitempty"`
}

const ringSize = 1000

type Logger struct {
	mu     sync.RWMutex
	ring   []Entry
	nextID int64
	writer *sql.DB
	// reader serves read-only queries (Counts24h) so the 1s overview loop never
	// queues behind a long write transaction on the single writer connection.
	reader  *sql.DB
	persist bool
}

func New(writer *sql.DB, persist bool) *Logger {
	return NewWithReader(writer, nil, persist)
}

// NewWithReader builds a logger that writes to writer and reads from reader.
func NewWithReader(writer, reader *sql.DB, persist bool) *Logger {
	if reader == nil {
		reader = writer
	}
	return &Logger{ring: make([]Entry, 0, ringSize), writer: writer, reader: reader, persist: persist && writer != nil}
}

func (l *Logger) log(ctx context.Context, level Level, source, message, key string, runID int64) {
	e := Entry{
		TS: time.Now().UTC().Format(time.RFC3339Nano), Level: level.String(),
		Source: source, Message: message, RunID: runID, Key: key,
	}
	l.mu.Lock()
	l.nextID++
	e.ID = l.nextID
	l.ring = append(l.ring, e)
	if len(l.ring) > ringSize {
		l.ring = l.ring[len(l.ring)-ringSize:]
	}
	l.mu.Unlock()
	if l.persist {
		_, _ = l.writer.ExecContext(ctx, "INSERT INTO logs (ts, level, source, message, data, run_id, key) VALUES (?,?,?,?,?,?,?)",
			e.TS, e.Level, e.Source, e.Message, e.Data, e.RunID, e.Key)
	}
}

func (l *Logger) Debug(ctx context.Context, source, msg string) {
	l.log(ctx, Debug, source, msg, "", 0)
}
func (l *Logger) Info(ctx context.Context, source, msg string) { l.log(ctx, Info, source, msg, "", 0) }
func (l *Logger) Warn(ctx context.Context, source, msg string) { l.log(ctx, Warn, source, msg, "", 0) }
func (l *Logger) Error(ctx context.Context, source, msg string) {
	l.log(ctx, Error, source, msg, "", 0)
}
func (l *Logger) Fatal(ctx context.Context, source, msg string) {
	l.log(ctx, Fatal, source, msg, "", 0)
}

func (l *Logger) WithKey(ctx context.Context, level Level, source, msg, key string, runID int64) {
	l.log(ctx, level, source, msg, key, runID)
}

// Recent returns the newest entries first, filtered by level/source/query.
func (l *Logger) Recent(level, source, query string, limit int) []Entry {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	minLevel := Debug
	if level != "" {
		minLevel = ParseLevel(level)
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Entry, 0, limit)
	for i := len(l.ring) - 1; i >= 0 && len(out) < limit; i-- {
		e := l.ring[i]
		if ParseLevel(e.Level) < minLevel {
			continue
		}
		if source != "" && e.Source != source {
			continue
		}
		if query != "" && !contains(e.Message, query) && !contains(e.Source, query) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Counts24h returns error/warning/critical counts for the overview card.
// Queries SQLite when persistence is enabled so container restarts keep accurate 24h totals.
func (l *Logger) Counts24h() map[string]int {
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	counts := map[string]int{"error": 0, "critical": 0, "warning": 0}
	if l.persist && l.writer != nil {
		rows, err := l.reader.Query(
			"SELECT level, COUNT(*) FROM logs WHERE ts >= ? AND level IN ('error','critical','warning') GROUP BY level",
			cutoff.Format(time.RFC3339))
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var lv string
				var n int
				if rows.Scan(&lv, &n) == nil {
					counts[lv] = n
				}
			}
			return counts
		}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, e := range l.ring {
		ts, err := time.Parse(time.RFC3339Nano, e.TS)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		switch e.Level {
		case "error":
			counts["error"]++
		case "critical":
			counts["critical"]++
		case "warning":
			counts["warning"]++
		}
	}
	return counts
}

func contains(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

// SourceLabel returns the Chinese display label of a source.
func SourceLabel(source string) string {
	if label, ok := sourceNames[source]; ok {
		return label
	}
	return source
}
