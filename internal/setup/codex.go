package setup

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Codex has no place for a file of ours. It gets a plugin, from a marketplace folder in
// ~/.simpleterm, by its own commands. It runs a plugin's hooks only as its user approved them, bound
// to every byte of the plugin (measured, 0.177.4 and 0.180.0): so ours has nothing in it that an
// update of the program changes. A group in ~/.codex/hooks.json would be bound to its place in that
// file, which any other tool's group moves.
//
// The approval is part of what the user turns on. Codex itself writes it, as its own screen has it
// do: it is given the hashes that it lists, for the hooks of this plugin alone and only when they are
// to the letter the ones built in here, and is asked again afterwards. Where that does not come
// through (an administrator's rules, an older Codex), nothing else is tried.

const (
	codexPlugin = "simpleterm"
	codexID     = codexPlugin + "@simpleterm"
	sep         = "\x00"
)

type codex struct{ plain }

func (c codex) dir(h *host) string { return h.accountDir("codex") }
func (c codex) found(h *host) bool { return sys.IsDir(c.dir(h)) }

// (Another program of that name would get a folder, and be "not connected" at every setup.)
var reCodex = regexp.MustCompile(`(?m)^codex-cli \d+\.\d+`)

func (c codex) hasCommand() bool { return c.says(reCodex) }

// files: none in Codex's folder. The marketplace is in ~/.simpleterm, for every CODEX_HOME.
func (c codex) files() []file         { return nil }
func (c codex) market(h *host) string { return filepath.Join(h.st, "codex") }
func marketFiles() []file {
	return from("codex", "", "simpleterm/hooks/hooks.json", "simpleterm/.codex-plugin/plugin.json", ".claude-plugin/marketplace.json")
}

func (c codex) config(p *place) (map[string]string, error) {
	t, _, err := read(p.at("config.toml"))
	return toml(t), err
}

// source is where Codex has the marketplace of that name from, "" when it has none.
func (c codex) source(p *place) (string, error) {
	m, err := c.config(p)
	return tomlStr(m["marketplaces"+sep+"simpleterm"+sep+"source"]), err
}

// entries: what Codex's settings have of ours, the marketplace and the plugin; errNotOurs when the
// marketplace of that name is another's. (Ours can be from another place: a home that was moved, or
// has two names.)
func (c codex) entries(p *place) (market, plugin bool, err error) {
	src, err := c.source(p)
	if err != nil {
		return false, false, err
	}
	if src != "" && !samePath(src, c.market(p.h)) && !strings.HasSuffix(strings.ReplaceAll(src, "\\", "/"), "/.simpleterm/codex") {
		return false, false, errNotOurs
	}
	m, err := c.config(p)
	return src != "", m["plugins"+sep+codexID+sep+"enabled"] != "", err
}

// installed: Codex has the plugin, its copy is to the byte what is built in, and so is the marketplace.
func (c codex) installed(p *place) (bool, error) {
	market, plugin, err := c.entries(p)
	if err != nil || !market || !plugin {
		return false, err
	}
	if src, err := c.source(p); err != nil || !samePath(src, c.market(p.h)) {
		return false, err
	}
	var v struct {
		Version string `json:"version"`
	}
	fs := marketFiles()
	if err := json.Unmarshal([]byte(fs[1].text), &v); err != nil {
		return false, err
	}
	copied := p.at("plugins/cache/simpleterm/" + codexPlugin + "/" + v.Version)
	for k, f := range fs {
		at := []string{filepath.Join(c.market(p.h), filepath.FromSlash(f.path))}
		if k < 2 {
			at = append(at, filepath.Join(copied, filepath.FromSlash(strings.TrimPrefix(f.path, codexPlugin+"/"))))
		}
		for _, x := range at {
			if t, there, err := read(x); err != nil || !there || t != f.text {
				return false, err
			}
		}
	}
	return true, nil
}

