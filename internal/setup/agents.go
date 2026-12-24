package setup

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/plugins"
)

// agent is what setup has to know of one coding agent. A new agent is one more type here and its
// files in plugins/.
type agent interface {
	app() string // the app value of its events
	// dir is its own folder, as this process's environment names it: what setup puts there is below it.
	// found: the agent is on this host. bin is its command where its own installer puts it, "" none.
	dir(h *host) string
	// hasCommand: it was installed, whether or not it was ever started. Only setup asks: it may
	// start the user's shell (widen), or a command whose name another program has too.
	found(h *host) bool
	hasCommand() bool
	bin(h *host) string
	// files are ours, the one that makes the agent read the others last. folder is the one that is
	// ours alone, "" where they lie beside others' files; reads: a session that is open now needs
	// that folder to be there.
	files() []file
	folder() string
	reads(p *place) bool
	// off: what its user turned off in the agent, with reads alone. gone: nothing of ours is in it.
	off(p *place) offness
	gone(p *place) bool
	// registered, register and forget are what files alone do not do: ok, it is all there; part, some of
	// it is.
	registered(p *place) (ok, part bool, err error)
	register(p *place) error
	forget(p *place) error
	// more adds what the agent's own records say, with reads alone; ask starts its command to learn
	// what only that tells.
	more(p *place, a *Agent)
	ask(p *place) error
	// old are the arguments of its commands that take away the plugin of before, wasOurs tells a file of
	// that plugin at one of our paths (old.go).
	old(h *host) [][]string
	wasOurs(rel, text string) bool
	executable() string // its command, "" when it is not found
}

// offness is how much of ours is off in an agent.
type offness int

const (
	notOff offness = iota
	partOff
	allOff
)

var agents = []agent{
	claude{plain{"claude-code", "claude"}},
	codex{plain{"codex", "codex"}},
	agy{plain{"antigravity", "agy"}},
	grok{plain{"grok-build", "grok"}},
	openCode{plain{"opencode", "opencode"}},
	copilot{plain{"copilot-cli", "copilot"}},
}

func byName(app string) agent {
	for _, a := range agents {
		if a.app() == app {
			return a
		}
	}
	return nil
}

// plain is an agent that reads files at their place and needs nothing more.
type plain struct{ name, cmd string }

func (p plain) app() string                                { return p.name }
func (p plain) bin(*host) string                           { return "" }
func (p plain) hasCommand() bool                           { return p.executable() != "" }
func (p plain) folder() string                             { return "" }
func (p plain) reads(*place) bool                          { return false }
func (p plain) off(*place) offness                         { return notOff }
func (p plain) registered(*place) (ok, part bool, e error) { return true, false, nil }
func (p plain) register(*place) error                      { return nil }
func (p plain) forget(*place) error                        { return nil }
func (p plain) more(*place, *Agent)                        {}
func (p plain) ask(*place) error                           { return nil }
func (p plain) old(*host) [][]string                       { return nil }
func (p plain) wasOurs(rel, text string) bool              { return false }

func (p plain) gone(at *place) bool {
	return !slices.ContainsFunc(at.all(), func(f file) bool {
		what, _, err := at.see(f)
		return err != nil || what != none
	})
}

// from are the files of plugins/<dir> as they go below the folder to, in the order named.
func from(dir, to string, names ...string) (out []file) {
	for _, n := range names {
		b, err := plugins.Files.ReadFile(path.Join(dir, n))
		if err != nil {
			panic(err) // a name that is not built in: every test meets it
		}
		out = append(out, file{path.Join(to, n), string(b)})
	}
	return out
}

func exe(p string) string {
	if sys.Windows {
		p += ".exe"
	}
	if !sys.IsFile(p) {
		return ""
	}
	return p
}

// accountDir is an agent's own folder, moved by its variable (CLAUDE_CONFIG_DIR, CODEX_HOME, ...) or not.
func (h *host) accountDir(name string) string { return usage.AccountOf(name).Dir }

// settings reads a JSON file of an agent, with comments; nothing when it cannot.
func settings(p string, v any) {
	t, _, _ := read(p)
	_ = json.Unmarshal([]byte(uncomment(t)), v)
}

// run starts the agent's own command with args, in this process's environment and env, and waits for
// it. Our hooks in it are silent.
func (h *host) run(a agent, env []string, args ...string) error {
	x := a.executable()
	if x == "" {
		return errNoCommand
	}
	c, err := hook.AgentCommand(x, args...)
	if err != nil {
		return errCommand
	}
	c.Env = append(c.Env, env...)
	// (Its output may hold what is the user's: it is not shown.)
	if _, err := hook.CommandOutput(60*time.Second, c); err != nil {
		return errCommand
	}
	return nil
}

// find is an agent's command by PATH and the places installers use. A variable for the tests.
var find = hook.FindAgent

func (p plain) executable() string {
	if x := find(p.cmd); x != "" {
		return x
	}
	if !sys.Windows {
		if !widen() {
			return ""
		}
		return find(p.cmd)
	}
	// npm puts a .cmd there.
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if x := filepath.Join(d, p.cmd+".cmd"); filepath.IsAbs(d) && sys.IsFile(x) {
			return x
		}
	}
	return ""
}

