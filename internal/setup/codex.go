package setup

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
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

func (c codex) dir(h *host) string    { return h.accountDir("codex") }
func (c codex) found(h *host) bool    { return sys.IsDir(c.dir(h)) }
func (c codex) folder(h *host) string { return filepath.Join(h.st, "codex") }
func (c codex) registers() bool       { return true }
func (c codex) files(h *host) []file {
	return from("codex", c.folder(h), "simpleterm/hooks/hooks.json", "simpleterm/.codex-plugin/plugin.json", ".claude-plugin/marketplace.json")
}

func (c codex) config(h *host) (map[string]string, error) {
	t, _, err := read(filepath.Join(c.dir(h), "config.toml"))
	return toml(t), err
}

// installed: Codex has the plugin, and its copy is to the byte what is built in.
func (c codex) installed(h *host) (bool, error) {
	m, err := c.config(h)
	if err != nil || m["plugins"+sep+codexID+sep+"enabled"] == "" {
		return false, err
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(from("codex/simpleterm", "", ".codex-plugin/plugin.json")[0].text), &v); err != nil {
		return false, err
	}
	copied := filepath.Join(c.dir(h), "plugins", "cache", "simpleterm", codexPlugin, v.Version)
	for _, f := range from("codex/simpleterm", copied, "hooks/hooks.json", ".codex-plugin/plugin.json") {
		if t, there, err := read(f.path); err != nil || !there || t != f.text {
			return false, err
		}
	}
	return true, nil
}

// approved: Codex's file has an approval of each of our hooks, and the last one heard from Codex
// itself was of these very files (an approval of others stays in that file, #2098).
func (c codex) approved(h *host) (bool, error) {
	m, err := c.config(h)
	if err != nil {
		return false, err
	}
	for k := range ourHooks() {
		if tomlStr(m["hooks"+sep+"state"+sep+k+sep+"trusted_hash"]) == "" {
			return false, nil
		}
	}
	t, _, err := read(c.mark(h))
	return strings.TrimSpace(t) == c.digest(), err
}

func (c codex) mark(h *host) string { return filepath.Join(h.st, "run", "codex.approved") }

func (c codex) digest() string {
	var b strings.Builder
	for _, f := range from("codex/simpleterm", "", "hooks/hooks.json", ".codex-plugin/plugin.json") {
		b.WriteString(f.path + "\n" + f.text)
	}
	return wire.Sha256(b.String())
}

func (c codex) registered(h *host) (bool, error) {
	if ok, err := c.installed(h); !ok {
		return false, err
	}
	return c.approved(h)
}

func (c codex) register(h *host) error {
	ok, err := c.installed(h)
	if err != nil {
		return err
	}
	if !ok {
		m, err := c.config(h)
		if err != nil {
			return err
		}
		if m["marketplaces"+sep+"simpleterm"+sep+"source"] != "" {
			if err := h.run(c, "plugin", "marketplace", "remove", "simpleterm"); err != nil {
				return err
			}
		}
		if err := h.run(c, "plugin", "marketplace", "add", c.folder(h)); err != nil {
			return err
		}
		if err := h.run(c, "plugin", "add", codexID); err != nil {
			return err
		}
		if ok, err := c.installed(h); err != nil || !ok {
			return errCommand
		}
	}
	return c.approve(h, true)
}

func (c codex) forget(h *host) error {
	_ = sys.Remove(c.mark(h))
	m, err := c.config(h)
	if err != nil {
		return err
	}
	if m["plugins"+sep+codexID+sep+"enabled"] != "" {
		if err := h.run(c, "plugin", "remove", codexID); err != nil {
			return err
		}
	}
	if m["marketplaces"+sep+"simpleterm"+sep+"source"] != "" {
		return h.run(c, "plugin", "marketplace", "remove", "simpleterm")
	}
	return nil
}

func (c codex) more(h *host, a *Agent) {
	m, _ := c.config(h)
	a.DaemonOff = m["features"+sep+"daemon_auto_start"] == "false"
	a.Off = m["plugins"+sep+codexID+sep+"enabled"] == "false" || m["features"+sep+"hooks"] == "false"
	if ok, _ := c.installed(h); ok && a.State == Half && a.Why == why(errIncomplete) {
		a.Why = why(errApproval)
	}
}

// ask hears from Codex itself whether it runs our hooks: its user can have changed that.
func (c codex) ask(h *host, a *Agent) error { return c.approve(h, false) }

// listed is a hook as Codex lists it.
type listed struct {
	Key     string `json:"key"`
	Command string `json:"command"`
	Hash    string `json:"currentHash"`
	Trust   string `json:"trustStatus"`
}

// ourHooks are the hooks built in: Codex's key of each, and its commands (one of them on Windows).
func ourHooks() map[string][2]string {
	var f struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
				Windows string `json:"commandWindows"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	_ = json.Unmarshal([]byte(from("codex/simpleterm", "", "hooks/hooks.json")[0].text), &f)
	out := map[string][2]string{}
	for ev, groups := range f.Hooks {
		for g, group := range groups {
			for k, x := range group.Hooks {
				out[codexID+":hooks/hooks.json:"+snake(ev)+":"+strconv.Itoa(g)+":"+strconv.Itoa(k)] = [2]string{x.Command, x.Windows}
			}
		}
	}
	return out
}

// snake is an event's name in Codex's keys: PreToolUse, pre_tool_use.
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
func (c codex) approve(h *host, do bool) error {
	x := c.executable()
	if x == "" {
		return errNoCommand
	}
	s, err := serve(x)
	if err != nil {
		return errApproval
	}
	defer s.end()
	all, mine, ok := s.ours()
	if !ok {
		_ = sys.Remove(c.mark(h))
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
		all, _, ok = s.ours()
	}
	if !all || !ok {
		_ = sys.Remove(c.mark(h))
		return errApproval
	}
	if t, _, _ := read(c.mark(h)); strings.TrimSpace(t) != c.digest() {
		return sys.Write(c.mark(h), c.digest()+"\n")
	}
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

func serve(x string) (*server, error) {
	cmd, err := hook.AgentCommand(x, "app-server")
	if err != nil {
		return nil, err
	}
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
	quit, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(read)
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
		<-read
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
	want := ourHooks()
	all = true
	for _, d := range r.Data {
		for _, l := range d.Hooks {
			if !strings.HasPrefix(l.Key, codexID+":") {
				continue
			}
			cmds, known := want[l.Key]
			if !known || l.Command == "" || (l.Command != cmds[0] && l.Command != cmds[1]) || l.Hash == "" {
				return false, nil, false
			}
			delete(want, l.Key)
			mine = append(mine, l)
			all = all && l.Trust == "trusted"
		}
	}
	return all, mine, len(want) == 0 && len(mine) > 0
}