// approved: Codex's file has an approval of each of our hooks, and what Codex itself said last was of
// these very hooks (an approval of others stays in that file, #2098).
func (c codex) approved(p *place) (bool, error) {
	m, err := c.config(p)
	if err != nil {
		return false, err
	}
	for _, k := range ourHooks() {
		if tomlStr(m["hooks"+sep+"state"+sep+k.key()+sep+"trusted_hash"]) == "" {
			return false, nil
		}
	}
	return p.rec.Approved == c.digest(), nil
}

func (c codex) digest() string {
	var b strings.Builder
	for _, f := range marketFiles()[:2] {
		b.WriteString(f.path + "\n" + f.text)
	}
	return wire.Sha256(b.String())
}

func (c codex) registered(p *place) (ok, part bool, err error) {
	market, plugin, err := c.entries(p)
	if err != nil {
		return false, false, err
	}
	if ok, err = c.installed(p); ok {
		if ok, err = c.approved(p); !ok && err == nil {
			err = errApproval
		}
	} else if err == nil && find(c.cmd) == "" {
		err = errNoCommand // (as far as can be seen without its user's shell: a folder it left, perhaps)
	}
	return ok, market || plugin, err
}

func (c codex) register(p *place) error {
	market, _, err := c.entries(p)
	if err != nil {
		return err
	}
	if ok, err := c.installed(p); err != nil {
		return err
	} else if !ok {
		sweep(c.market(p.h), marketFiles())
		for _, f := range marketFiles() {
			at := filepath.Join(c.market(p.h), filepath.FromSlash(f.path))
			if t, _, _ := read(at); t == f.text {
				continue
			}
			if err := sys.MkPrivate(filepath.Dir(at)); err != nil {
				return err
			}
			if _, err := sys.Save(at, []byte(f.text), sys.SaveOpts{Mode: 0o600}); err != nil {
				return err
			}
		}
		if market {
			if err := c.do(p, "plugin", "marketplace", "remove", "simpleterm"); err != nil {
				return err
			}
		}
		if err := c.do(p, "plugin", "marketplace", "add", c.market(p.h)); err != nil {
			return err
		}
		if err := c.do(p, "plugin", "add", codexID); err != nil {
			return err
		}
		if ok, err := c.installed(p); err != nil || !ok {
			return errCommand
		}
	}
	if p.rec.Off {
		return c.turnOff(p)
	}
	if ok, err := c.approved(p); err != nil || ok {
		return err
	}
	return c.approve(p, true)
}

// turnOff has Codex write that our plugin is off, as its user had it before remove: taking a plugin out takes that
// setting with it, and putting it in turns it on (measured, 0.180.0). Nothing is approved: its user turns it on
// there.
func (c codex) turnOff(p *place) error {
	x := c.executable()
	if x == "" {
		return errNoCommand
	}
	s, err := serve(x, "CODEX_HOME="+p.dir)
	if err != nil {
		return errCommand
	}
	defer s.end()
	if s.call("config/batchWrite", map[string]any{"reloadUserConfig": true, "edits": []any{map[string]any{
		"keyPath": "plugins.\"" + codexID + "\".enabled", "mergeStrategy": "upsert", "value": false}}}, nil) != nil || !c.isOff(p) {
		return errCommand
	}
	p.rec.Off = false
	return nil
}

// do runs a command of Codex's for one of its folders.
func (c codex) do(p *place, args ...string) error {
	return p.h.run(c, []string{"CODEX_HOME=" + p.dir}, args...)
}

