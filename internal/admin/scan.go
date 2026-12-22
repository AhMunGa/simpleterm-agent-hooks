// Package admin is what people and the SimpleTerm app ask the program itself: what is
// installed (scan), whether alerts get through (doctor), and updates of the program.
package admin

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

const (
	repo        = "AhMunGa/simpleterm-agent-hooks"
	market      = "simpleterm-agent-hooks"
	claudeName  = "simpleterm@" + market
	copilotName = "simpleterm-copilot"
	maxRead     = 1 << 20
)

var (
	// OpenCode's package spec of the plugin: at a commit, a tag or a branch.
	reSpec = regexp.MustCompile(`"(github:([0-9A-Za-z-]{1,39}/simpleterm-agent-hooks)#([0-9A-Za-z][0-9A-Za-z._/-]{0,99})::path:plugins/opencode)"`)
	reRef  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._/-]{0,99}$`)
	reHash = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// This repository in the addresses git takes.
	reOurs = regexp.MustCompile(`(?i)^(?:(?:https?|ssh|git)://(?:[^/@]*@)?(?:www\.)?github\.com/|(?:[^/@:]+@)?github\.com:)` + repo + `(?:\.git)?/?$`)
)

// Agent is one agent of the scan (SimpleTerm if/hook-binary#scan).
type Agent struct {
	Agent     string `json:"agent"`
	State     string `json:"state"` // installed, missing or unknown
	Via       string `json:"via,omitempty"`
	Version   string `json:"version,omitempty"`
	Ref       string `json:"ref,omitempty"`      // what the agent follows, by its own record: a commit, a tag or a branch
	NotOurs   bool   `json:"not_ours,omitempty"` // from another address than this repository's: a fork, a folder
	Bin       string `json:"bin,omitempty"`
	Off       bool   `json:"off,omitempty"`
	DaemonOff bool   `json:"daemon_off,omitempty"`
	Untrusted bool   `json:"untrusted,omitempty"`
}

// Scan is the answer of scan --json. Nothing else of the files it reads goes into it.
type Scan struct {
	V       int            `json:"v"`
	Version string         `json:"version"`
	Source  bool           `json:"source"`
	Agents  []Agent        `json:"agents"`
	Conf    map[string]any `json:"conf"`
}

type scanner struct {
	home, st string
}

// read is a file's text: "" when there is none, ok false when it could not be read.
func read(p string) (s string, ok bool) {
	s, err := sys.Head(p, maxRead)
	return s, err == nil || errors.Is(err, fs.ErrNotExist)
}

func (s *scanner) in(p ...string) string { return filepath.Join(append([]string{s.home}, p...)...) }

func exe(p string) string {
	if sys.Windows {
		p += ".exe"
	}
	if !sys.IsFile(p) {
		return ""
	}
	return p
}

// cleanVersion: a version as the app takes it.
func cleanVersion(v string) string {
	if v == "" || len(v) > 32 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'z') && strings.IndexByte(".+_-", c) < 0 {
			return ""
		}
	}
	return v
}

func manifestVersion(p string) string {
	var m struct {
		Version string `json:"version"`
	}
	s, _ := read(p)
	_ = json.Unmarshal([]byte(s), &m)
	return cleanVersion(m.Version)
}

// numbered: a version that starts with a number. An install record can say something else
// ("unknown"); then the plugin's own manifest is asked.
func numbered(v string) bool { return v != "" && v[0] >= '0' && v[0] <= '9' }

// manifestIn is the version in the manifest at rel inside the folder dir that an agent's own
// record names, only when dir is inside root: a record never makes the scan read elsewhere.
func manifestIn(root, dir string, rel ...string) string {
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	r, err := filepath.Rel(root, dir)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return ""
	}
	for _, p := range rel {
		if p == "" || filepath.IsAbs(p) || strings.Contains(filepath.ToSlash(p), "..") {
			return ""
		}
	}
	return manifestVersion(filepath.Join(append([]string{dir}, rel...)...))
}

// source is where an agent's record says a plugin or its marketplace comes from.
type source struct {
	Kind string `json:"source"`
	URL  string `json:"url"`
	Repo string `json:"repo"` // owner/name on GitHub, in place of an address
	Ref  string `json:"ref"`
}

// from takes over what the record says: that the plugin is not from this repository, or the ref
// it follows here, "HEAD" where none is named (or none this reads), as the default branch moves.
// A record that names no source says neither, and one in git without its address counts as ours:
// a field an agent renamed must not end every update.
func (a *Agent) from(s source) {
	git := false
	switch strings.ToLower(s.Kind) {
	case "git", "github", "url":
		git = true
	}
	switch {
	case s.Kind == "":
	case s.URL != "" && !reOurs.MatchString(s.URL), s.Repo != "" && !strings.EqualFold(s.Repo, repo), s.URL == "" && !git:
		a.NotOurs = true
	case !reRef.MatchString(s.Ref):
		a.Ref = "HEAD"
	default:
		a.Ref = s.Ref
	}
}

