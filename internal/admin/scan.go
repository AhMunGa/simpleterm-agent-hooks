// Package admin is what people and the SimpleTerm app ask the program itself: what is
// installed (scan), whether alerts get through (doctor), and updates of the program.
package admin

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
	market      = "simpleterm-agent-hooks"
	claudeName  = "simpleterm@" + market
	copilotName = "simpleterm-copilot"
	specMain    = "github:AhMunGa/simpleterm-agent-hooks#main::path:plugins/opencode"
	specRelease = "github:AhMunGa/simpleterm-agent-hooks#release::path:plugins/opencode"
	maxRead     = 1 << 20
)

// Agent is one agent of the scan (SimpleTerm if/hook-binary#scan).
type Agent struct {
	Agent     string `json:"agent"`
	State     string `json:"state"` // installed, missing or unknown
	Via       string `json:"via,omitempty"`
	Version   string `json:"version,omitempty"`
	Channel   string `json:"channel,omitempty"` // release or other, "" unknown
	Bin       string `json:"bin,omitempty"`
	Off       bool   `json:"off,omitempty"`
	Direct    bool   `json:"direct,omitempty"`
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

func channel(ref string, has bool) string {
	switch {
	case !has:
		return ""
	case ref == "release":
		return "release"
	}
	return "other"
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

type marketplaces map[string]struct {
	Source struct {
		Ref string `json:"ref"`
	} `json:"source"`
}

func (m marketplaces) channel() string {
	e, ok := m[market]
	return channel(e.Source.Ref, ok)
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
		Markets marketplaces   `json:"extraKnownMarketplaces"`
	}
	if t, ok = read(filepath.Join(dir, "settings.json")); !ok || (t != "" && json.Unmarshal([]byte(t), &set) != nil) {
		a.State = "unknown"
		return a
	}
	if set.Enabled[claudeName] == true {
		a.State, a.Version, a.Channel = "installed", cleanVersion(mine[0].Version), set.Markets.channel()
		if !numbered(a.Version) {
			a.Version = manifestIn(filepath.Join(dir, "plugins"), mine[0].Path, ".claude-plugin", "plugin.json")
		}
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
	m := toml(t)
	for k, v := range m {
		switch {
		case k == "features"+sep+"daemon_auto_start":
			a.DaemonOff = v == "false"
		case strings.HasPrefix(k, "marketplaces"+sep+market+sep) && a.Channel == "":
			a.Channel = "other"
		case strings.HasPrefix(k, hooks) && strings.HasSuffix(k, sep+"trusted_hash") && tomlStr(v) != "" &&
			m[strings.TrimSuffix(k, "trusted_hash")+"enabled"] != "false":
			a.Untrusted = false
		}
	}
	if tomlStr(m["marketplaces"+sep+market+sep+"ref"]) == "release" {
		a.Channel = "release"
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
	old := s.in(".gemini", "antigravity-cli", "plugins", name)
	if !sys.IsFile(manifest) && !sys.IsDir(old) {
		return a
	}
	a.State, a.Version = "installed", manifestVersion(manifest)
	if a.Version == "" {
		a.Version = manifestVersion(filepath.Join(old, "plugin.json"))
	}
	if t, _ := sys.Head(filepath.Join(s.st, "src", ".git", "HEAD"), 4096); t != "" {
		ref, _ := strings.CutPrefix(strings.TrimSpace(t), "ref: refs/heads/")
		a.Channel = channel(ref, true)
	}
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
			Kind struct {
				Type string `json:"type"`
				Ref  string `json:"git_ref"`
			} `json:"kind"`
			Path string `json:"path"`
		}
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		if p, has := r.Plugins["simpleterm"]; has {
			a.State, a.Version, a.Channel = "installed", cleanVersion(p.Version), channel(r.Kind.Ref, strings.EqualFold(r.Kind.Type, "git"))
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
			a.Via, a.Version, a.Channel = "claude-code", claude.Version, claude.Channel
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
	spec := ""
	for _, f := range [...]string{"opencode.json", "opencode.jsonc"} {
		t, ok := read(filepath.Join(conf, f))
		if !ok {
			a.State = "unknown"
		}
		t = strings.ReplaceAll(uncomment(t), "\\/", "/")
		if strings.Contains(t, "\""+specRelease+"\"") {
			spec = specRelease
		} else if spec == "" && strings.Contains(t, "\""+specMain+"\"") {
			spec = specMain
		}
	}
	if spec == "" {
		if sys.IsFile(filepath.Join(conf, "plugins", "simpleterm", "index.js")) {
			a.State, a.Version = "installed", manifestVersion(filepath.Join(conf, "plugins", "simpleterm", "package.json"))
		}
		return a
	}
	a.State, a.Channel = "installed", channel(map[string]string{specRelease: "release"}[spec], true)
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
			Markets marketplaces   `json:"extraKnownMarketplaces"`
		}
		t, _ := read(filepath.Join(dir, "settings.json"))
		if json.Unmarshal([]byte(uncomment(t)), &set) == nil {
			a.Channel, a.Off = set.Markets.channel(), set.Enabled[copilotName+"@"+market] == false
		}
		return a
	}
	es, _ := os.ReadDir(filepath.Join(dir, "installed-plugins", "_direct"))
	for _, e := range es {
		m := filepath.Join(dir, "installed-plugins", "_direct", e.Name(), "plugin.json")
		if !strings.HasPrefix(e.Name(), "AhMunGa--simpleterm-agent-hooks--plugins-copilot-") || !sys.IsFile(m) {
			continue
		}
		a.State, a.Version, a.Direct, a.Channel = "installed", manifestVersion(m), true, "other"
		var conf struct {
			Installed []struct {
				Name    string `json:"name"`
				Market  string `json:"marketplace"`
				Enabled *bool  `json:"enabled"`
			} `json:"installedPlugins"`
		}
		t, _ := read(filepath.Join(dir, "config.json"))
		_ = json.Unmarshal([]byte(uncomment(t)), &conf)
		for _, p := range conf.Installed {
			a.Off = a.Off || (p.Name == copilotName && p.Market == "" && p.Enabled != nil && !*p.Enabled)
		}
		break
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
