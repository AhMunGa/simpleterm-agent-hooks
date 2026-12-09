package usage

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// No test here reads a real login: HOME and the agents' folders are the test's, and the
// keychain tool is a stand-in.

func put(t *testing.T, f, s string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
	return f
}

func ids(r Report) string {
	var out []string
	for _, w := range r.Windows {
		out = append(out, fmt.Sprintf("%s=%s/%d", w.ID, w.Pct, w.Min))
	}
	return strings.Join(out, " ")
}

func TestClaudeLogin(t *testing.T) {
	h := home(t)
	t.Setenv("USER", "tester")
	now := time.Unix(2000, 0)
	a := DefaultAccount("claude")
	item := func(tok string, exp int64) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"%s","expiresAt":%d}}`, tok, exp*1000)
	}
	old := securityTool
	t.Cleanup(func() { securityTool = old })
	securityTool = filepath.Join(h, "none")
	file := filepath.Join(a.Dir, ".credentials.json")
	check := func(name, token, fail string) {
		t.Helper()
		if l, f := a.login(now); l.token != token || f != fail {
			t.Errorf("%s: token %q, %q; want %q, %q", name, l.token, f, token, fail)
		}
	}
	check("nothing", "", NoLogin)
	put(t, file, item("file", 1000), 0o600)
	check("an expired file", "", Expired)
	put(t, file, item("file", 3000), 0o600)
	check("a file", "file", "")
	if runtime.GOOS != "darwin" {
		return
	}
	tool := func(s string) { securityTool = put(t, filepath.Join(h, "security"), "#!/bin/sh\n"+s+"\n", 0o700) }
	tool("echo '" + item("chain", 3000) + "'")
	check("the keychain comes first", "chain", "")
	tool("echo " + hex.EncodeToString([]byte(item("hex", 3000))))
	check("a value in hex", "hex", "")
	tool("exit 36")
	check("a locked keychain and a valid file", "file", "")
	put(t, file, item("file", 1000), 0o600)
	check("a locked keychain and an expired file", "", Locked)
	args := filepath.Join(h, "args")
	tool(`echo "$@" >>'` + args + `'; exit 44`)
	check("no item", "", Expired)
	b, _ := os.ReadFile(args)
	if want := "find-generic-password -a tester -s Claude Code-credentials -w\nfind-generic-password -s Claude Code-credentials -w\n"; string(b) != want {
		t.Errorf("asked %q", b)
	}
	// Another folder has an item of its own, never the default one's.
	_ = os.Remove(args)
	a = Account{Agent: "claude", Dir: filepath.Join(h, "other"), Var: "CLAUDE_CONFIG_DIR"}
	check("another folder", "", NoLogin)
	if b, _ := os.ReadFile(args); strings.Contains(string(b), "credentials -w") || !strings.Contains(string(b), "Claude Code-credentials-") {
		t.Errorf("another folder asked %q", b)
	}
}

func TestVendorAnswers(t *testing.T) {
	h := home(t)
	soon := time.Now().Add(time.Hour)
	iso, unix := soon.UTC().Format(time.RFC3339), soon.Unix()
	put(t, filepath.Join(h, ".grok", "auth.json"), `{"https://evil.example":{"key":"no","expires_at":"2099-01-01T00:00:00Z"},"https://auth.x.ai::id":{"key":"grok-key","expires_at":"2099-01-01T00:00:00Z"}}`, 0o600)
	var body string
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		asked = append(asked, q.URL.String()+" "+q.Header.Get("Authorization"))
		if q.URL.RawQuery != "" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	was := sys.Testing
	t.Cleanup(func() { sys.Testing = was })
	sys.Testing = true
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_VENDOR_URL", srv.URL+"/b?format=credits")
	body = fmt.Sprintf(`{"config":{"monthlyLimit":{"val":"200"},"used":{"val":50},"billingPeriodEnd":"%s"}}`, iso)
	ans := AskVendor(DefaultAccount("grok"), "")
	if ans.Fail != "" || ids(ans.Report) != "grok.monthly=25/43200" || ans.Windows[0].Reset != unix {
		t.Errorf("grok: %+v", ans)
	}
	if strings.Join(asked, "|") != "/b?format=credits Bearer grok-key|/b Bearer grok-key" {
		t.Errorf("asked %v", asked)
	}
	decode := func(s string) map[string]any {
		body = s
		d, ans := fetch(t.Context(), srv.URL+"/x", "t", login{})
		if ans.Fail != "" {
			t.Fatal(ans.Fail)
		}
		return d
	}
	c := claudeWindows(decode(fmt.Sprintf(`{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":33.3,"resets_at":"%s"},
		"limits":[{"kind":"weekly_scoped","percent":4,"resets_at":"%s","scope":{"model":{"display_name":"Fable 5"}}},{"kind":"session","percent":99}]}`, iso, iso)), 1)
	if ids(c) != "five_hour=0/300 seven_day=33.3/10080 seven_day.Fable-5=4/10080" {
		t.Errorf("claude: %s", ids(c))
	}
	x := codexWindows(decode(fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18060,"reset_at":%d},"secondary_window":null},
		"additional_rate_limits":[{"metered_feature":"gpt-x","rate_limit":{"primary_window":{"used_percent":200,"limit_window_seconds":60,"reset_at":1}}}]}`, unix)), 1)
	if ids(x) != "codex.primary=1/300" || x.Plan != "pro" {
		t.Errorf("codex: %s %s", ids(x), x.Plan)
	}
}

func TestRetrySeconds(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]int64{"": 300, "60": 60, "0": 0, "9999999": 86400, "-5": 0, "soon!": 300,
		"Wed, 09 Dec 2026 12:10:00 GMT": 600, "Wed, 09 Dec 2026 11:00:00 GMT": 300} {
		if got := retrySeconds(v, now); got != want {
			t.Errorf("%q: %d, want %d", v, got, want)
		}
	}
}
