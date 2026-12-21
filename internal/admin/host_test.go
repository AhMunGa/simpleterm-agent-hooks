package admin

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The admin commands for the app (README.md, "Admin commands"), each in a home folder of its own.

const (
	secret = "5ec7e75ec7e75ec7e75ec7e75ec7e75ec7e75ec7e75ec7e75ec7e75ec7e75ec7"
	enc    = "e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0e9c0"
	mac    = "3ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac03ac0"
	idA    = "aaaaaaaabbbbbbbbccccccccdddddddd"
	idT    = "aaaaaaaa111111112222222233333333"
)

func adminHome(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("USERPROFILE", d)
	return filepath.Join(d, ".simpleterm")
}

func linkConf(id, extra string) string {
	return "v=1\nrelay=https://relay.example/relay\nlink=" + id + "\nsecret=" + secret + "\nenc=" + enc + "\nmac=" + mac +
		"\nlabel=build-box\ndevice=Pixel of Kim\n" + extra
}

func in(v any) io.Reader {
	b, _ := json.Marshal(v)
	return strings.NewReader(string(b))
}

// answer is a reply as the app reads it.
func answer(t *testing.T, r Reply) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.JSON()), &m); err != nil {
		t.Fatal(err)
	}
	if m["v"] != 1.0 || m["ok"] != r.OK() {
		t.Errorf("frame: %v", m)
	}
	return m
}

func noSecret(t *testing.T, what, s string) {
	t.Helper()
	for _, k := range []string{secret, enc, mac, "build-box", "Pixel of Kim", "secret"} {
		if strings.Contains(s, k) {
			t.Errorf("%s holds %q: %s", what, k, s)
		}
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip("no symbolic links here:", err)
	}
}

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestVersionCaps(t *testing.T) {
	var v struct {
		V       int      `json:"v"`
		Version string   `json:"version"`
		Caps    []string `json:"caps"`
	}
	if err := json.Unmarshal([]byte(VersionJSON()), &v); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"admin-v1", "state", "link", "conf", "alerts", "reinstall", "setup"} {
		if !slices.Contains(v.Caps, c) {
			t.Errorf("caps %v lack %s", v.Caps, c)
		}
	}
	if v.V != 1 || v.Version == "" {
		t.Errorf("%+v", v)
	}
}

func TestSetup(t *testing.T) {
	d := adminHome(t)
	r := Setup()
	m := answer(t, r)
	made, _ := m["created"].(map[string]any)
	if !r.OK() || made["dir"] != true || made["group"] != true || made["alerts"] != true {
		t.Fatalf("%v", m)
	}
	g, _ := os.ReadFile(filepath.Join(d, "group"))
	if len(g) != 33 || strings.TrimSpace(string(g)) != m["group"] {
		t.Errorf("group %q, answer %v", g, m["group"])
	}
	if a, _ := os.ReadFile(filepath.Join(d, "session-alerts")); string(a) != "v=1\n" {
		t.Errorf("session-alerts %q", a)
	}
	if !sys.Windows && (perm(t, d) != 0o700 || perm(t, filepath.Join(d, "group")) != 0o600 || perm(t, filepath.Join(d, "session-alerts")) != 0o600) {
		t.Errorf("modes %o %o %o", perm(t, d), perm(t, filepath.Join(d, "group")), perm(t, filepath.Join(d, "session-alerts")))
	}
	// Again: nothing new, the same group; a file the user changed stays.
	_ = os.WriteFile(filepath.Join(d, "session-alerts"), []byte("v=1\nagent\tcodex\tv=1\n"), 0o600)
	m2 := answer(t, Setup())
	if made, _ := m2["created"].(map[string]any); made["dir"] != false || made["group"] != false || made["alerts"] != false || m2["group"] != m["group"] {
		t.Errorf("again: %v", m2)
	}
	if a, _ := os.ReadFile(filepath.Join(d, "session-alerts")); string(a) != "v=1\nagent\tcodex\tv=1\n" {
		t.Errorf("session-alerts changed: %q", a)
	}
	// A group file that holds no group id is replaced.
	_ = os.WriteFile(filepath.Join(d, "group"), []byte("not a group\n"), 0o600)
	m3 := answer(t, Setup())
	if made, _ := m3["created"].(map[string]any); made["group"] != true || m3["group"] == m["group"] || len(m3["group"].(string)) != 32 {
		t.Errorf("an invalid group: %v", m3)
	}
	if !sys.Windows {
		_ = os.Chmod(d, 0o755)
		Setup()
		if perm(t, d) != 0o700 {
			t.Errorf("an open folder: %o", perm(t, d))
		}
	}
}

