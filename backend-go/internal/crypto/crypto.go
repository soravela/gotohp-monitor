// Package crypto is a bit-for-bit Go port of Python app/crypto.py:
// enc:v1:<urlsafe_b64(nonce[16] || tag[32] || ciphertext)> with
// HMAC-SHA256-CTR ( Encrypt-then-MAC ).
package crypto

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const Prefix = "enc:v1:"

var keyOnce sync.Once
var cachedKey []byte
var keyErr error

func IsEncrypted(v string) bool { return strings.HasPrefix(v, Prefix) }

func loadKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoded, err := base64.URLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("密钥文件解码失败: %w", err)
	}
	if len(decoded) != 32 {
		return nil, errors.New("密钥文件长度无效")
	}
	return decoded, nil
}

// LoadKey mirrors crypto.load_key: SECRET_KEY env (sha256) wins, else 0600 key file, else create.
func LoadKey(path string) ([]byte, error) {
	keyOnce.Do(func() {
		if env := strings.TrimSpace(os.Getenv("SECRET_KEY")); env != "" {
			h := sha256.Sum256([]byte(env))
			cachedKey = h[:]
			return
		}
		if raw, err := loadKeyFile(path); err == nil {
			cachedKey = raw
			return
		} else if !os.IsNotExist(err) {
			keyErr = err
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			keyErr = err
			return
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			keyErr = err
			return
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if os.IsExist(err) {
			if raw, err2 := loadKeyFile(path); err2 == nil {
				cachedKey = raw
				return
			} else {
				keyErr = err2
				return
			}
		}
		if err != nil {
			keyErr = err
			return
		}
		_, writeErr := f.Write([]byte(base64.URLEncoding.EncodeToString(raw) + "\n"))
		closeErr := f.Close()
		_ = os.Chmod(path, 0o600)
		if writeErr != nil {
			keyErr = writeErr
			return
		}
		if closeErr != nil {
			keyErr = closeErr
			return
		}
		cachedKey = raw
	})
	return cachedKey, keyErr
}

func hmacSHA256(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(msg)
	return m.Sum(nil)
}

func keystream(encKey []byte, length int) []byte {
	out := make([]byte, 0, ((length+31)/32)*32)
	var counter [4]byte
	for written := 0; written < length; written += 32 {
		binary.BigEndian.PutUint32(counter[:], uint32((written / 32)))
		out = append(out, hmacSHA256(encKey, counter[:])...)
	}
	return out[:length]
}

func Encrypt(key []byte, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	encKey := hmacSHA256(key, append([]byte("enc:"), nonce...))
	macKey := hmacSHA256(key, append([]byte("mac:"), nonce...))
	pt := []byte(plaintext)
	ks := keystream(encKey, len(pt))
	ct := make([]byte, len(pt))
	for i := range pt {
		ct[i] = pt[i] ^ ks[i]
	}
	tag := hmacSHA256(macKey, append(append([]byte(Prefix), nonce...), ct...))
	blob := make([]byte, 0, 16+32+len(ct))
	blob = append(blob, nonce...)
	blob = append(blob, tag...)
	blob = append(blob, ct...)
	return Prefix + base64.URLEncoding.EncodeToString(blob), nil
}

func Decrypt(key []byte, token string) (string, error) {
	if !IsEncrypted(token) {
		return token, nil
	}
	raw, err := base64.URLEncoding.DecodeString(strings.TrimSpace(token[len(Prefix):]))
	if err != nil {
		return "", errors.New("密文解码失败")
	}
	if len(raw) < 48 {
		return "", errors.New("密文长度无效")
	}
	nonce, tag, ct := raw[:16], raw[16:48], raw[48:]
	macKey := hmacSHA256(key, append([]byte("mac:"), nonce...))
	expected := hmacSHA256(macKey, append(append([]byte(Prefix), nonce...), ct...))
	if subtle.ConstantTimeCompare(tag, expected) != 1 {
		return "", errors.New("密文校验失败")
	}
	encKey := hmacSHA256(key, append([]byte("enc:"), nonce...))
	ks := keystream(encKey, len(ct))
	pt := make([]byte, len(ct))
	for i := range ct {
		pt[i] = ct[i] ^ ks[i]
	}
	return string(pt), nil
}
