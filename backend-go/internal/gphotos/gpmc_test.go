package gphotos

import (
	"bytes"
	"os"
	"testing"
)

// The gotohp config lists the credentials of every account plus a "selected"
// marker. gpmc needs one query string, so the selected account must win.
func TestSelectAuthDataPicksSelectedAccount(t *testing.T) {
	configText := `account:
    credentials:
        - Email=first%40gmail.com&Token=aaa&androidId=111
        - Email=second%40gmail.com&Token=bbb&androidId=222
    selected: second@gmail.com
`
	got := selectAuthData(configText)
	if got != "Email=second%40gmail.com&Token=bbb&androidId=222" {
		t.Fatalf("选中的账号不对: %q", got)
	}
}

// Without a "selected" marker the first credential is used.
func TestSelectAuthDataFallsBackToFirst(t *testing.T) {
	configText := `account:
    credentials:
        - Email=first%40gmail.com&Token=aaa&androidId=111
        - Email=second%40gmail.com&Token=bbb&androidId=222
`
	got := selectAuthData(configText)
	if got != "Email=first%40gmail.com&Token=aaa&androidId=111" {
		t.Fatalf("回退到的凭据不对: %q", got)
	}
}

// The selected address may be stored percent-encoded in the config.
func TestSelectAuthDataMatchesEncodedEmail(t *testing.T) {
	configText := `account:
    credentials:
        - Email=first%40gmail.com&Token=aaa
        - Email=second%40gmail.com&Token=bbb
    selected: second%40gmail.com
`
	got := selectAuthData(configText)
	if got != "Email=second%40gmail.com&Token=bbb" {
		t.Fatalf("编码后的邮箱没有匹配上: %q", got)
	}
}

// An empty config yields no credential instead of a broken one.
func TestSelectAuthDataEmpty(t *testing.T) {
	if got := selectAuthData(""); got != "" {
		t.Fatalf("空配置应返回空串, got %q", got)
	}
	if got := selectAuthData("account:\n    credentials:\n    selected: x@y.z\n"); got != "" {
		t.Fatalf("没有凭据行时应返回空串, got %q", got)
	}
}

// urlEscape / urlUnescape must round-trip an email address.
func TestURLEscapeRoundTrip(t *testing.T) {
	raw := "user@example.com"
	if got := urlUnescape(urlEscape(raw)); got != raw {
		t.Fatalf("round-trip 失败: %q -> %q", raw, got)
	}
	if urlEscape(raw) != "user%40example.com" {
		t.Fatalf("转义结果不对: %q", urlEscape(raw))
	}
}

// TestProgressHookReportsRequestedItems pins the contract between the Go
// side and gpmc_sync.py: progress events must be tagged "hook" (items = the
// number actually requested from Google this sync) or "poll" (cache row
// count, usable only as activity). The Go side derives a rate from hook
// samples alone, so an untagged event would make the rate untrustworthy.
func TestProgressHookReportsRequestedItems(t *testing.T) {
	src, err := os.ReadFile("../scripts/gpmc_sync.py")
	if err != nil {
		t.Skip("gpmc_sync.py not present")
	}
	if !bytes.Contains(src, []byte("def _install_progress_hook")) {
		t.Fatal("progress hook missing from gpmc_sync.py")
	}
	for _, tag := range []string{`"source": "hook"`, `"source": "poll"`} {
		if !bytes.Contains(src, []byte(tag)) {
			t.Fatalf("progress events must be tagged %s", tag)
		}
	}
}