func TestLinkPut(t *testing.T) {
	d := adminHome(t)
	conf := linkConf(idA, "fmt=2\n")
	r := LinkPut(in(map[string]any{"v": 1, "linkId": idA, "conf": conf}))
	if !r.OK() {
		t.Fatalf("%s", r.JSON())
	}
	noSecret(t, "the answer", r.JSON())
	p := filepath.Join(d, "links", idA+".conf")
	if b, _ := os.ReadFile(p); string(b) != conf {
		t.Errorf("%q", b)
	}
	if !sys.Windows && (perm(t, p) != 0o600 || perm(t, filepath.Join(d, "links")) != 0o700 || perm(t, d) != 0o700) {
		t.Errorf("modes %o %o %o", perm(t, p), perm(t, filepath.Join(d, "links")), perm(t, d))
	}
	for _, c := range []struct {
		name, id, conf, code, why string
	}{
		{"a path for an id", "../../.ssh/authorized_keys", conf, "invalid-linkId", ""},
		{"a path inside 32 characters", "../aaaabbbbccccdddd/../../aaaaaa", conf, "invalid-linkId", ""},
		{"capitals", strings.ToUpper(idA), conf, "invalid-linkId", ""},
		{"31 characters", idA[:31], conf, "invalid-linkId", ""},
		{"another link's file", idT, conf, "invalid-conf", "link"},
		{"CRLF", idA, strings.ReplaceAll(conf, "\n", "\r\n"), "invalid-conf", "encoding"},
		{"no final LF", idA, strings.TrimSuffix(conf, "\n"), "invalid-conf", "final-lf"},
		{"too large", idA, conf + strings.Repeat("x=y\n", 1100), "invalid-conf", "too-large"},
		{"a secret of another form", idA, strings.Replace(conf, secret, "nope", 1), "invalid-conf", "fields"},
		{"plain http to another host", idA, strings.Replace(conf, "https://relay.example", "http://relay.example", 1), "invalid-conf", "relay"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := answer(t, LinkPut(in(map[string]any{"linkId": c.id, "conf": c.conf})))
			if m["error"] != c.code || (c.why != "" && m["why"] != c.why) {
				t.Errorf("%v", m)
			}
		})
	}
	es, _ := os.ReadDir(filepath.Join(d, "links"))
	if len(es) != 1 {
		t.Errorf("files in links: %d", len(es))
	}
	for _, s := range []string{"", "x", "[1]", "{\"v\":2}", "{\"linkId\":5}"} {
		if m := answer(t, LinkPut(strings.NewReader(s))); m["error"] != map[string]string{"": "bad-json", "x": "bad-json", "[1]": "bad-json",
			"{\"v\":2}": "bad-request", "{\"linkId\":5}": "bad-request"}[s] {
			t.Errorf("%q: %v", s, m)
		}
	}
	t.Run("a symbolic link where the file goes", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "elsewhere")
		_ = os.WriteFile(other, []byte("mine\n"), 0o644)
		symlinkOrSkip(t, other, filepath.Join(d, "links", idT+".conf"))
		m := answer(t, LinkPut(in(map[string]any{"linkId": idT, "conf": linkConf(idT, "kind=tunnel\nfmt=2\n")})))
		if m["error"] != "symlink" {
			t.Errorf("%v", m)
		}
		if b, _ := os.ReadFile(other); string(b) != "mine\n" {
			t.Errorf("the link's target was written: %q", b)
		}
	})
	t.Run("a symbolic link for the links folder", func(t *testing.T) {
		d := adminHome(t)
		_ = os.MkdirAll(d, 0o700)
		symlinkOrSkip(t, t.TempDir(), filepath.Join(d, "links"))
		if m := answer(t, LinkPut(in(map[string]any{"linkId": idA, "conf": conf}))); m["error"] != "symlink" {
			t.Errorf("%v", m)
		}
	})
}

