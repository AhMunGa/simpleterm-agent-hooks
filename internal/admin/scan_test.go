package admin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What scan says of an agent is what the app shows: each case is a home folder and the
// agent's line.
func TestScan(t *testing.T) {
	const key = "simpleterm@simpleterm-agent-hooks"
	const hash = "8932093b488c8440e1419a9dc914436ebf0ed5a7"
	pkg := func(ref string) string {
		return "github:AhMunGa/simpleterm-agent-hooks#" + ref + "::path:plugins/opencode"
	}
	fork := func(ref string) string { return strings.Replace(pkg(ref), "AhMunGa", "me", 1) }
	spec := func(s string) string { return ".cache/opencode/npm/git-simpleterm-agent-hooks-" + wire.Sha256(s)[:12] }
	claude := map[string]string{
		".claude/plugins/installed_plugins.json": `{"plugins":{"` + key + `":[{"version":"0.12.0"}]}}`,
		".claude/settings.json":                  `{"enabledPlugins":{"` + key + `":true}}`,
	}
	known := func(source string) string { return `{"simpleterm-agent-hooks":{"source":` + source + `}}` }
	and := func(m map[string]string, more ...string) map[string]string {
		out := map[string]string{}
		for k, v := range m {
			out[k] = v
		}
		for k := 0; k < len(more); k += 2 {
			out[more[k]] = more[k+1]
		}
		return out
	}
	codex := ".codex/plugins/cache/simpleterm-agent-hooks/simpleterm/"
	copilot := ".copilot/installed-plugins/simpleterm-agent-hooks/simpleterm-copilot/plugin.json"
	for _, c := range []struct {
		name, agent string
		files       map[string]string // a name that ends with / is a folder
		want        string
	}{
		{"claude", "claude-code", claude, `{"agent":"claude-code","state":"installed","version":"0.12.0"}`},
		{"claude, at a commit", "claude-code", and(claude, ".claude/plugins/known_marketplaces.json", known(`{"source":"git","url":"https://github.com/AhMunGa/simpleterm-agent-hooks.git","ref":"`+hash+`"}`)),
			`{"agent":"claude-code","state":"installed","version":"0.12.0","ref":"` + hash + `"}`},
		{"claude, no ref named: the default branch", "claude-code", and(claude, ".claude/plugins/known_marketplaces.json", known(`{"source":"github","repo":"AhMunGa/simpleterm-agent-hooks"}`)),
			`{"agent":"claude-code","state":"installed","version":"0.12.0","ref":"HEAD"}`},
		{"claude, a folder: not ours", "claude-code", and(claude, ".claude/plugins/known_marketplaces.json", known(`{"source":"directory","path":"/w/hooks"}`)),
			`{"agent":"claude-code","state":"installed","version":"0.12.0","not_ours":true}`},
		{"claude, a fork on a branch: not ours", "claude-code", and(claude, ".claude/plugins/known_marketplaces.json", known(`{"source":"git","url":"https://github.com/me/simpleterm-agent-hooks.git","ref":"main"}`)),
			`{"agent":"claude-code","state":"installed","version":"0.12.0","not_ours":true}`},
		{"claude, a fork by its short name: not ours", "claude-code", and(claude, ".claude/plugins/known_marketplaces.json", known(`{"source":"github","repo":"me/simpleterm-agent-hooks"}`)),
			`{"agent":"claude-code","state":"installed","version":"0.12.0","not_ours":true}`},
		{"claude, turned off", "claude-code", and(claude, ".claude/settings.json", `{"enabledPlugins":{"`+key+`":false}}`), `{"agent":"claude-code","state":"missing"}`},
		{"claude, a broken file", "claude-code", and(claude, ".claude/plugins/installed_plugins.json", "{"), `{"agent":"claude-code","state":"unknown"}`},
		{"codex, an older folder left", "codex", map[string]string{codex + "0.9.2/": "", codex + "0.10.1/": "", codex + "tmp/": ""},
			`{"agent":"codex","state":"installed","version":"0.10.1","untrusted":true}`},
		{"codex, no version folder", "codex", map[string]string{codex + "tmp/": ""}, `{"agent":"codex","state":"installed","untrusted":true}`},
		{"codex, trusted, at a commit", "codex", map[string]string{codex + "0.12.0/": "",
			".codex/config.toml": "[marketplaces.simpleterm-agent-hooks]\nsource_type = \"git\"\nsource = \"https://github.com/AhMunGa/simpleterm-agent-hooks.git\"\nref = \"" + hash + "\"\n[hooks.state.\"" + key + ":hooks/codex-hooks.json:stop:0:0\"]\ntrusted_hash = \"sha256:1\"\n"},
			`{"agent":"codex","state":"installed","version":"0.12.0","ref":"` + hash + `"}`},
		{"codex, turned off, on a branch", "codex", map[string]string{codex + "0.12.0/": "",
			".codex/config.toml": "[marketplaces.simpleterm-agent-hooks]\nsource_type = \"git\"\nsource = \"https://github.com/AhMunGa/simpleterm-agent-hooks.git\"\nref = \"release\"\n[plugins.\"" + key + "\"]\nenabled = false\n"},
			`{"agent":"codex","state":"installed","version":"0.12.0","ref":"release","off":true,"untrusted":true}`},
		{"codex, a fork: not ours", "codex", map[string]string{codex + "0.12.0/": "",
			".codex/config.toml": "[marketplaces.simpleterm-agent-hooks]\nsource_type = \"git\"\nsource = \"https://github.com/me/simpleterm-agent-hooks.git\"\nref = \"" + hash + "\"\n"},
			`{"agent":"codex","state":"installed","version":"0.12.0","not_ours":true,"untrusted":true}`},
		{"codex, a marketplace in a folder: not ours", "codex", map[string]string{codex + "0.12.0/": "",
			".codex/config.toml": "[marketplaces.simpleterm-agent-hooks]\nsource_type = \"local\"\nsource = \"/w/hooks\"\n"},
			`{"agent":"codex","state":"installed","version":"0.12.0","not_ours":true,"untrusted":true}`},
		{"codex without the plugin", "codex", map[string]string{".codex/": ""}, `{"agent":"codex","state":"missing"}`},
		{"codex, a folder named otherwise: its manifest", "codex", map[string]string{codex + "27352a2/.codex-plugin/plugin.json": `{"version":"0.16.0"}`},
			`{"agent":"codex","state":"installed","version":"0.16.0","untrusted":true}`},
		{"claude, a record without a version: the manifest it names", "claude-code", and(claude, ".claude/plugins/installed_plugins.json",
			`{"plugins":{"`+key+`":[{"version":"unknown","installPath":"$H/.claude/plugins/cache/simpleterm-agent-hooks/simpleterm/x"}]}}`,
			".claude/plugins/cache/simpleterm-agent-hooks/simpleterm/x/.claude-plugin/plugin.json", `{"version":"0.16.0"}`),
			`{"agent":"claude-code","state":"installed","version":"0.16.0"}`},
		{"claude, a record naming a folder elsewhere: not read", "claude-code", and(claude, ".claude/plugins/installed_plugins.json",
			`{"plugins":{"`+key+`":[{"installPath":"$H/elsewhere"}]}}`, "elsewhere/.claude-plugin/plugin.json", `{"version":"0.16.0"}`),
			`{"agent":"claude-code","state":"installed"}`},
		{"agy", "antigravity", map[string]string{".gemini/antigravity-cli/": "", ".gemini/config/plugins/simpleterm-antigravity/plugin.json": `{"version":"0.12.0"}`},
			`{"agent":"antigravity","state":"installed","version":"0.12.0"}`},
		{"grok's own, a marketplace entry without a version: the manifest in its folder", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json":                                   `{"repos":{"x":{"kind":{"type":"Local","source_path":"/x"},"marketplace":{"source_url_or_path":"https://github.com/AhMunGa/simpleterm-agent-hooks"},"path":"$H/.grok/installed-plugins/x","plugins":{"simpleterm":{"subdir":"plugins/simpleterm"}}}}}`,
			".grok/installed-plugins/x/plugins/simpleterm/.claude-plugin/plugin.json": `{"version":"0.16.0"}`},
			`{"agent":"grok-build","state":"installed","version":"0.16.0","ref":"HEAD"}`},
		{"grok's own, a fork's marketplace: not ours", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"Local","source_path":"/x"},"marketplace":{"source_url_or_path":"https://github.com/me/simpleterm-agent-hooks"},"plugins":{"simpleterm":{"version":"0.12.0"}}}}}`},
			`{"agent":"grok-build","state":"installed","version":"0.12.0","not_ours":true}`},
		{"grok's own, a folder: not ours", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"Local","source_path":"/w/hooks"},"plugins":{"simpleterm":{"version":"0.12.0"}}}}}`},
			`{"agent":"grok-build","state":"installed","version":"0.12.0","not_ours":true}`},
		{"grok's own, a subdir that leaves its folder: not read", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"Git","url":"https://github.com/AhMunGa/simpleterm-agent-hooks"},"path":"$H/.grok/installed-plugins/x","plugins":{"simpleterm":{"subdir":"../../../y"}}}}}`,
			"y/.claude-plugin/plugin.json":          `{"version":"0.16.0"}`},
			`{"agent":"grok-build","state":"installed","ref":"HEAD"}`},
		{"agy, a plugin in the folder of an earlier build's docs: not one", "antigravity", map[string]string{".gemini/antigravity-cli/plugins/simpleterm-antigravity/plugin.json": `{"version":"0.12.0"}`},
			`{"agent":"antigravity","state":"missing"}`},
		{"opencode, a copy in its plugins folder: its package", "opencode", map[string]string{".config/opencode/plugins/simpleterm/index.js": "",
			".config/opencode/plugins/simpleterm/package.json": `{"version":"0.16.0"}`}, `{"agent":"opencode","state":"installed","version":"0.16.0"}`},
		{"grok through Claude Code", "grok-build", and(claude, ".grok/config.toml", "", ".claude/plugins/known_marketplaces.json", known(`{"source":"git","url":"git@github.com:AhMunGa/simpleterm-agent-hooks.git","ref":"v0.17.0"}`)),
			`{"agent":"grok-build","state":"installed","via":"claude-code","version":"0.12.0","ref":"v0.17.0"}`},
		{"grok through Claude Code's fork: not ours", "grok-build", and(claude, ".grok/config.toml", "", ".claude/plugins/known_marketplaces.json", known(`{"source":"github","repo":"me/simpleterm-agent-hooks"}`)),
			`{"agent":"grok-build","state":"installed","via":"claude-code","version":"0.12.0","not_ours":true}`},
		{"grok's own, turned off", "grok-build", map[string]string{".grok/config.toml": "[plugins]\ndisabled = [\"simpleterm\"]\n",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"Git","url":"https://github.com/AhMunGa/simpleterm-agent-hooks","git_ref":"release"},"plugins":{"simpleterm":{"version":"0.12.0"}}}}}`},
			`{"agent":"grok-build","state":"installed","version":"0.12.0","ref":"release","off":true}`},
		{"opencode, at a commit", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + pkg(hash) + `"]}`,
			spec(pkg(hash)) + "/2/node_modules/simpleterm-opencode/package.json":      `{"version":"0.11.0"}`,
			spec(pkg(hash)) + "/10/node_modules/simpleterm-opencode/package.json":     `{"version":"0.12.0"}`,
			spec(pkg("release")) + "/1/node_modules/simpleterm-opencode/package.json": `{"version":"0.9.0"}`},
			`{"agent":"opencode","state":"installed","version":"0.12.0","ref":"` + hash + `"}`},
		{"opencode, a commit and a branch: the one that moves", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + pkg(hash) + `","` + pkg("release") + `"]}`,
			spec(pkg("release")) + "/1/node_modules/simpleterm-opencode/package.json": `{"version":"0.9.0"}`},
			`{"agent":"opencode","state":"installed","version":"0.9.0","ref":"release"}`},
		{"opencode, a fork: not ours", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + fork("main") + `"]}`,
			spec(fork("main")) + "/1/node_modules/simpleterm-opencode/package.json": `{"version":"0.9.0"}`},
			`{"agent":"opencode","state":"installed","version":"0.9.0","not_ours":true}`},
		{"opencode, a fork and ours: ours", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + fork("main") + `","` + pkg(hash) + `"]}`},
			`{"agent":"opencode","state":"installed","ref":"` + hash + `"}`},
		{"opencode, a ref that is no plain word: not read", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + pkg("a$(b)") + `"]}`},
			`{"agent":"opencode","state":"missing"}`},
		{"opencode, only in a comment", "opencode", map[string]string{".config/opencode/opencode.jsonc": "{\n// \"" + pkg(hash) + "\"\n}"}, `{"agent":"opencode","state":"missing"}`},
		{"copilot, turned off", "copilot-cli", map[string]string{copilot: `{"version":"0.12.0"}`, ".copilot/settings.json": `{"enabledPlugins":{"simpleterm-copilot@simpleterm-agent-hooks":false},
			"extraKnownMarketplaces":{"simpleterm-agent-hooks":{"source":{"source":"git","url":"https://github.com/AhMunGa/simpleterm-agent-hooks","ref":"` + hash + `"}}}}`}, `{"agent":"copilot-cli","state":"installed","version":"0.12.0","ref":"` + hash + `","off":true}`},
		{"copilot, a fork: not ours", "copilot-cli", map[string]string{copilot: `{"version":"0.12.0"}`, ".copilot/settings.json": `{"extraKnownMarketplaces":{"simpleterm-agent-hooks":{"source":{"source":"github","repo":"me/simpleterm-agent-hooks","ref":"` + hash + `"}}}}`},
			`{"agent":"copilot-cli","state":"installed","version":"0.12.0","not_ours":true}`},
		{"copilot, a direct install: not read", "copilot-cli", map[string]string{".copilot/installed-plugins/_direct/AhMunGa--simpleterm-agent-hooks--plugins-copilot-1/plugin.json": `{"version":"0.10.0"}`},
			`{"agent":"copilot-cli","state":"missing"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := t.TempDir()
			t.Setenv("HOME", h)
			t.Setenv("USERPROFILE", h)
			for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "COPILOT_HOME", "GROK_HOME"} {
				t.Setenv(k, "")
			}
			for f, s := range c.files {
				p := filepath.Join(h, filepath.FromSlash(f))
				if f[len(f)-1] == '/' {
					if err := os.MkdirAll(p, 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				// $H: the home folder, as a record names it.
				s = strings.ReplaceAll(s, "$H", strings.ReplaceAll(h, "\\", "\\\\"))
				if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := "none"
			for _, a := range ScanHost().Agents {
				if a.Agent == c.agent {
					b, _ := json.Marshal(a)
					got = string(b)
				}
			}
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// This repository's address in the forms people and the agents write it, and what only looks
// like it.
func TestFrom(t *testing.T) {
	const ours = "AhMunGa/simpleterm-agent-hooks"
	for _, s := range []string{
		"https://github.com/" + ours, "https://github.com/" + ours + ".git", "https://github.com/ahmunga/simpleterm-agent-hooks/",
		"https://me:key@github.com/" + ours + ".git", "git@github.com:" + ours + ".git", "ssh://git@github.com/" + ours,
	} {
		var a Agent
		if a.from(source{Kind: "git", URL: s}); a.NotOurs || a.Ref != "HEAD" {
			t.Errorf("%s: %+v", s, a)
		}
	}
	for _, s := range []string{
		"https://github.com/me/simpleterm-agent-hooks", "https://github.com/" + ours + "-2", "https://github.com/x/" + ours,
		"https://github.com.example.com/" + ours, "https://example.com/github.com/" + ours, "https://gitlab.com/" + ours,
		"https://example.com/@github.com/" + ours, "file:///w/" + ours, ours, "/w/hooks",
	} {
		var a Agent
		if a.from(source{Kind: "git", URL: s, Ref: "main"}); !a.NotOurs || a.Ref != "" {
			t.Errorf("%s: %+v", s, a)
		}
	}
	for _, c := range []struct {
		s    source
		want Agent
	}{
		{source{}, Agent{}},
		{source{Kind: "git", Ref: "main"}, Agent{Ref: "main"}},
		{source{Kind: "Local"}, Agent{NotOurs: true}},
	} {
		var a Agent
		if a.from(c.s); a != c.want {
			t.Errorf("%+v: %+v", c.s, a)
		}
	}
}
