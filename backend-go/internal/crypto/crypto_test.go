package crypto

import (
	"encoding/json"
	"os"
	"testing"
)

type vector struct {
	Plaintext string `json:"plaintext"`
	Token     string `json:"token"`
	Decrypted string `json:"decrypted"`
}

func TestPythonInterop(t *testing.T) {
	data, err := os.ReadFile("../../testdata/crypto_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []vector
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	for _, v := range vectors {
		got, err := Decrypt(key, v.Token)
		if err != nil {
			t.Fatalf("decrypt %q: %v", v.Plaintext, err)
		}
		if got != v.Decrypted {
			t.Fatalf("decrypt %q = %q, want %q", v.Plaintext, got, v.Decrypted)
		}
		if v.Plaintext != "" {
			tok, err := Encrypt(key, v.Plaintext)
			if err != nil {
				t.Fatal(err)
			}
			back, err := Decrypt(key, tok)
			if err != nil || back != v.Plaintext {
				t.Fatalf("roundtrip %q = %q, err=%v", v.Plaintext, back, err)
			}
		}
	}
}

func TestTamper(t *testing.T) {
	key := make([]byte, 32)
	tok, err := Encrypt(key, "secret")
	if err != nil {
		t.Fatal(err)
	}
	// flip a byte in the base64 payload
	runes := []rune(tok)
	if runes[len(runes)-1] == 'A' {
		runes[len(runes)-1] = 'B'
	} else {
		runes[len(runes)-1] = 'A'
	}
	if _, err := Decrypt(key, string(runes)); err == nil {
		t.Fatal("tampered token should fail")
	}
}