func TestLinkSetRm(t *testing.T) {
	d := adminHome(t)
	ld := filepath.Join(d, "links")
	_ = os.MkdirAll(ld, 0o700)
	p := filepath.Join(ld, idA+".conf")
	_ = os.WriteFile(p, []byte(linkConf(idA, "fmt=2\n")), 0o644)
	_ = os.Chmod(p, 0o644)
	check := func(req map[string]any, code string, changed any, file string) {
		t.Helper()
		m := answer(t, LinkSet(in(req)))
		if m["error"] != nil && m["error"] != code || code != "" && m["error"] != code || code == "" && m["changed"] != changed {
			t.Errorf("%v: %v", req, m)
		}
		if b, _ := os.ReadFile(p); file != "" && string(b) != file {
			t.Errorf("%v: %q", req, b)
		}
	}
	check(map[string]any{"linkId": idA, "tunnelRouting": true}, "", true, linkConf(idA, "fmt=2\ntunnel_routing=1\n"))
	check(map[string]any{"linkId": idA, "fmt": 2}, "", true, linkConf(idA, "tunnel_routing=1\nfmt=2\n"))
	check(map[string]any{"linkId": idA, "fmt": 2, "tunnelRouting": true}, "", false, linkConf(idA, "tunnel_routing=1\nfmt=2\n"))
	check(map[string]any{"linkId": idA, "fmt": 1, "tunnelRouting": false}, "", true, linkConf(idA, ""))
	check(map[string]any{"linkId": idA, "fmt": 1}, "", false, linkConf(idA, ""))
	if !sys.Windows && perm(t, p) != 0o600 {
		t.Errorf("a link file open to others stays so: %o", perm(t, p))
	}
	check(map[string]any{"linkId": idT, "fmt": 2}, "absent", nil, "")
	check(map[string]any{"linkId": idA}, "bad-request", nil, "")
	check(map[string]any{"linkId": idA, "fmt": 3}, "bad-request", nil, "")
	check(map[string]any{"linkId": "../" + idA[3:], "fmt": 2}, "invalid-linkId", nil, "")
	_ = os.WriteFile(filepath.Join(ld, idT+".conf"), []byte(linkConf(idA, "")), 0o600)
	check(map[string]any{"linkId": idT, "fmt": 2}, "not-a-link", nil, "")

	// rm: every id is checked first; a symbolic link goes, not what it names.
	other := filepath.Join(t.TempDir(), "kept")
	_ = os.WriteFile(other, []byte("kept\n"), 0o600)
	idS := "aaaaaaaa999999999999999999999999"
	linked := os.Symlink(other, filepath.Join(ld, idS+".conf")) == nil
	if m := answer(t, LinkRm(in(map[string]any{"linkIds": []string{idA, "../x"}}))); m["error"] != "invalid-linkId" || !sys.IsFile(p) {
		t.Errorf("an invalid id: %v", m)
	}
	dirID := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	_ = os.Mkdir(filepath.Join(ld, dirID+".conf"), 0o700)
	if m := answer(t, LinkRm(in(map[string]any{"linkIds": []string{idA, dirID}}))); m["error"] != "not-a-file" || !sys.IsFile(p) {
		t.Errorf("a folder among the ids: %v, the first file there %v", m, sys.IsFile(p))
	}
	_ = os.Remove(filepath.Join(ld, dirID+".conf"))
	ids := []string{idA, idT, "ffffffffffffffffffffffffffffffff"}
	if linked {
		ids = append(ids, idS)
	}
	m := answer(t, LinkRm(in(map[string]any{"linkIds": ids})))
	if rm, _ := m["removed"].([]any); len(rm) != len(ids)-1 || len(m["absent"].([]any)) != 1 || sys.IsFile(p) {
		t.Errorf("%v", m)
	}
	if b, _ := os.ReadFile(other); string(b) != "kept\n" {
		t.Errorf("the target of a link was touched: %q", b)
	}
	if m := answer(t, LinkRm(in(map[string]any{"linkId": idA}))); m["ok"] != true || len(m["absent"].([]any)) != 1 {
		t.Errorf("again: %v", m)
	}
}