func (s *scanner) claude() *Agent {
	dir := usage.AccountOf("claude").Dir
	a := &Agent{Agent: "claude-code", State: "missing", Bin: exe(s.in(".local", "bin", "claude"))}
	if !sys.IsDir(dir) && a.Bin == "" {
		return nil
	}
	var rec struct {
		Plugins map[string][]struct {
			Version string `json:"version"`
			Path    string `json:"installPath"`
		} `json:"plugins"`
	}
	t, ok := read(filepath.Join(dir, "plugins", "installed_plugins.json"))
	if !ok || (t != "" && json.Unmarshal([]byte(t), &rec) != nil) {
		a.State = "unknown"
		return a
	}
	mine := rec.Plugins[claudeName]
	if len(mine) == 0 {
		return a
	}
	var set struct {
		Enabled map[string]any `json:"enabledPlugins"`
	}
	if t, ok = read(filepath.Join(dir, "settings.json")); !ok || (t != "" && json.Unmarshal([]byte(t), &set) != nil) {
		a.State = "unknown"
		return a
	}
	if set.Enabled[claudeName] == true {
		a.State, a.Version = "installed", cleanVersion(mine[0].Version)
		if !numbered(a.Version) {
			a.Version = manifestIn(filepath.Join(dir, "plugins"), mine[0].Path, ".claude-plugin", "plugin.json")
		}
		var known map[string]struct {
			Source source `json:"source"`
		}
		t, _ = read(filepath.Join(dir, "plugins", "known_marketplaces.json"))
		_ = json.Unmarshal([]byte(t), &known)
		a.from(known[market].Source)
	}
	return a
}

func (s *scanner) codex() *Agent {
	dir := usage.AccountOf("codex").Dir
	if !sys.IsDir(dir) {
		return nil
	}
	a := &Agent{Agent: "codex", State: "missing"}
	cache := filepath.Join(dir, "plugins", "cache", market, "simpleterm")
	if !sys.IsDir(cache) {
		return a
	}
	a.State = "installed"
	es, _ := os.ReadDir(cache)
	for _, e := range es {
		// Codex can leave the folder of an older version behind.
		if v := e.Name(); e.IsDir() && reVersion.MatchString(v) && (a.Version == "" || newer(v, a.Version)) {
			a.Version = cleanVersion(v)
		}
	}
	if a.Version == "" {
		// No folder named by a version: the manifest in each.
		for _, e := range es {
			if v := manifestVersion(filepath.Join(cache, e.Name(), ".codex-plugin", "plugin.json")); e.IsDir() && reVersion.MatchString(v) && (a.Version == "" || newer(v, a.Version)) {
				a.Version = v
			}
		}
	}
	t, ok := read(filepath.Join(dir, "config.toml"))
	if !ok {
		return a
	}
	a.Untrusted = true
	const sep = "\x00"
	hooks := "hooks" + sep + "state" + sep + claudeName + ":"
	from := "marketplaces" + sep + market + sep
	m := toml(t)
	a.from(source{Kind: tomlStr(m[from+"source_type"]), URL: tomlStr(m[from+"source"]), Ref: tomlStr(m[from+"ref"])})
	a.Off = m["plugins"+sep+claudeName+sep+"enabled"] == "false"
	for k, v := range m {
		switch {
		case k == "features"+sep+"daemon_auto_start":
			a.DaemonOff = v == "false"
		case strings.HasPrefix(k, hooks) && strings.HasSuffix(k, sep+"trusted_hash") && tomlStr(v) != "" &&
			m[strings.TrimSuffix(k, "trusted_hash")+"enabled"] != "false":
			a.Untrusted = false
		}
	}
	return a
}

func (s *scanner) agy() *Agent {
	a := &Agent{Agent: "antigravity", State: "missing", Bin: exe(s.in(".local", "bin", "agy"))}
	if a.Bin == "" && !sys.IsDir(s.in(".gemini", "antigravity-cli")) {
		return nil
	}
	const name = "simpleterm-antigravity"
	manifest := s.in(".gemini", "config", "plugins", name, "plugin.json")
	if !sys.IsFile(manifest) {
		return a
	}
	a.State, a.Version = "installed", manifestVersion(manifest)
	return a
}