// widened: widen has asked.
var widened bool

// widen adds to this process's PATH the folders that the user's own shell has at a prompt: a command
// over SSH has not the PATH that .zshrc or .bashrc makes (nvm, a folder of the user's). The shell is
// asked for that alone, once: an alias or a function of an agent's name says nothing of where it is.
func widen() bool {
	if widened {
		return false
	}
	widened = true
	shell := os.Getenv("SHELL")
	if !filepath.IsAbs(shell) {
		return false
	}
	// (Quoted so that every shell takes it alike; csh reads its files without more, and takes no -l here.)
	args := []string{"-l", "-i", "-c", "/usr/bin/env sh -c 'echo; echo \"st-path=$PATH\"'"}
	if b := filepath.Base(shell); b == "csh" || b == "tcsh" {
		args = args[2:]
	}
	c, err := hook.AgentCommand(shell, args...)
	if err != nil {
		return false
	}
	// In a session of its own: with this one's terminal an interactive shell waits for its turn on it.
	sys.Detach(c)
	c.Env = sys.EnvWithout(c.Env, []string{"PATH"}, "PATH="+os.Getenv("PATH"))
	out, _ := hook.CommandOutput(8*time.Second, c)
	// (What the shell's files print comes before it, and may come after.)
	for _, l := range slices.Backward(strings.Split(out, "\n")) {
		if p, ok := strings.CutPrefix(l, "st-path="); ok {
			return os.Setenv("PATH", os.Getenv("PATH")+string(filepath.ListSeparator)+strings.TrimSpace(p)) == nil
		}
	}
	return false
}

var reNumber = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// says: asked for its version, the command answers as the agent does, and is not another program of its name.
func (p plain) says(its *regexp.Regexp) bool {
	x := p.executable()
	if x == "" {
		return false
	}
	out, _ := hook.AgentOutput(15*time.Second, x, "--version")
	return its.MatchString(out)
}

// atLeast: the agent's command names a version of at least want; one that names none counts.
func (p plain) atLeast(want ...int) bool {
	x := p.executable()
	if x == "" {
		return true
	}
	out, _ := hook.AgentOutput(15*time.Second, x, "--version")
	m := reNumber.FindStringSubmatch(out)
	if m == nil {
		return true
	}
	for k, w := range want {
		if n, _ := strconv.Atoi(m[k+1]); n != w {
			return n > w
		}
	}
	return true
}

// --- Claude Code: a plugin in the user's skills folder. It is loaded from there with no install and
// no question, since 2.1.157; Grok Build, which runs the hooks of Claude Code's installed plugins,
// does not look there (measured, 2.1.357 and 2.0.25).

type claude struct{ plain }

func (c claude) dir(h *host) string { return h.accountDir("claude") }
func (c claude) bin(h *host) string { return exe(h.in(".local", "bin", "claude")) }
func (c claude) found(h *host) bool { return sys.IsDir(c.dir(h)) || c.bin(h) != "" }
func (c claude) folder() string     { return "skills/simpleterm" }
func (c claude) files() []file {
	return from("claude", c.folder(), "hooks/hooks.json", ".claude-plugin/plugin.json")
}

// reads: a Claude Code that is open shows an error at every hook once the folder is gone, and none
// while it is there without its files (measured, 2.1.357). Its records name the process.
func (c claude) reads(p *place) bool {
	es, _ := os.ReadDir(p.at("sessions"))
	for _, e := range es {
		if pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json")); err == nil && pid > 0 && sys.Alive(pid) {
			return true
		}
	}
	return false
}

func (c claude) off(p *place) offness {
	var s struct {
		Enabled map[string]any `json:"enabledPlugins"`
		NoHooks bool           `json:"disableAllHooks"`
	}
	settings(p.at("settings.json"), &s)
	return allIf(s.NoHooks || s.Enabled["simpleterm@skills-dir"] == false)
}

func allIf(off bool) offness {
	if off {
		return allOff
	}
	return notOff
}

func (c claude) ask(*place) error {
	if !c.atLeast(2, 1, 157) {
		return errOldAgent
	}
	return nil
}

// --- Grok Build: a file of the user's hooks folder.

type grok struct{ plain }

func (g grok) dir(h *host) string { return h.accountDir("grok") }
func (g grok) bin(h *host) string { return exe(h.in(".grok", "bin", "grok")) }
func (g grok) found(h *host) bool {
	// (A folder with user-settings.json alone is another program's, the community's grok-cli.)
	return g.bin(h) != "" || sys.IsFile(filepath.Join(g.dir(h), "config.toml"))
}
func (g grok) hasCommand() bool { return false } // (bin tells: the community's command is a grok too)
func (g grok) files() []file    { return from("grok", "hooks", "simpleterm.json") }