func TestConfSet(t *testing.T) {
	d := adminHome(t)
	data := []byte("claude_wait=60\r\n# \xc7\xd1\xb1\xdb \xbc\xb3\xc1\xa4\r\ncodex_wait=30")
	req := func(b []byte, expect string) io.Reader {
		return in(map[string]any{"v": 1, "data": base64.StdEncoding.EncodeToString(b), "expect": expect})
	}
	if m := answer(t, ConfSet(req(data, ""))); m["error"] != "not-set-up" {
		t.Fatalf("%v", m)
	}
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "agent-hook.conf")
	m := answer(t, ConfSet(req(data, "")))
	if m["ok"] != true || m["changed"] != true {
		t.Fatalf("%v", m)
	}
	if b, _ := os.ReadFile(p); string(b) != string(data) {
		t.Errorf("bytes %q", b)
	}
	if s, _ := m["settings"].(map[string]any); s["claude_wait"] != 60.0 || s["codex_wait"] != 30.0 {
		t.Errorf("settings %v", m["settings"])
	}
	if !sys.Windows && perm(t, p) != 0o600 {
		t.Errorf("mode %o", perm(t, p))
	}
	sum := m["file"].(map[string]any)["sha256"].(string)
	// Not the bytes the app edited: nothing written, the file as it is.
	m = answer(t, ConfSet(req([]byte("claude_wait=1\n"), "")))
	if m["error"] != "conflict" || m["file"].(map[string]any)["sha256"] != sum {
		t.Errorf("a stale edit: %v", m)
	}
	if b, _ := os.ReadFile(p); string(b) != string(data) {
		t.Errorf("written anyway: %q", b)
	}
	if !sys.Windows {
		_ = os.Chmod(p, 0o640)
	}
	if m = answer(t, ConfSet(req([]byte("claude_wait=1\n"), sum))); m["changed"] != true {
		t.Errorf("%v", m)
	}
	if !sys.Windows && perm(t, p) != 0o640 {
		t.Errorf("the mode was not kept: %o", perm(t, p))
	}
	for _, c := range []struct {
		name string
		body string
		code string
	}{
		{"no expect", "{\"data\":\"\"}", "bad-request"},
		{"no data", "{\"expect\":\"\"}", "bad-request"},
		{"not base64", "{\"data\":\"!!\",\"expect\":\"\"}", "bad-request"},
		{"too large", "{\"data\":\"" + base64.StdEncoding.EncodeToString(make([]byte, 65537)) + "\",\"expect\":\"\"}", "too-large"},
	} {
		if m := answer(t, ConfSet(strings.NewReader(c.body))); m["error"] != c.code {
			t.Errorf("%s: %v", c.name, m)
		}
	}
	t.Run("a symbolic link stays one", func(t *testing.T) {
		dot := filepath.Join(t.TempDir(), "dotfiles", "agent-hook.conf")
		_ = os.MkdirAll(filepath.Dir(dot), 0o700)
		_ = os.WriteFile(dot, []byte("claude_wait=5\n"), 0o644)
		_ = os.Chmod(dot, 0o644)
		_ = os.Remove(p)
		symlinkOrSkip(t, dot, p)
		f, _ := readFile(p, maxConf)
		if !f.Symlink || f.SHA256 == "" {
			t.Fatalf("%+v", f)
		}
		m := answer(t, ConfSet(req(data, f.SHA256)))
		if m["changed"] != true {
			t.Fatalf("%v", m)
		}
		if st, _ := os.Lstat(p); st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link became a file")
		}
		if b, _ := os.ReadFile(dot); string(b) != string(data) {
			t.Errorf("target %q", b)
		}
		if !sys.Windows && perm(t, dot) != 0o644 {
			t.Errorf("target mode %o", perm(t, dot))
		}
		_ = os.Remove(dot)
		if m := answer(t, ConfSet(req(data, ""))); m["error"] != "dangling" {
			t.Errorf("dangling: %v", m)
		}
	})
	t.Run("a folder", func(t *testing.T) {
		_ = os.Remove(p)
		_ = os.Mkdir(p, 0o700)
		if m := answer(t, ConfSet(req(data, ""))); m["error"] != "not-a-file" {
			t.Errorf("%v", m)
		}
	})
}

