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
	// found: the agent is on this host. bin is its command where its own installer puts it, "" none.
	found(h *host) bool
	bin(h *host) string
	// files are ours, the one that makes the agent read the others last. folder is the one that is
	// ours alone, "" where they lie beside others' files; reads: a session that is open now needs
	// that folder to be there.
	files(h *host) []file
	folder(h *host) string
	reads(h *host) bool
	// registers: files alone are not enough. registered, register and forget are the rest.
	registers() bool
	registered(h *host) (bool, error)
	register(h *host) error
	forget(h *host) error
	// more adds what the agent's own records say, with reads alone; ask starts its command to learn
	// what only that tells.
	more(h *host, a *Agent)
	ask(h *host, a *Agent) error
	// old are the arguments of its commands that take away the plugin of before (old.go).
	old(h *host) [][]string
	executable() string // its command, "" when it is not found
}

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

func (p plain) app() string                      { return p.name }
func (p plain) bin(h *host) string               { return "" }
func (p plain) folder(h *host) string            { return "" }
func (p plain) reads(h *host) bool               { return false }
func (p plain) registers() bool                  { return false }
func (p plain) registered(h *host) (bool, error) { return true, nil }
func (p plain) register(h *host) error           { return nil }
func (p plain) forget(h *host) error             { return nil }
func (p plain) more(h *host, a *Agent)           {}
func (p plain) ask(h *host, a *Agent) error      { return nil }
func (p plain) old(h *host) [][]string           { return nil }

// from are the files of plugins/<dir> put under the folder to, in the order named.
func from(dir, to string, names ...string) (out []file) {
	for _, n := range names {
		b, err := plugins.Files.ReadFile(path.Join(dir, n))
		if err != nil {
			panic(err) // a name that is not built in: every test meets it
		}
		out = append(out, file{filepath.Join(to, filepath.FromSlash(n)), string(b)})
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

// run starts the agent's own command with args and waits for it. Our hooks in it are silent.
func (h *host) run(a agent, args ...string) error {
	x := a.executable()
	if x == "" {
		return errNoCommand
	}
	// (Its output may hold what is the user's: it is not shown.)
	if _, err := hook.AgentOutput(60*time.Second, x, args...); err != nil {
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
		return fromShell(p.cmd)
	}
	// npm puts a .cmd there.
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if x := filepath.Join(d, p.cmd+".cmd"); filepath.IsAbs(d) && sys.IsFile(x) {
			return x
		}
	}
	return ""
}

// fromShell asks the user's own shell, as a person at a prompt has it, where a command is: a
// command over SSH has not the PATH that .zshrc or .bashrc makes (nvm, a folder of the user's).
func fromShell(cmd string) string {
	shell := os.Getenv("SHELL")
	if !filepath.IsAbs(shell) {
		return ""
	}
	out, _ := hook.AgentOutput(8*time.Second, shell, "-l", "-i", "-c", "command -v "+cmd)
	// (What the shell's files print comes before it.)
	for _, l := range slices.Backward(strings.Split(strings.TrimSpace(out), "\n")) {
		l = strings.TrimSpace(l)
		if st, err := os.Stat(l); filepath.IsAbs(l) && filepath.Base(l) == cmd && err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return l
		}
	}
	return ""
}

var reNumber = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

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

func (c claude) folder(h *host) string {
	return filepath.Join(h.accountDir("claude"), "skills", "simpleterm")
}
func (c claude) bin(h *host) string { return exe(h.in(".local", "bin", "claude")) }
func (c claude) found(h *host) bool { return sys.IsDir(h.accountDir("claude")) || c.bin(h) != "" }
func (c claude) files(h *host) []file {
	return from("claude", c.folder(h), "hooks/hooks.json", ".claude-plugin/plugin.json")
}

// reads: a Claude Code that is open shows an error at every hook once the folder is gone, and none
// while it is there without its files (measured, 2.1.357). Its records name the process.
func (c claude) reads(h *host) bool {
	es, _ := os.ReadDir(filepath.Join(h.accountDir("claude"), "sessions"))
	for _, e := range es {
		if pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json")); err == nil && pid > 0 && sys.Alive(pid) {
			return true
		}
	}
	return false
}

func (c claude) more(h *host, a *Agent) {
	var s struct {
		Enabled map[string]any `json:"enabledPlugins"`
		NoHooks bool           `json:"disableAllHooks"`
	}
	settings(filepath.Join(h.accountDir("claude"), "settings.json"), &s)
	a.Off = s.NoHooks || s.Enabled["simpleterm@skills-dir"] == false
}

func (c claude) ask(h *host, a *Agent) error {
	if !c.atLeast(2, 1, 157) {
		return errOldAgent
	}
	return nil
}

// --- Grok Build: a file of the user's hooks folder.

type grok struct{ plain }

func (g grok) bin(h *host) string { return exe(h.in(".grok", "bin", "grok")) }
func (g grok) found(h *host) bool {
	// (A folder with user-settings.json alone is another program's, the community's grok-cli.)
	return g.bin(h) != "" || sys.IsFile(filepath.Join(h.accountDir("grok"), "config.toml"))
}
func (g grok) files(h *host) []file {
	return from("grok", filepath.Join(h.accountDir("grok"), "hooks"), "simpleterm.json")
}

// --- Copilot CLI: a file of the user's hooks folder, since 0.0.422.

type copilot struct{ plain }

func (c copilot) found(h *host) bool { return sys.IsDir(h.accountDir("copilot")) }
func (c copilot) files(h *host) []file {
	return from("copilot", filepath.Join(h.accountDir("copilot"), "hooks"), "simpleterm.json")
}
func (c copilot) more(h *host, a *Agent) {
	var s struct {
		NoHooks bool `json:"disableAllHooks"`
	}
	settings(filepath.Join(h.accountDir("copilot"), "settings.json"), &s)
	a.Off = s.NoHooks
}

// --- Antigravity CLI: a folder among its plugins, the same that agy plugin install copies to.

type agy struct{ plain }

const agyName = "simpleterm-antigravity"

func (g agy) folder(h *host) string { return h.in(".gemini", "config", "plugins", agyName) }
func (g agy) bin(h *host) string    { return exe(h.in(".local", "bin", "agy")) }
func (g agy) found(h *host) bool {
	// (~/.gemini is also the Antigravity IDE's and Gemini CLI's.)
	return g.bin(h) != "" || sys.IsDir(h.in(".gemini", "antigravity-cli"))
}
func (g agy) files(h *host) []file {
	return from("antigravity", g.folder(h), "hooks.json", "plugin.json")
}
func (g agy) more(h *host, a *Agent) {
	var s struct {
		Plugins map[string]struct {
			Enabled *bool `json:"enabled"`
		} `json:"plugins"`
	}
	settings(h.in(".gemini", "config", "config.json"), &s)
	on := s.Plugins[agyName].Enabled
	a.Off = on != nil && !*on
}

// --- OpenCode 2.x: a package folder among its plugins.

type openCode struct{ plain }

func (o openCode) conf(h *host) string   { return h.in(".config", "opencode") }
func (o openCode) folder(h *host) string { return filepath.Join(o.conf(h), "plugins", "simpleterm") }
func (o openCode) bin(h *host) string    { return exe(h.in(".opencode", "bin", "opencode")) }
func (o openCode) found(h *host) bool    { return o.bin(h) != "" || sys.IsDir(o.conf(h)) }
func (o openCode) files(h *host) []file {
	return from("opencode", o.folder(h), "index.js", "tui.js", "package.json")
}
func (o openCode) ask(h *host, a *Agent) error {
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
