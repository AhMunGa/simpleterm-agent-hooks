package admin

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	if !r.OK() || len(m) != 3 || len(made) != 2 || made["dir"] != true || made["alerts"] != true {
		t.Fatalf("%v", m)
	}
	if a, _ := os.ReadFile(filepath.Join(d, "session-alerts")); string(a) != "v=1\n" {
		t.Errorf("session-alerts %q", a)
	}
	if !sys.Windows && (perm(t, d) != 0o700 || perm(t, filepath.Join(d, "session-alerts")) != 0o600) {
		t.Errorf("modes %o %o", perm(t, d), perm(t, filepath.Join(d, "session-alerts")))
	}
	// Nothing else: session-alerts, and run for the writers' lock.
	var names []string
	es, _ := os.ReadDir(d)
	for _, e := range es {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "run session-alerts" {
		t.Errorf("made %v", names)
	}
	// Again: nothing new; a file the user changed stays.
	_ = os.WriteFile(filepath.Join(d, "session-alerts"), []byte("v=1\nagent\tcodex\tv=1\n"), 0o600)
	m2 := answer(t, Setup())
	if made, _ := m2["created"].(map[string]any); made["dir"] != false || made["alerts"] != false {
		t.Errorf("again: %v", m2)
	}
	if a, _ := os.ReadFile(filepath.Join(d, "session-alerts")); string(a) != "v=1\nagent\tcodex\tv=1\n" {
		t.Errorf("session-alerts changed: %q", a)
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
	conf := linkConf(idA, "")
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
		m := answer(t, LinkPut(in(map[string]any{"linkId": idT, "conf": linkConf(idT, "kind=tunnel\n")})))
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
	// A fmt line of an earlier app is no line link set changes.
	_ = os.WriteFile(p, []byte(linkConf(idA, "tunnel_routing=1\nfmt=2\n")), 0o644)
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
	check(map[string]any{"linkId": idA, "tunnelRouting": true}, "", false, linkConf(idA, "fmt=2\ntunnel_routing=1\n"))
	check(map[string]any{"linkId": idA, "tunnelRouting": false}, "", true, linkConf(idA, "fmt=2\n"))
	check(map[string]any{"linkId": idA, "tunnelRouting": false}, "", false, linkConf(idA, "fmt=2\n"))
	if !sys.Windows && perm(t, p) != 0o600 {
		t.Errorf("a link file open to others stays so: %o", perm(t, p))
	}
	check(map[string]any{"linkId": idT, "tunnelRouting": true}, "absent", nil, "")
	check(map[string]any{"linkId": idA}, "bad-request", nil, "")
	// Every link is of one format: fmt is no field of link set.
	check(map[string]any{"linkId": idA, "fmt": 2}, "bad-request", nil, linkConf(idA, "fmt=2\n"))
	check(map[string]any{"linkId": "../" + idA[3:], "tunnelRouting": true}, "invalid-linkId", nil, "")
	_ = os.WriteFile(filepath.Join(ld, idT+".conf"), []byte(linkConf(idA, "")), 0o600)
	check(map[string]any{"linkId": idT, "tunnelRouting": true}, "not-a-link", nil, "")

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
	set := func(kv ...any) io.Reader {
		m := map[string]any{}
		for k := 0; k+1 < len(kv); k += 2 {
			m[kv[k].(string)] = kv[k+1]
		}
		return in(map[string]any{"v": 1, "set": m})
	}
	if m := answer(t, ConfSet(set("claude_wait", "90"))); m["error"] != "not-set-up" {
		t.Fatalf("%v", m)
	}
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "agent-hook.conf")
	read := func() string { b, _ := os.ReadFile(p); return string(b) }

	// A new file: mode 600, a line per key, in the order of the file's keys.
	m := answer(t, ConfSet(set("claude_wait", "90", "usage_ask", "off")))
	if m["ok"] != true || m["changed"] != true || read() != "usage_ask=off\nclaude_wait=90\n" {
		t.Fatalf("%v %q", m, read())
	}
	if s, _ := m["settings"].(map[string]any); s["claude_wait"] != 90.0 || s["usage_ask"] != false || s["codex_wait"] != 60.0 {
		t.Errorf("settings %v", m["settings"])
	}
	if v, _ := m["values"].(map[string]any); len(v) != 2 || v["claude_wait"] != "90" || v["usage_ask"] != "off" {
		t.Errorf("values %v", m["values"])
	}
	if f, _ := m["file"].(map[string]any); f["data"] != base64.StdEncoding.EncodeToString([]byte(read())) || f["sha256"] != nil {
		t.Errorf("file %v", f)
	}
	if !sys.Windows && perm(t, p) != 0o600 {
		t.Errorf("mode %o", perm(t, p))
	}
	if sys.IsFile(filepath.Join(d, "run", "write.lock")) {
		t.Error("the lock was left")
	}

	// Every other byte stays: a CP949 comment, CRLF, a key the program does not know, no final
	// line end; the mode too. "" and null are the default.
	data := "# \xc7\xd1\xb1\xdb \xbc\xb3\xc1\xa4\r\nclaude_wait = 60  # 1 min\r\nfoo=bar\r\nusage=0\r\ncodex_wait=30"
	_ = os.WriteFile(p, []byte(data), 0o640)
	_ = os.Chmod(p, 0o640)
	m = answer(t, ConfSet(set("claude_wait", "120", "codex_wait", "", "usage", nil)))
	want := "# \xc7\xd1\xb1\xdb \xbc\xb3\xc1\xa4\r\n# 1 min\r\nclaude_wait=120\nfoo=bar\r\n"
	if m["changed"] != true || read() != want {
		t.Errorf("%v\n got %q\nwant %q", m, read(), want)
	}
	if !sys.Windows && perm(t, p) != 0o640 {
		t.Errorf("the mode was not kept: %o", perm(t, p))
	}

	// Nothing to change: nothing written.
	before, _ := os.Stat(p)
	if m = answer(t, ConfSet(set("claude_wait", "120", "usage_ask", nil))); m["changed"] != false || m["file"] == nil {
		t.Errorf("%v", m)
	}
	if after, _ := os.Stat(p); !os.SameFile(before, after) {
		t.Error("a change of nothing replaced the file")
	}

	// Refused: the file as it was.
	for _, c := range []struct {
		name, body, code, key string
	}{
		{"no set", "{\"v\":1}", "bad-request", ""},
		{"an empty set", "{\"set\":{}}", "bad-request", ""},
		{"set of another form", "{\"set\":[\"claude_wait\"]}", "bad-request", ""},
		{"the bytes of the file", "{\"data\":\"\",\"expect\":\"\"}", "bad-request", ""},
		{"a key the file does not have", "{\"set\":{\"claude\":\"1\"}}", "invalid-key", "claude"},
		{"a key of another case", "{\"set\":{\"CLAUDE_WAIT\":\"1\"}}", "invalid-key", "CLAUDE_WAIT"},
		{"a number", "{\"set\":{\"claude_wait\":90}}", "invalid-value", "claude_wait"},
		{"leading zeros", "{\"set\":{\"claude_wait\":\"090\"}}", "invalid-value", "claude_wait"},
		{"above the range", "{\"set\":{\"claude_wait\":\"541\"}}", "invalid-value", "claude_wait"},
		{"a word of another case", "{\"set\":{\"usage_ask\":\"OFF\"}}", "invalid-value", "usage_ask"},
		{"a line end in a value", "{\"set\":{\"auto_update\":\"on\\nusage=0\"}}", "invalid-value", "auto_update"},
		{"all or nothing", "{\"set\":{\"claude_wait\":\"1\",\"agy_wait\":\"111\"}}", "invalid-value", "agy_wait"},
		{"poll_wait is no key since 0.19.0", "{\"set\":{\"poll_wait\":\"25\"}}", "invalid-key", "poll_wait"},
		{"a number for a key the file does not have", "{\"set\":{\"nope\":5}}", "invalid-key", "nope"},
		{"two values of another form: the first by name", "{\"set\":{\"usage_ask\":true,\"claude_wait\":1}}", "invalid-value", "claude_wait"},
		{"auto_update back to not asked", "{\"set\":{\"auto_update\":null}}", "invalid-value", "auto_update"},
	} {
		m := answer(t, ConfSet(strings.NewReader(c.body)))
		if m["error"] != c.code || (c.key != "" && m["key"] != c.key) {
			t.Errorf("%s: %v", c.name, m)
		}
		if read() != want {
			t.Errorf("%s: written: %q", c.name, read())
		}
	}

	// A change that would move another key out of the window the hooks read: refused.
	edge := strings.Repeat("#", 4079) + "\nask_delay=5\n"
	_ = os.WriteFile(p, []byte(edge), 0o600)
	if m := answer(t, ConfSet(set("usage_ask", "off"))); m["error"] != "window" || m["key"] != "usage_ask" || read() != edge {
		t.Errorf("window: %v", m)
	}
	// All or nothing: usage=0 fits at the end, then claude_wait only at the start, which would push it out.
	edge = strings.Repeat("#", 4080) + "\n"
	_ = os.WriteFile(p, []byte(edge), 0o600)
	if m := answer(t, ConfSet(set("usage", "0", "claude_wait", "90"))); m["error"] != "window" || m["key"] != "claude_wait" || read() != edge {
		t.Errorf("a later key that does not fit: %v %q", m, read())
	}
	// What the window check lets through but the app's limit does not.
	big := strings.Repeat("#", maxConf-1) + "\n"
	_ = os.WriteFile(p, []byte(big), 0o600)
	if m := answer(t, ConfSet(set("usage_ask", "off"))); m["error"] != "too-large" || read() != big {
		t.Errorf("too large after the change: %v", m)
	}
	_ = os.WriteFile(p, []byte(big+"x"), 0o600)
	if m := answer(t, ConfSet(set("usage_ask", "off"))); m["error"] != "too-large" {
		t.Errorf("too large: %v", m)
	}

	// The writers' lock (a hook rewriting session-alerts, another set): busy after lockWait.
	_ = os.WriteFile(p, []byte(want), 0o600)
	lk := filepath.Join(d, "run", "write.lock")
	_ = os.MkdirAll(filepath.Dir(lk), 0o700)
	_ = os.WriteFile(lk, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	if m := answer(t, ConfSet(set("claude_wait", "1"))); m["error"] != "busy" || read() != want {
		t.Errorf("a held lock: %v", m)
	}
	_ = os.Remove(lk)

	t.Run("a symbolic link stays one", func(t *testing.T) {
		dot := filepath.Join(t.TempDir(), "dotfiles", "agent-hook.conf")
		_ = os.MkdirAll(filepath.Dir(dot), 0o700)
		_ = os.WriteFile(dot, []byte("claude_wait=5\r\n"), 0o644)
		_ = os.Chmod(dot, 0o644)
		_ = os.Remove(p)
		symlinkOrSkip(t, dot, p)
		m := answer(t, ConfSet(set("claude_wait", "6")))
		if m["changed"] != true || !m["file"].(map[string]any)["symlink"].(bool) {
			t.Fatalf("%v", m)
		}
		if st, _ := os.Lstat(p); st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link became a file")
		}
		if b, _ := os.ReadFile(dot); string(b) != "claude_wait=6\n" {
			t.Errorf("target %q", b)
		}
		if !sys.Windows && perm(t, dot) != 0o644 {
			t.Errorf("target mode %o", perm(t, dot))
		}
		_ = os.Remove(dot)
		if m := answer(t, ConfSet(set("claude_wait", "7"))); m["error"] != "dangling" {
			t.Errorf("dangling: %v", m)
		}
	})
	t.Run("a folder", func(t *testing.T) {
		_ = os.Remove(p)
		_ = os.Mkdir(p, 0o700)
		if m := answer(t, ConfSet(set("claude_wait", "7"))); m["error"] != "not-a-file" {
			t.Errorf("%v", m)
		}
	})
}

