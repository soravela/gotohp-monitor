// Package auth ports Python app/auth.py: scrypt password hashes + sha256-only session tokens.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"

	"gotohp-monitor/internal/config"
)

const (
	Cookie      = "gm_session"
	SessionDays = 30
	MinLength   = 6
	MaxFails    = 5
	LockSeconds = 300
)

var publicPaths = map[string]bool{
	"/api/health": true, "/api/auth/status": true, "/api/auth/login": true,
	"/api/auth/setup": true, "/api/auth/logout": true,
}

func IsPublic(path string) bool { return publicPaths[path] }

func HashPW(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := scrypt.Key([]byte(pw), salt, 1<<14, 8, 1, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("scrypt$%d$8$1$%s$%s", 1<<14, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func VerifyHash(pw, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, errN := strconv.Atoi(parts[1])
	r, errR := strconv.Atoi(parts[2])
	p, errP := strconv.Atoi(parts[3])
	salt, errS := hex.DecodeString(parts[4])
	want, errD := hex.DecodeString(parts[5])
	if errN != nil || errR != nil || errP != nil || errS != nil || errD != nil || len(want) == 0 {
		return false
	}
	got, err := scrypt.Key([]byte(pw), salt, n, r, p, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

func tokenDigest(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func nowISO() string { return time.Now().UTC().Format(time.RFC3339Nano) }

type Manager struct {
	env    config.Env
	db     *sql.DB
	reader *sql.DB
	mu     sync.Mutex
	fails  map[string]failRecord
}

type failRecord struct {
	count int
	until time.Time
}

func NewManager(env config.Env, db *sql.DB) *Manager {
	return &Manager{env: env, db: db, reader: db, fails: map[string]failRecord{}}
}

// SetReader routes read-only auth checks (ValidSession, PWSet, CheckPW) to the
// dedicated SQLite reader pool so heavy background writes never block HTTP auth.
func (m *Manager) SetReader(r *sql.DB) {
	if r != nil {
		m.reader = r
	}
}

func (m *Manager) readDB() *sql.DB {
	if m.reader != nil {
		return m.reader
	}
	return m.db
}

func (m *Manager) ManagedByEnv() bool { return m.env.WebPW != "" }

func (m *Manager) PWSet() (bool, error) {
	if m.ManagedByEnv() {
		return true, nil
	}
	var value string
	err := m.readDB().QueryRow("SELECT value FROM secrets WHERE key = 'web_pw'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) CheckPW(pw string) (bool, error) {
	if m.env.WebPW != "" {
		return subtle.ConstantTimeCompare([]byte(pw), []byte(m.env.WebPW)) == 1, nil
	}
	var stored string
	err := m.readDB().QueryRow("SELECT value FROM secrets WHERE key = 'web_pw'").Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return VerifyHash(pw, stored), nil
}

func (m *Manager) SetPW(pw string) error {
	if m.env.WebPW != "" {
		return errors.New("访问密码由环境变量管理，页面不能修改")
	}
	if len(pw) < MinLength {
		return fmt.Errorf("密码至少 %d 位", MinLength)
	}
	if len(pw) > 256 {
		return errors.New("密码太长")
	}
	hash, err := HashPW(pw)
	if err != nil {
		return err
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO secrets (key, value, updated_at) VALUES ('web_pw', ?, ?) "+
		"ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at", hash, nowISO()); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM sessions"); err != nil {
		return err
	}
	return tx.Commit()
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for i, b := range buf {
		buf[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(buf), nil
}

func (m *Manager) CreateSession(client string) (string, error) {
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	expires := now.AddDate(0, 0, SessionDays)
	if len(client) > 200 {
		client = client[:200]
	}
	_, err = m.db.Exec("DELETE FROM sessions WHERE expires_at < ?", nowISO())
	if err != nil {
		return "", err
	}
	_, err = m.db.Exec("INSERT INTO sessions (token_hash, client, created_at, expires_at) VALUES (?, ?, ?, ?)",
		tokenDigest(tok), client, now.Format(time.RFC3339Nano), expires.Format(time.RFC3339Nano))
	return tok, err
}

func (m *Manager) ValidSession(token string) bool {
	if token == "" {
		return false
	}
	var expires string
	err := m.readDB().QueryRow("SELECT expires_at FROM sessions WHERE token_hash = ?", tokenDigest(token)).Scan(&expires)
	if err != nil {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, expires)
	return err == nil && t.After(time.Now().UTC())
}

func (m *Manager) DeleteSession(token string) {
	if token != "" {
		_, _ = m.db.Exec("DELETE FROM sessions WHERE token_hash = ?", tokenDigest(token))
	}
}

func (m *Manager) ThrottleCheck(client string) error {
	m.mu.Lock()
	rec := m.fails[client]
	m.mu.Unlock()
	if rem := time.Until(rec.until); rem > 0 {
		return fmt.Errorf("密码错误次数太多，请 %d 秒后再试", int(rem.Seconds())+1)
	}
	return nil
}

func (m *Manager) RecordFailure(client string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, v := range m.fails {
		// Only drop records whose lockout has already expired. Counting records
		// (no lockout yet) carry a zero until and must survive the sweep.
		if !v.until.IsZero() && !v.until.After(now) {
			delete(m.fails, k)
		}
	}
	rec := m.fails[client]
	rec.count++
	if rec.count >= MaxFails {
		m.fails[client] = failRecord{0, now.Add(LockSeconds * time.Second)}
	} else {
		m.fails[client] = rec
	}
}

func (m *Manager) RecordSuccess(client string) {
	m.mu.Lock()
	delete(m.fails, client)
	m.mu.Unlock()
}