// off: /hooks turns off one hook at a time, a line each in disabled-hooks (measured, 2.0.25).
func (g grok) off(p *place) offness {
	t, _, _ := read(p.at("disabled-hooks"))
	lines := strings.Split(strings.ReplaceAll(t, "\r", ""), "\n")
	return offOf(hooksIn(g.files()[0].text), func(k hookAt) bool {
		return slices.Contains(lines, "global/simpleterm:"+snake(k.event)+"["+strconv.Itoa(k.group)+"].hooks["+strconv.Itoa(k.n)+"]")
	})
}

// hookAt is one hook of a file of ours.
type hookAt struct {
	event            string
	group, n         int
	command, windows string
}

// hooksIn are the hooks of a file in Claude Code's form, which Grok Build and Codex share.
func hooksIn(text string) (out []hookAt) {
	var f struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
				Windows string `json:"commandWindows"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	_ = json.Unmarshal([]byte(text), &f)
	for ev, groups := range f.Hooks {
		for g, group := range groups {
			for n, x := range group.Hooks {
				out = append(out, hookAt{ev, g, n, x.Command, x.Windows})
			}
		}
	}
	return out
}

func offOf(hooks []hookAt, off func(hookAt) bool) offness {
	n := 0
	for _, k := range hooks {
		if off(k) {
			n++
		}
	}
	switch n {
	case 0:
		return notOff
	case len(hooks):
		return allOff
	}
	return partOff
}

// --- Copilot CLI: a file of the user's hooks folder, since 0.0.422.

type copilot struct{ plain }

func (c copilot) dir(h *host) string { return h.accountDir("copilot") }
func (c copilot) found(h *host) bool { return sys.IsDir(c.dir(h)) }
func (c copilot) files() []file      { return from("copilot", "hooks", "simpleterm.json") }

// (AWS has a copilot of its own.)
var reCopilot = regexp.MustCompile(`(?m)^GitHub Copilot CLI v?\d+\.\d+`)

func (c copilot) hasCommand() bool { return c.says(reCopilot) }
func (c copilot) off(p *place) offness {
	var s struct {
		NoHooks bool `json:"disableAllHooks"`
	}
	settings(p.at("settings.json"), &s)
	return allIf(s.NoHooks)
}

// --- Antigravity CLI: a folder among its plugins, the same that agy plugin install copies to.

type agy struct{ plain }

const agyName = "simpleterm-antigravity"

func (g agy) dir(h *host) string { return h.in(".gemini") }
func (g agy) folder() string     { return "config/plugins/" + agyName }
func (g agy) bin(h *host) string { return exe(h.in(".local", "bin", "agy")) }
func (g agy) found(h *host) bool {
	// (~/.gemini is also the Antigravity IDE's and Gemini CLI's.)
	return g.bin(h) != "" || sys.IsDir(h.in(".gemini", "antigravity-cli"))
}
func (g agy) files() []file { return from("antigravity", g.folder(), "hooks.json", "plugin.json") }
func (g agy) off(p *place) offness {
	var s struct {
		Plugins map[string]struct {
			Enabled *bool `json:"enabled"`
		} `json:"plugins"`
	}
	settings(p.at("config/config.json"), &s)
	on := s.Plugins[agyName].Enabled
	return allIf(on != nil && !*on)
}

// --- OpenCode 2.x: a package folder among its plugins.

type openCode struct{ plain }

// openCodeID is the id that plugins/opencode/index.js gives itself.
const openCodeID = "simpleterm"

func (o openCode) dir(h *host) string {
	if x := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "opencode")
	}
	return h.in(".config", "opencode")
}
func (o openCode) folder() string     { return "plugins/simpleterm" }
func (o openCode) bin(h *host) string { return exe(h.in(".opencode", "bin", "opencode")) }
func (o openCode) found(h *host) bool { return o.bin(h) != "" || sys.IsDir(o.dir(h)) }
func (o openCode) files() []file {
	return from("opencode", o.folder(), "index.js", "tui.js", "package.json")
}

// off: "plugins" of its settings names what to load, in order; one with a - before it is not loaded.
func (o openCode) off(p *place) offness {
	off := false
	for _, f := range [...]string{"opencode.json", "opencode.jsonc"} {
		var s struct {
			Plugins []any `json:"plugins"`
		}
		settings(p.at(f), &s)
		for _, x := range s.Plugins {
			name, _ := x.(string)
			sel, not := strings.CutPrefix(name, "-")
			if sel == "*" || sel == openCodeID {
				off = not
			}
		}
	}
	return allIf(off)
}

func (o openCode) ask(*place) error {
	if !o.atLeast(2, 0, 0) {
		return errOldAgent
	}
	return nil
}

// uncomment takes the comments out of JSONC.
func uncomment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"':
			k := i + 1
			for k < len(s) && s[k] != '"' {
				if s[k] == '\\' {
					k++
				}
				k++
			}
			k = min(k+1, len(s))
			b.WriteString(s[i:k])
			i = k - 1
		case strings.HasPrefix(s[i:], "//"):
			k := strings.IndexByte(s[i:], '\n')
			if k < 0 {
				return b.String()
			}
			i += k - 1
		case strings.HasPrefix(s[i:], "/*"):
			k := strings.Index(s[i+2:], "*/")
			if k < 0 {
				return b.String()
			}
			i += k + 3
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