// conf set writes what the app wrote, byte for byte: the write vectors W1-W29 through the
// command, on a file (SimpleTerm if/hook-conf-vectors#write-vectors).
func TestConfSetVectors(t *testing.T) {
	b, err := os.ReadFile("../../tests/fixtures/conf/write-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			ID, File, Key, Op, Result, Want string
			Value                           *string
		}
	}
	if err := json.Unmarshal(b, &f); err != nil || len(f.Vectors) != 29 {
		t.Fatal(err, len(f.Vectors))
	}
	unq := func(s string) []byte {
		// The spec's notation (tests/fixtures/conf/write-vectors.json, "notation").
		var out []byte
		for i := 0; i < len(s); i++ {
			switch {
			case s[i] == '\\':
				i++
				switch s[i] {
				case 'n':
					out = append(out, '\n')
				case 'r':
					out = append(out, '\r')
				case 't':
					out = append(out, '\t')
				case 'x':
					n, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
					out = append(out, byte(n))
					i += 2
				default:
					out = append(out, s[i])
				}
			case s[i] == '{':
				end := strings.IndexByte(s[i:], '}') + i
				ch, count, _ := strings.Cut(s[i+1:end], "×")
				n, _ := strconv.Atoi(count)
				out = append(out, strings.Repeat(ch, n)...)
				i = end
			default:
				out = append(out, s[i])
			}
		}
		return out
	}
	d := adminHome(t)
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "agent-hook.conf")
	for _, v := range f.Vectors {
		file := unq(v.File)
		if err := os.WriteFile(p, file, 0o600); err != nil {
			t.Fatal(err)
		}
		var val any = v.Value
		if v.Op != "set" {
			val = nil // remove and reset: conf set's null
		}
		m := answer(t, ConfSet(in(map[string]any{"set": map[string]any{v.Key: val}})))
		got, _ := os.ReadFile(p)
		switch v.Result {
		case "refused":
			if m["error"] != "window" || string(got) != string(file) {
				t.Errorf("%s: %v %q", v.ID, m, got)
			}
		case "unchanged":
			if m["changed"] != false || string(got) != string(file) {
				t.Errorf("%s: %v %q", v.ID, m, got)
			}
		default:
			if m["changed"] != true || string(got) != string(unq(v.Want)) {
				t.Errorf("%s: %v\n got %q\nwant %q", v.ID, m, got, unq(v.Want))
			}
		}
	}
}