func TestReinstallSet(t *testing.T) {
	d := adminHome(t)
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "reinstall")
	marks := []byte("v=1\nagent=claude-code\nagent=foo\n")
	m := answer(t, ReinstallSet(in(map[string]any{"data": base64.StdEncoding.EncodeToString(marks), "expect": ""})))
	if m["changed"] != true {
		t.Fatalf("%v", m)
	}
	if b, _ := os.ReadFile(p); string(b) != string(marks) {
		t.Errorf("%q", b)
	}
	sum := m["file"].(map[string]any)["sha256"].(string)
	if m = answer(t, ReinstallSet(in(map[string]any{"data": "", "expect": sum}))); m["changed"] != true || sys.IsFile(p) {
		t.Errorf("no agent left: %v", m)
	}
	if m = answer(t, ReinstallSet(in(map[string]any{"data": "", "expect": ""}))); m["changed"] != false {
		t.Errorf("nothing to delete: %v", m)
	}
}

func TestAlertsSet(t *testing.T) {
	d := adminHome(t)
	set := map[string]any{"agent": "claude-code", "sid": "s1", "marker": "tab 3", "level": "none", "at": 1793232000}
	if m := answer(t, AlertsSet(in(map[string]any{"set": set}))); m["error"] != "not-set-up" {
		t.Fatalf("%v", m)
	}
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "session-alerts")
	m := answer(t, AlertsSet(in(map[string]any{"agents": []string{"codex"}, "set": set})))
	want := "v=1\nagent\tcodex\tv=1\nagent\tclaude-code\tv=1\nclaude-code\ts1\ttab 3\tnone\t1793232000\n"
	if b, _ := os.ReadFile(p); m["changed"] != true || string(b) != want {
		t.Errorf("%v %q", m, b)
	}
	data, _ := base64.StdEncoding.DecodeString(m["file"].(map[string]any)["data"].(string))
	if string(data) != want {
		t.Errorf("the answer's file: %q", data)
	}
	if m = answer(t, AlertsSet(in(map[string]any{"set": set}))); m["changed"] != false {
		t.Errorf("the same level: %v", m)
	}
	// Without at: the server's clock.
	delete(set, "at")
	set["level"] = "all"
	if m = answer(t, AlertsSet(in(map[string]any{"set": set}))); m["changed"] != true {
		t.Errorf("%v", m)
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "1793232000") || !strings.Contains(string(b), "claude-code\ts1\ttab 3\tall\t") {
		t.Errorf("%q", b)
	}
	if !sys.Windows {
		_ = os.Chmod(p, 0o644)
		answer(t, AlertsSet(in(map[string]any{"agents": []string{"opencode"}})))
		if perm(t, p) != 0o600 {
			t.Errorf("mode %o", perm(t, p))
		}
	}
	for _, c := range []struct {
		name string
		req  map[string]any
		code string
	}{
		{"nothing asked", map[string]any{}, "bad-request"},
		{"an agent of another form", map[string]any{"agents": []string{"Claude Code"}}, "invalid-agent"},
		{"the word agent", map[string]any{"set": map[string]any{"agent": "agent", "sid": "s", "marker": "-", "level": "all"}}, "invalid-agent"},
		{"a marker with a line end", map[string]any{"set": map[string]any{"agent": "codex", "sid": "s", "marker": "tab\n3", "level": "all"}}, "invalid-marker"},
		{"no sid, no marker", map[string]any{"set": map[string]any{"agent": "codex", "sid": "-", "marker": "-", "level": "all"}}, "invalid-sid"},
		{"a level of another name", map[string]any{"set": map[string]any{"agent": "codex", "sid": "s", "marker": "-", "level": "loud"}}, "invalid-level"},
		{"a time of another form", map[string]any{"set": map[string]any{"agent": "codex", "sid": "s", "marker": "-", "level": "all", "at": -1}}, "bad-request"},
	} {
		if m := answer(t, AlertsSet(in(c.req))); m["error"] != c.code {
			t.Errorf("%s: %v", c.name, m)
		}
	}
	_ = os.WriteFile(p, []byte("v=2\nfuture\n"), 0o600)
	if m := answer(t, AlertsSet(in(map[string]any{"agents": []string{"codex"}}))); m["error"] != "later-format" {
		t.Errorf("%v", m)
	}
	if b, _ := os.ReadFile(p); string(b) != "v=2\nfuture\n" {
		t.Errorf("a later format was written: %q", b)
	}
	t.Run("a symbolic link stays one", func(t *testing.T) {
		dot := filepath.Join(t.TempDir(), "session-alerts")
		_ = os.WriteFile(dot, []byte("v=1\n"), 0o600)
		_ = os.Remove(p)
		symlinkOrSkip(t, dot, p)
		if m := answer(t, AlertsSet(in(map[string]any{"agents": []string{"codex"}}))); m["changed"] != true {
			t.Fatalf("%v", m)
		}
		if st, _ := os.Lstat(p); st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link became a file")
		}
		if b, _ := os.ReadFile(dot); string(b) != "v=1\nagent\tcodex\tv=1\n" {
			t.Errorf("target %q", b)
		}
	})
}

