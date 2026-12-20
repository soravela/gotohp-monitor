package auth

import (
	"encoding/json"
	"os"
	"testing"
)

func TestScryptRoundTrip(t *testing.T) {
	hash, err := HashPW("correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyHash("correct-horse", hash) {
		t.Fatal("valid password rejected")
	}
	if VerifyHash("wrong", hash) {
		t.Fatal("invalid password accepted")
	}
}

func TestVerifyPythonStyleHash(t *testing.T) {
	data, err := os.ReadFile("../../testdata/scrypt_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Password, Hash string }
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if !VerifyHash(v.Password, v.Hash) {
		t.Fatalf("Python-generated scrypt hash rejected: %s", v.Hash)
	}
	for _, bad := range []string{"", "md5$1$a$b", "scrypt$16384$8$1$zz$00"} {
		if VerifyHash("pw", bad) {
			t.Fatalf("accepted bad hash %q", bad)
		}
	}
}

func TestRecordFailureLocksOutAfterMaxFails(t *testing.T) {
	m := &Manager{fails: map[string]failRecord{}}
	for i := 0; i < MaxFails-1; i++ {
		if err := m.ThrottleCheck("1.2.3.4"); err != nil {
			t.Fatalf("locked out after only %d failures: %v", i+1, err)
		}
		m.RecordFailure("1.2.3.4")
	}
	m.RecordFailure("1.2.3.4")
	if err := m.ThrottleCheck("1.2.3.4"); err == nil {
		t.Fatalf("still not locked out after %d failures", MaxFails)
	}
	// Another client is unaffected.
	if err := m.ThrottleCheck("5.6.7.8"); err != nil {
		t.Fatalf("unrelated client locked out: %v", err)
	}
	m.RecordSuccess("1.2.3.4")
	if err := m.ThrottleCheck("1.2.3.4"); err != nil {
		t.Fatalf("still locked out after a success: %v", err)
	}
}