func (c codex) forget(p *place) error {
	market, plugin, err := c.entries(p)
	if errors.Is(err, errNotOurs) {
		return nil // (nothing of ours: a plugin's entry goes by its marketplace)
	}
	if err != nil {
		return err
	}
	off := c.isOff(p)
	if plugin {
		if err := c.do(p, "plugin", "remove", codexID); err != nil {
			return err
		}
	}
	if market {
		if err := c.do(p, "plugin", "marketplace", "remove", "simpleterm"); err != nil {
			return err
		}
	}
	// (Its command can end well and do nothing.)
	if market, plugin, _ = c.entries(p); market || plugin {
		return errCommand
	}
	p.rec.Approved = ""
	p.rec.Off = p.rec.Off || off
	for _, other := range p.h.places(c, false) {
		if other.rec != p.rec {
			if m, pl, _ := c.entries(other); m || pl {
				return nil
			}
		}
	}
	sweep(c.market(p.h), marketFiles())
	for _, f := range marketFiles() {
		_ = sys.Remove(filepath.Join(c.market(p.h), filepath.FromSlash(f.path)))
	}
	for _, d := range [...]string{"simpleterm/hooks", "simpleterm/.codex-plugin", "simpleterm", ".claude-plugin", "."} {
		_ = os.Remove(filepath.Join(c.market(p.h), filepath.FromSlash(d)))
	}
	return nil
}

func (c codex) more(p *place, a *Agent) {
	m, _ := c.config(p)
	a.DaemonOff = a.DaemonOff || m["features"+sep+"daemon_auto_start"] == "false"
}

// isOff: its user turned our plugin off, a setting that goes with the plugin.
func (c codex) isOff(p *place) bool {
	m, _ := c.config(p)
	return m["plugins"+sep+codexID+sep+"enabled"] == "false"
}

// gone: the plugin, or the marketplace it is from, is no longer in Codex's settings. Its command for the one
// leaves the other, and both leave the approvals of our hooks (measured, 0.180.0). With neither the marketplace nor
// an approval the whole file is another, one put back or written anew, and nobody took ours out.
func (c codex) gone(p *place) bool {
	market, plugin, err := c.entries(p)
	if err != nil {
		return false
	}
	if p.rec.Out {
		return !market && !plugin
	}
	if market {
		return !plugin
	}
	m, _ := c.config(p)
	return slices.ContainsFunc(ourHooks(), func(k hookAt) bool {
		return tomlStr(m["hooks"+sep+"state"+sep+k.key()+sep+"trusted_hash"]) != ""
	})
}

func (c codex) off(p *place) offness {
	m, _ := c.config(p)
	if c.isOff(p) || m["features"+sep+"hooks"] == "false" {
		return allOff
	}
	return offOf(ourHooks(), func(k hookAt) bool { return m["hooks"+sep+"state"+sep+k.key()+sep+"enabled"] == "false" })
}

// ask hears from Codex itself whether it runs our hooks: its user can have changed that.
func (c codex) ask(p *place) error { return c.approve(p, false) }

// listed is a hook as Codex lists it.
type listed struct {
	Key     string `json:"key"`
	Command string `json:"command"`
	Hash    string `json:"currentHash"`
	Trust   string `json:"trustStatus"`
}

// ourHooks are the hooks built in.
func ourHooks() []hookAt { return hooksIn(marketFiles()[0].text) }

// key is Codex's name of one of them.
func (k hookAt) key() string {
	return codexID + ":hooks/hooks.json:" + snake(k.event) + ":" + strconv.Itoa(k.group) + ":" + strconv.Itoa(k.n)
}