// state: what the app reads at connect, never a secret, a label or a device name.
func TestStateNoSecrets(t *testing.T) {
	d := adminHome(t)
	if r := Setup(); !r.OK() {
		t.Fatal(r.JSON())
	}
	for id, extra := range map[string]string{idA: "fmt=2\ntunnel_routing=1\n", idT: "kind=tunnel\nfmt=2\n"} {
		c := linkConf(id, extra)
		if id == idT {
			c = strings.Replace(c, "https://relay.example/relay", "http://127.0.0.1:41234", 1)
		}
		if r := LinkPut(in(map[string]any{"linkId": id, "conf": c})); !r.OK() {
			t.Fatal(r.JSON())
		}
	}
	idR := "cccccccc999999999999999999999999"
	_ = LinkPut(in(map[string]any{"linkId": idR, "conf": linkConf(idR, "")}))
	_ = os.MkdirAll(filepath.Join(d, "run"), 0o700)
	_ = os.WriteFile(filepath.Join(d, "run", idR+".revoked"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(d, "links", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.conf"), []byte("v=1\nsecret="+secret+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(d, "agent-hook.conf"), []byte("claude_wait=9\n"), 0o600)
	s := HostState()
	out := usageJSON(s)
	noSecret(t, "state", out)
	if !s.OK || !s.Dir || s.Group.State != "ok" || len(s.Group.ID) != 32 || !s.Conf.Exists || s.Settings["claude_wait"] != int64(9) ||
		!s.Alerts.Exists || s.Reinstall.Exists || !slices.Contains(s.Caps, "state") {
		t.Errorf("%s", out)
	}
	got := map[string]string{}
	for _, l := range s.Links {
		got[l.ID] = l.State + " " + l.Kind + " " + l.Why
		if l.ID == idA && (l.Fmt != 2 || !l.TunnelRouting || l.Relay != "https://relay.example/relay" || (!sys.Windows && !l.Private)) {
			t.Errorf("%+v", l)
		}
	}
	want := map[string]string{idA: "ok relay ", idT: "ok tunnel ", idR: "revoked relay ", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": "invalid  fields"}
	if len(got) != len(want) {
		t.Errorf("links %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("link %s: %q, want %q", k[:8], got[k], v)
		}
	}
}

func usageJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
