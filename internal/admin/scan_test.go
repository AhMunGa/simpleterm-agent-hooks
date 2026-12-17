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
	spec := func(s string) string { return ".cache/opencode/npm/git-simpleterm-agent-hooks-" + wire.Sha256(s)[:12] }
	claude := map[string]string{
		".claude/plugins/installed_plugins.json": `{"plugins":{"` + key + `":[{"version":"0.12.0"}]}}`,
		".claude/settings.json":                  `{"enabledPlugins":{"` + key + `":true},"extraKnownMarketplaces":{"simpleterm-agent-hooks":{"source":{"ref":"release"}}}}`,
	}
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
		{"claude", "claude-code", claude, `{"agent":"claude-code","state":"installed","version":"0.12.0","channel":"release"}`},
		{"claude, turned off", "claude-code", and(claude, ".claude/settings.json", `{"enabledPlugins":{"`+key+`":false}}`), `{"agent":"claude-code","state":"missing"}`},
		{"claude, a broken file", "claude-code", and(claude, ".claude/plugins/installed_plugins.json", "{"), `{"agent":"claude-code","state":"unknown"}`},
		{"codex, an older folder left", "codex", map[string]string{codex + "0.9.2/": "", codex + "0.10.1/": "", codex + "tmp/": ""},
			`{"agent":"codex","state":"installed","version":"0.10.1","untrusted":true}`},
		{"codex, no version folder", "codex", map[string]string{codex + "tmp/": ""}, `{"agent":"codex","state":"installed","untrusted":true}`},
		{"codex, trusted, from main", "codex", map[string]string{codex + "0.12.0/": "",
			".codex/config.toml": "[marketplaces.simpleterm-agent-hooks]\nref = \"main\"\n[hooks.state.\"" + key + ":hooks/codex-hooks.json:stop:0:0\"]\ntrusted_hash = \"sha256:1\"\n"},
			`{"agent":"codex","state":"installed","version":"0.12.0","channel":"other"}`},
		{"codex without the plugin", "codex", map[string]string{".codex/": ""}, `{"agent":"codex","state":"missing"}`},
		{"codex, a folder named otherwise: its manifest", "codex", map[string]string{codex + "27352a2/.codex-plugin/plugin.json": `{"version":"0.16.0"}`},
			`{"agent":"codex","state":"installed","version":"0.16.0","untrusted":true}`},
		{"claude, a record without a version: the manifest it names", "claude-code", and(claude, ".claude/plugins/installed_plugins.json",
			`{"plugins":{"`+key+`":[{"version":"unknown","installPath":"$H/.claude/plugins/cache/simpleterm-agent-hooks/simpleterm/x"}]}}`,
			".claude/plugins/cache/simpleterm-agent-hooks/simpleterm/x/.claude-plugin/plugin.json", `{"version":"0.16.0"}`),
			`{"agent":"claude-code","state":"installed","version":"0.16.0","channel":"release"}`},
		{"claude, a record naming a folder elsewhere: not read", "claude-code", and(claude, ".claude/plugins/installed_plugins.json",
			`{"plugins":{"`+key+`":[{"installPath":"$H/elsewhere"}]}}`, "elsewhere/.claude-plugin/plugin.json", `{"version":"0.16.0"}`),
			`{"agent":"claude-code","state":"installed","channel":"release"}`},
		{"agy", "antigravity", map[string]string{".gemini/antigravity-cli/": "", ".gemini/config/plugins/simpleterm-antigravity/plugin.json": `{"version":"0.12.0"}`,
			".simpleterm/src/.git/HEAD": "ref: refs/heads/release\n"}, `{"agent":"antigravity","state":"installed","version":"0.12.0","channel":"release"}`},
		{"agy, a detached checkout", "antigravity", map[string]string{".gemini/antigravity-cli/": "", ".gemini/config/plugins/simpleterm-antigravity/plugin.json": `{"version":"0.12.0"}`,
			".simpleterm/src/.git/HEAD": "27352a2e0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c\n"}, `{"agent":"antigravity","state":"installed","version":"0.12.0","channel":"other"}`},
		{"grok's own, a marketplace entry without a version: the manifest in its folder", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json":                                   `{"repos":{"x":{"kind":{"type":"Marketplace"},"path":"$H/.grok/installed-plugins/x","plugins":{"simpleterm":{"subdir":"plugins/simpleterm"}}}}}`,
			".grok/installed-plugins/x/plugins/simpleterm/.claude-plugin/plugin.json": `{"version":"0.16.0"}`},
			`{"agent":"grok-build","state":"installed","version":"0.16.0"}`},
		{"grok's own, a subdir that leaves its folder: not read", "grok-build", map[string]string{".grok/config.toml": "",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"Git"},"path":"$H/.grok/installed-plugins/x","plugins":{"simpleterm":{"subdir":"../../../y"}}}}}`,
			"y/.claude-plugin/plugin.json":          `{"version":"0.16.0"}`},
			`{"agent":"grok-build","state":"installed","channel":"other"}`},
		{"agy, the old folder of the docs: its manifest", "antigravity", map[string]string{".gemini/antigravity-cli/plugins/simpleterm-antigravity/plugin.json": `{"version":"0.12.0"}`},
			`{"agent":"antigravity","state":"installed","version":"0.12.0"}`},
		{"opencode, a copy in its plugins folder: its package", "opencode", map[string]string{".config/opencode/plugins/simpleterm/index.js": "",
			".config/opencode/plugins/simpleterm/package.json": `{"version":"0.16.0"}`}, `{"agent":"opencode","state":"installed","version":"0.16.0"}`},
		{"grok through Claude Code", "grok-build", and(claude, ".grok/config.toml", ""), `{"agent":"grok-build","state":"installed","via":"claude-code","version":"0.12.0","channel":"release"}`},
		{"grok's own, turned off", "grok-build", map[string]string{".grok/config.toml": "[plugins]\ndisabled = [\"simpleterm\"]\n",
			".grok/installed-plugins/registry.json": `{"repos":{"x":{"kind":{"type":"git","git_ref":"release"},"plugins":{"simpleterm":{"version":"0.12.0"}}}}}`},
			`{"agent":"grok-build","state":"installed","version":"0.12.0","channel":"release","off":true}`},
		{"opencode", "opencode", map[string]string{".config/opencode/opencode.json": `{"plugin":["` + specRelease + `"]}`,
			spec(specRelease) + "/2/node_modules/simpleterm-opencode/package.json":  `{"version":"0.11.0"}`,
			spec(specRelease) + "/10/node_modules/simpleterm-opencode/package.json": `{"version":"0.12.0"}`},
			`{"agent":"opencode","state":"installed","version":"0.12.0","channel":"release"}`},
		{"opencode, only in a comment", "opencode", map[string]string{".config/opencode/opencode.jsonc": "{\n// \"" + specRelease + "\"\n}"}, `{"agent":"opencode","state":"missing"}`},
		{"copilot, turned off", "copilot-cli", map[string]string{copilot: `{"version":"0.12.0"}`, ".copilot/settings.json": `{"enabledPlugins":{"simpleterm-copilot@simpleterm-agent-hooks":false},
			"extraKnownMarketplaces":{"simpleterm-agent-hooks":{"source":{"ref":"release"}}}}`}, `{"agent":"copilot-cli","state":"installed","version":"0.12.0","channel":"release","off":true}`},
		{"copilot, a direct install", "copilot-cli", map[string]string{".copilot/installed-plugins/_direct/AhMunGa--simpleterm-agent-hooks--plugins-copilot-1/plugin.json": `{"version":"0.10.0"}`},
			`{"agent":"copilot-cli","state":"installed","version":"0.10.0","channel":"other","direct":true}`},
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