// reinstall set edits the mark as the app did (SimpleTerm if/link-files#reinstall-mark): the spec's
// read and write tables through the command, on a file, and state reads the same agents.
func TestReinstallSet(t *testing.T) {
	d := adminHome(t)
	set := func(req map[string]any) map[string]any {
		t.Helper()
		return answer(t, ReinstallSet(in(req)))
	}
	if m := set(map[string]any{"add": []string{"claude-code"}}); m["error"] != "not-set-up" || sys.IsDir(d) {
		t.Fatalf("%v", m)
	}
	_ = os.MkdirAll(d, 0o700)
	p := filepath.Join(d, "reinstall")
	const none = "<none>"
	read := func() string {
		b, err := os.ReadFile(p)
		if err != nil {
			return none
		}
		return string(b)
	}
	names := func(v any) string {
		var out []string
		as, _ := v.([]any)
		for _, a := range as {
			out = append(out, a.(string))
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		name, before string
		add, remove  []string
		changed      bool
		after, names string
	}{
		{"absent: Claude Code added", none, []string{"claude-code"}, nil, true, "v=1\nagent=claude-code\n", "claude-code"},
		{"the scan's order, a line it does not know kept", "v=1\nagent=opencode\nagent=foo\nnote=x\n", []string{"claude-code"}, nil, true,
			"v=1\nagent=claude-code\nagent=opencode\nagent=foo\nnote=x\n", "claude-code opencode"},
		{"no agent left: the file goes", "v=1\nagent=claude-code\n", nil, []string{"claude-code"}, true, none, ""},
		{"an agent it does not know stays", "v=1\nagent=claude-code\nagent=foo\n", nil, []string{"claude-code"}, true, "v=1\nagent=foo\n", ""},
		{"the agents stay the same: nothing written", "v=1\nagent=opencode\nagent=claude-code\n", []string{"opencode"}, []string{"codex"}, false,
			"v=1\nagent=opencode\nagent=claude-code\n", "claude-code opencode"},
		{"absent, one removed: nothing written", none, nil, []string{"codex"}, false, none, ""},
		{"no v line: no mark, replaced", "agent=claude-code\n", []string{"codex"}, nil, true, "v=1\nagent=codex\n", "codex"},
		{"an empty line, a line twice, no final line end", "v=1\n\nnote=x\nnote=x\nagent=codex", []string{"copilot-cli", "copilot-cli"}, nil, true,
			"v=1\nagent=codex\nagent=copilot-cli\nnote=x\n", "codex copilot-cli"},
		{"every agent", none, []string{"copilot-cli", "opencode", "grok-build", "antigravity", "codex", "claude-code"}, nil, true,
			"v=1\nagent=claude-code\nagent=codex\nagent=antigravity\nagent=grok-build\nagent=opencode\nagent=copilot-cli\n",
			"claude-code codex antigravity grok-build opencode copilot-cli"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_ = os.Remove(p)
			if c.before != none {
				_ = os.WriteFile(p, []byte(c.before), 0o600)
			}
			req := map[string]any{"v": 1}
			if c.add != nil {
				req["add"] = c.add
			}
			if c.remove != nil {
				req["remove"] = c.remove
			}
			m := set(req)
			if m["ok"] != true || m["changed"] != c.changed || read() != c.after || names(m["agents"]) != c.names {
				t.Errorf("%v\n got %q\nwant %q", m, read(), c.after)
			}
			f, _ := m["file"].(map[string]any)
			data, _ := base64.StdEncoding.DecodeString(f["data"].(string))
			if f["exists"] != (c.after != none) || (c.after != none && string(data) != c.after) {
				t.Errorf("the answer's file: %v", f)
			}
			if got := strings.Join(HostState().ReinstallAgents, " "); got != c.names {
				t.Errorf("state: %q", got)
			}
		})
	}
	if !sys.Windows {
		t.Run("a file keeps its mode, a new one is 600", func(t *testing.T) {
			_ = os.Remove(p)
			set(map[string]any{"add": []string{"codex"}})
			if perm(t, p) != 0o600 {
				t.Errorf("new: %o", perm(t, p))
			}
			_ = os.Chmod(p, 0o640)
			set(map[string]any{"add": []string{"opencode"}})
			if perm(t, p) != 0o640 {
				t.Errorf("kept: %o", perm(t, p))
			}
		})
	}

	// Refused: the file as it was.
	_ = os.WriteFile(p, []byte("v=1\nagent=codex\n"), 0o600)
	for _, c := range []struct {
		name, body, code, field string
	}{
		{"nothing asked", "{\"v\":1}", "bad-request", "add"},
		{"empty lists", "{\"add\":[],\"remove\":[]}", "bad-request", "add"},
		{"the bytes of the file", "{\"data\":\"\",\"expect\":\"\"}", "bad-request", "add"},
		{"an agent as a string", "{\"add\":\"codex\"}", "bad-request", ""},
		{"a later request", "{\"v\":2,\"add\":[\"codex\"]}", "bad-request", "v"},
		{"one agent both ways", "{\"add\":[\"codex\"],\"remove\":[\"codex\"]}", "bad-request", "remove"},
	} {
		if m := answer(t, ReinstallSet(strings.NewReader(c.body))); m["error"] != c.code || (c.field != "" && m["field"] != c.field) {
			t.Errorf("%s: %v", c.name, m)
		}
		if read() != "v=1\nagent=codex\n" {
			t.Errorf("%s: written: %q", c.name, read())
		}
	}
	for _, a := range []string{"", "foo", "Claude Code", "claude", "gemini-cli", "agent=codex"} {
		if m := set(map[string]any{"add": []string{"opencode"}, "remove": []string{a}}); m["error"] != "invalid-agent" || m["agent"] != a {
			t.Errorf("%q: %v", a, m)
		}
		if read() != "v=1\nagent=codex\n" {
			t.Errorf("%q: written: %q", a, read())
		}
	}
	// 4096 bytes are a mark; an edit that would make the file longer writes nothing.
	edge := "v=1\nagent=codex\n" + strings.Repeat("#", maxMarks-len("v=1\nagent=codex\n")-1) + "\n"
	_ = os.WriteFile(p, []byte(edge), 0o600)
	if m := set(map[string]any{"remove": []string{"opencode"}}); m["ok"] != true || m["changed"] != false || names(m["agents"]) != "codex" {
		t.Errorf("4096 bytes: %v", m)
	}
	// Without its final line end the same file, rewritten, would be 4097 bytes: no change, nothing refused.
	noLF := strings.TrimSuffix(edge, "\n") + "#"
	_ = os.WriteFile(p, []byte(noLF), 0o600)
	if m := set(map[string]any{"add": []string{"codex"}}); m["ok"] != true || m["changed"] != false || read() != noLF {
		t.Errorf("4096 bytes, no final line end: %v", m)
	}
	for _, c := range []struct{ name, file, code string }{
		{"a later format", "v=2\nagent=claude-code\n", "later-format"},
		{"a file over 4096 bytes", "v=1\nagent=codex\n" + strings.Repeat("#", maxMarks), "too-large"},
		{"a file that the edit would make over 4096 bytes", edge, "too-large"},
	} {
		_ = os.WriteFile(p, []byte(c.file), 0o600)
		if m := set(map[string]any{"add": []string{"opencode"}}); m["error"] != c.code || read() != c.file {
			t.Errorf("%s: %v", c.name, m)
		}
		if s := HostState(); (len(s.ReinstallAgents) != 0) != (c.file == edge) || !s.Reinstall.Exists {
			t.Errorf("%s: state %v", c.name, s.ReinstallAgents)
		}
	}

	// The writers' lock: busy after lockWait.
	_ = os.WriteFile(p, []byte("v=1\nagent=codex\n"), 0o600)
	lk := filepath.Join(d, "run", "write.lock")
	_ = os.MkdirAll(filepath.Dir(lk), 0o700)
	_ = os.WriteFile(lk, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	if m := set(map[string]any{"add": []string{"opencode"}}); m["error"] != "busy" || read() != "v=1\nagent=codex\n" {
		t.Errorf("a held lock: %v", m)
	}
	_ = os.Remove(lk)

	t.Run("a symbolic link stays one; with no agent left it goes itself", func(t *testing.T) {
		dot := filepath.Join(t.TempDir(), "dotfiles", "reinstall")
		_ = os.MkdirAll(filepath.Dir(dot), 0o700)
		_ = os.WriteFile(dot, []byte("v=1\nagent=codex\n"), 0o600)
		_ = os.Remove(p)
		symlinkOrSkip(t, dot, p)
		m := set(map[string]any{"add": []string{"claude-code"}})
		if m["changed"] != true || !m["file"].(map[string]any)["symlink"].(bool) {
			t.Fatalf("%v", m)
		}
		if st, _ := os.Lstat(p); st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link became a file")
		}
		if b, _ := os.ReadFile(dot); string(b) != "v=1\nagent=claude-code\nagent=codex\n" {
			t.Errorf("target %q", b)
		}
		if m := set(map[string]any{"remove": []string{"claude-code", "codex"}}); m["changed"] != true || m["file"].(map[string]any)["exists"] != false {
			t.Errorf("%v", m)
		}
		if _, err := os.Lstat(p); err == nil {
			t.Error("the link is left")
		}
		if b, _ := os.ReadFile(dot); string(b) != "v=1\nagent=claude-code\nagent=codex\n" {
			t.Errorf("the target was touched: %q", b)
		}
		_ = os.Remove(dot)
		symlinkOrSkip(t, dot, p)
		if m := set(map[string]any{"add": []string{"codex"}}); m["error"] != "dangling" {
			t.Errorf("dangling: %v", m)
		}
		_ = os.Remove(p)
	})
	t.Run("a folder", func(t *testing.T) {
		_ = os.Mkdir(p, 0o700)
		if m := set(map[string]any{"add": []string{"codex"}}); m["error"] != "not-a-file" {
			t.Errorf("%v", m)
		}
	})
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
		{"a default of another name", map[string]any{"default": "loud"}, "invalid-default"},
		{"a default that is empty", map[string]any{"default": ""}, "invalid-default"},
		{"a default of another form", map[string]any{"default": 1}, "invalid-default"},
		{"the word default as an agent", map[string]any{"agents": []string{"default"}}, "invalid-agent"},
	} {
		if m := answer(t, AlertsSet(in(c.req))); m["error"] != c.code {
			t.Errorf("%s: %v", c.name, m)
		}
	}
	t.Run("default", func(t *testing.T) {
		_ = os.WriteFile(p, []byte("v=1\nagent\tcodex\tv=1\n"), 0o600)
		if s := HostState(); s.AlertsDefault != nil || !strings.Contains(usageJSON(s), "\"alertsDefault\":null") {
			t.Errorf("no default line: %v", s.AlertsDefault)
		}
		m := answer(t, AlertsSet(strings.NewReader("{\"v\":1,\"default\":\"none\"}")))
		if b, _ := os.ReadFile(p); m["changed"] != true || m["default"] != "none" || string(b) != "v=1\ndefault\tnone\nagent\tcodex\tv=1\n" {
			t.Errorf("set: %v %q", m, b)
		}
		if s := HostState(); s.AlertsDefault == nil || *s.AlertsDefault != "none" {
			t.Errorf("state: %v", s.AlertsDefault)
		}
		// Without the key the default stays; with it, the same value writes nothing.
		m = answer(t, AlertsSet(in(map[string]any{"agents": []string{"opencode"}})))
		if b, _ := os.ReadFile(p); m["changed"] != true || m["default"] != "none" || !strings.HasPrefix(string(b), "v=1\ndefault\tnone\n") {
			t.Errorf("an agent beside it: %v %q", m, b)
		}
		if m = answer(t, AlertsSet(strings.NewReader("{\"default\":\"none\"}"))); m["changed"] != false {
			t.Errorf("the same default: %v", m)
		}
		m = answer(t, AlertsSet(strings.NewReader("{\"default\":null}")))
		if b, _ := os.ReadFile(p); m["changed"] != true || m["default"] != nil || strings.Contains(string(b), "default") {
			t.Errorf("null: %v %q", m, b)
		}
		if _, ok := m["default"]; !ok {
			t.Errorf("no default in the answer: %v", m)
		}
	})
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
	for id, extra := range map[string]string{idA: "tunnel_routing=1\n", idT: "kind=tunnel\n"} {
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
	_ = os.WriteFile(filepath.Join(d, "reinstall"), []byte("v=1\nagent=opencode\nagent=claude-code\nagent=foo\n"), 0o600)
	s := HostState()
	out := usageJSON(s)
	noSecret(t, "state", out)
	if !s.OK || !s.Dir || !s.Conf.Exists || s.Settings["claude_wait"] != int64(9) || len(s.Values) != 1 || s.Values["claude_wait"] != "9" ||
		!s.Alerts.Exists || !s.Reinstall.Exists || strings.Join(s.ReinstallAgents, " ") != "claude-code opencode" || !slices.Contains(s.Caps, "state") ||
		strings.Contains(out, `"group"`) || strings.Contains(out, "sha256") {
		t.Errorf("%s", out)
	}
	got := map[string]string{}
	for _, l := range s.Links {
		got[l.ID] = l.State + " " + l.Kind + " " + l.Why
		if l.ID == idA && (!l.TunnelRouting || l.Relay != "https://relay.example/relay" || (!sys.Windows && !l.Private)) {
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