func (s *scanner) grok(claude *Agent) *Agent {
	dir := usage.AccountOf("grok").Dir
	a := &Agent{Agent: "grok-build", State: "missing", Bin: exe(s.in(".grok", "bin", "grok"))}
	if a.Bin == "" && !sys.IsFile(filepath.Join(dir, "config.toml")) {
		return nil
	}
	var reg struct {
		Repos json.RawMessage `json:"repos"`
	}
	t, ok := read(filepath.Join(dir, "installed-plugins", "registry.json"))
	if !ok || (t != "" && json.Unmarshal([]byte(t), &reg) != nil) {
		a.State = "unknown"
		return a
	}
	for _, raw := range members(reg.Repos) {
		var r struct {
			Plugins map[string]struct {
				Version string `json:"version"`
				Subdir  string `json:"subdir"`
			} `json:"plugins"`
			Path string `json:"path"`
			Kind struct {
				Type string `json:"type"`
				URL  string `json:"url"`
				Ref  string `json:"git_ref"`
			} `json:"kind"`
			// A plugin of a marketplace: its kind is the marketplace's copy here (measured, Grok 1.0.104).
			Market struct {
				URL string `json:"source_url_or_path"`
			} `json:"marketplace"`
		}
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		if p, has := r.Plugins["simpleterm"]; has {
			a.State, a.Version = "installed", cleanVersion(p.Version)
			a.from(source{Kind: r.Kind.Type, URL: cmp.Or(r.Market.URL, r.Kind.URL), Ref: r.Kind.Ref})
			if !numbered(a.Version) {
				// The entry names its folder and the plugin's place in it (measured, Grok 1.0.104).
				a.Version = manifestIn(filepath.Join(dir, "installed-plugins"), r.Path, filepath.FromSlash(p.Subdir), ".claude-plugin", "plugin.json")
			}
			break
		}
	}
	if a.State != "installed" && (claude == nil || claude.State == "missing") {
		return a
	}
	t, _ = read(filepath.Join(dir, "config.toml"))
	m := toml(t)
	if a.State == "installed" {
		for _, p := range tomlList(m["plugins\x00disabled"]) {
			a.Off = a.Off || p == "simpleterm"
		}
	} else if m["claude_compat\x00imported"] != "true" {
		a.State = claude.State
		if a.State == "installed" {
			a.Via, a.Version, a.Ref, a.NotOurs = "claude-code", claude.Version, claude.Ref, claude.NotOurs
		}
	}
	return a
}

// members are the values of a JSON object or array, in a fixed order.
func members(raw json.RawMessage) (out []json.RawMessage) {
	if json.Unmarshal(raw, &out) == nil {
		return out
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		out = append(out, m[k])
	}
	return out
}

func (s *scanner) opencode() *Agent {
	conf := s.in(".config", "opencode")
	a := &Agent{Agent: "opencode", State: "missing", Bin: exe(s.in(".opencode", "bin", "opencode"))}
	if a.Bin == "" && !sys.IsDir(conf) {
		return nil
	}
	spec, best := "", 0
	for _, f := range [...]string{"opencode.json", "opencode.jsonc"} {
		t, ok := read(filepath.Join(conf, f))
		if !ok {
			a.State = "unknown"
		}
		for _, m := range reSpec.FindAllStringSubmatch(strings.ReplaceAll(uncomment(t), "\\/", "/"), -1) {
			// Of several, one of ours, and of those the one that can move: the app replaces it.
			rank, ref := 3, m[3]
			if m[2] != repo {
				rank, ref = 1, ""
			} else if reHash.MatchString(ref) {
				rank = 2
			}
			if rank > best {
				spec, best, a.Ref, a.NotOurs = m[1], rank, ref, rank == 1
			}
		}
	}
	if spec == "" {
		if sys.IsFile(filepath.Join(conf, "plugins", "simpleterm", "index.js")) {
			a.State, a.Version = "installed", manifestVersion(filepath.Join(conf, "plugins", "simpleterm", "package.json"))
		}
		return a
	}
	a.State = "installed"
	// Its cache: a folder named by the spec, in it one numbered folder per install.
	dir := s.in(".cache", "opencode", "npm", "git-"+market+"-"+wire.Sha256(spec)[:12])
	last := -1
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if n, err := strconv.Atoi(e.Name()); err == nil {
			last = max(last, n)
		}
	}
	if last >= 0 {
		a.Version = manifestVersion(filepath.Join(dir, strconv.Itoa(last), "node_modules", "simpleterm-opencode", "package.json"))
	}
	return a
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

func (s *scanner) copilot() *Agent {
	dir := usage.AccountOf("copilot").Dir
	if !sys.IsDir(dir) {
		return nil
	}
	a := &Agent{Agent: "copilot-cli", State: "missing"}
	if m := filepath.Join(dir, "installed-plugins", market, copilotName, "plugin.json"); sys.IsFile(m) {
		a.State, a.Version = "installed", manifestVersion(m)
		var set struct {
			Enabled map[string]any `json:"enabledPlugins"`
			Markets map[string]struct {
				Source source `json:"source"`
			} `json:"extraKnownMarketplaces"`
		}
		t, _ := read(filepath.Join(dir, "settings.json"))
		if json.Unmarshal([]byte(uncomment(t)), &set) == nil {
			a.Off = set.Enabled[copilotName+"@"+market] == false
			a.from(set.Markets[market].Source)
		}
	}
	return a
}

// ScanHost looks at what is installed, with reads alone.
func ScanHost() Scan {
	s := &scanner{home: sys.Home()}
	s.st = s.in(".simpleterm")
	out := Scan{V: 1, Version: version.Version, Source: sys.IsDir(filepath.Join(s.st, "src", ".git")), Agents: []Agent{}, Conf: hook.Settings()}
	claude := s.claude()
	for _, a := range [...]*Agent{claude, s.codex(), s.agy(), s.grok(claude), s.opencode(), s.copilot()} {
		if a != nil {
			out.Agents = append(out.Agents, *a)
		}
	}
	return out
}