// snake is an event's name as Codex and Grok Build have it in their keys: PreToolUse, pre_tool_use.
func snake(s string) string {
	var b strings.Builder
	for k, r := range s {
		if r >= 'A' && r <= 'Z' {
			if k > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// approve has Codex say whether it runs our hooks, and with do have it approve them first.
func (c codex) approve(p *place, do bool) error {
	p.rec.Approved = ""
	x := c.executable()
	if x == "" {
		return errNoCommand
	}
	s, err := serve(x, "CODEX_HOME="+p.dir)
	if err != nil {
		return errApproval
	}
	defer s.end()
	all, mine, ok := s.ours()
	if !ok {
		return errApproval
	}
	if !all && do {
		edit := map[string]any{}
		for _, l := range mine {
			edit[l.Key] = map[string]string{"trusted_hash": l.Hash}
		}
		if s.call("config/batchWrite", map[string]any{"reloadUserConfig": true, "edits": []any{map[string]any{
			"keyPath": "hooks.state", "mergeStrategy": "upsert", "value": edit}}}, nil) != nil {
			return errApproval
		}
		// It counts when Codex says so, not because it was told.
		all, _, ok = s.ours()
	}
	if !all || !ok {
		return errApproval
	}
	p.rec.Approved = c.digest()
	return nil
}

// server is Codex's own app-server, for a few questions.
type server struct {
	in    io.WriteCloser
	lines chan string
	stop  func()
	n     int
	dir   string
}

func serve(x string, env ...string) (*server, error) {
	cmd, err := hook.AgentCommand(x, "app-server")
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	g := sys.GroupOf(cmd)
	s := &server{in: in, lines: make(chan string, 64), dir: cmd.Dir}
	quit := make(chan struct{})
	go func() {
		defer close(s.lines)
		r := bufio.NewReaderSize(io.LimitReader(out, 8<<20), 1<<16)
		for {
			l, err := r.ReadString('\n')
			if l != "" {
				select {
				case s.lines <- l:
				case <-quit:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	s.stop = func() {
		_ = in.Close()
		close(quit)
		t := time.AfterFunc(3*time.Second, g.Kill)
		// Every answer is there: Wait ends with Codex itself and closes its output, which a child of its
		// own (the git it starts) can hold open for much longer.
		_ = cmd.Wait()
		t.Stop()
		if g.Alive() {
			g.Kill()
		}
		g.Close()
	}
	hello := map[string]any{"clientInfo": map[string]string{"name": "simpleterm", "title": "SimpleTerm", "version": version.Version}}
	if err := s.call("initialize", hello, nil); err != nil {
		s.end()
		return nil, err
	}
	_, err = io.WriteString(s.in, "{\"method\":\"initialized\"}\n")
	return s, err
}

func (s *server) end() { s.stop() }

// call asks one question and reads until its answer.
func (s *server) call(method string, params, result any) error {
	s.n++
	b, err := json.Marshal(map[string]any{"id": s.n, "method": method, "params": params})
	if err != nil {
		return err
	}
	if _, err := s.in.Write(append(b, '\n')); err != nil {
		return err
	}
	limit := time.After(20 * time.Second)
	for {
		select {
		case l, more := <-s.lines:
			if !more {
				return io.ErrUnexpectedEOF
			}
			var m struct {
				ID     *int            `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal([]byte(l), &m) != nil || m.ID == nil || *m.ID != s.n || m.Method != "" {
				continue // a notification, or a question of its own
			}
			if m.Error != nil {
				return errCommand
			}
			if result == nil {
				return nil
			}
			return json.Unmarshal(m.Result, result)
		case <-limit:
			return os.ErrDeadlineExceeded
		}
	}
}

// ours lists our hooks as Codex has them: ok only when they are exactly the ones built in, none
// missing, none more and none with another command. all: Codex runs every one of them.
func (s *server) ours() (all bool, mine []listed, ok bool) {
	var r struct {
		Data []struct {
			Hooks []listed `json:"hooks"`
		} `json:"data"`
	}
	if s.call("hooks/list", map[string]any{"cwds": []string{s.dir}}, &r) != nil {
		return false, nil, false
	}
	want := map[string]hookAt{}
	for _, k := range ourHooks() {
		want[k.key()] = k
	}
	all = true
	for _, d := range r.Data {
		for _, l := range d.Hooks {
			if !strings.HasPrefix(l.Key, codexID+":") {
				continue
			}
			k, known := want[l.Key]
			if !known || l.Command == "" || (l.Command != k.command && l.Command != k.windows) || l.Hash == "" {
				return false, nil, false
			}
			delete(want, l.Key)
			mine = append(mine, l)
			all = all && l.Trust == "trusted"
		}
	}
	return all, mine, len(want) == 0 && len(mine) > 0
}
