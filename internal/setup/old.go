package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The plugins that SimpleTerm had each agent install itself until 0.19: setup takes them away once ours
// is there, by the agents' own commands. This file goes before the first public release, when the
// developer's own servers have none left.

const (
	oldMarket  = "simpleterm-agent-hooks"
	oldName    = "simpleterm@" + oldMarket
	oldCopilot = "simpleterm-copilot@" + oldMarket
)

var reOldSpec = regexp.MustCompile(`"(github:[0-9A-Za-z-]{1,39}/simpleterm-agent-hooks#[0-9A-Za-z][0-9A-Za-z._/-]{0,99}::path:plugins/opencode)"`)

// takeOldOf takes the old plugin away where the agent's commands work: in the folder that this process's
// environment names.
func (h *host) takeOldOf(p *place) error {
	if !samePath(p.dir, p.agent.dir(h)) {
		return nil
	}
	return h.takeOld(p.agent)
}

// takeOld runs the commands that take an agent's old plugin away.
func (h *host) takeOld(a agent) error {
	cmds := a.old(h)
	if len(cmds) == 0 {
		return nil
	}
	var last error
	for _, c := range cmds {
		if err := h.run(a, nil, c...); err != nil {
			last = err
		}
	}
	if len(a.old(h)) == 0 {
		return nil
	}
	if last == errNoCommand {
		return last
	}
	return errOldPlugin
}

// oldRest removes what the old installation kept in ~/.simpleterm.
func (h *host) oldRest() {
	if src := filepath.Join(h.st, "src"); hasDir(filepath.Join(src, "plugins")) {
		_ = os.RemoveAll(src)
	}
	_ = os.Remove(filepath.Join(h.st, "reinstall"))
}

func hasDir(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.IsDir()
}

func (c claude) old(h *host) (cmds [][]string) {
	dir := filepath.Join(c.dir(h), "plugins")
	var rec struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	settings(filepath.Join(dir, "installed_plugins.json"), &rec)
	if rec.Plugins[oldName] != nil {
		cmds = append(cmds, []string{"plugin", "uninstall", oldName})
	}
	var known map[string]json.RawMessage
	settings(filepath.Join(dir, "known_marketplaces.json"), &known)
	if known[oldMarket] != nil {
		cmds = append(cmds, []string{"plugin", "marketplace", "remove", oldMarket})
	}
	return cmds
}

func (c codex) old(h *host) (cmds [][]string) {
	t, _, _ := read(filepath.Join(c.dir(h), "config.toml"))
	m := toml(t)
	if m["plugins"+sep+oldName+sep+"enabled"] != "" {
		cmds = append(cmds, []string{"plugin", "remove", oldName})
	}
	if m["marketplaces"+sep+oldMarket+sep+"source"] != "" {
		cmds = append(cmds, []string{"plugin", "marketplace", "remove", oldMarket})
	}
	return cmds
}

func (c copilot) old(h *host) [][]string {
	var s struct {
		Enabled map[string]any             `json:"enabledPlugins"`
		Markets map[string]json.RawMessage `json:"extraKnownMarketplaces"`
	}
	settings(filepath.Join(c.dir(h), "settings.json"), &s)
	if s.Enabled[oldCopilot] == true || s.Markets[oldMarket] != nil {
		return [][]string{{"plugin", "marketplace", "remove", oldMarket, "--force"}}
	}
	return nil
}

func (g grok) old(h *host) [][]string {
	t, _, _ := read(filepath.Join(g.dir(h), "installed-plugins", "registry.json"))
	if strings.Contains(t, `"simpleterm"`) {
		return [][]string{{"plugin", "uninstall", "simpleterm", "--confirm"}}
	}
	return nil
}

func (o openCode) old(h *host) (cmds [][]string) {
	for _, f := range [...]string{"opencode.json", "opencode.jsonc"} {
		t, _, _ := read(filepath.Join(o.dir(h), f))
		for _, m := range reOldSpec.FindAllStringSubmatch(strings.ReplaceAll(uncomment(t), "\\/", "/"), -1) {
			cmds = append(cmds, []string{"plugin", "remove", m[1]})
		}
	}
	return cmds
}

// wasOurs: agy plugin install copied the old plugin to the folder that setup uses. Its hooks are the
// files of our releases, its plugin.json is told by the version it names.
func (g agy) wasOurs(rel, text string) bool {
	if strings.HasSuffix(rel, "/plugin.json") {
		var v struct{ Name, Version string }
		return json.Unmarshal([]byte(text), &v) == nil && v.Name == agyName && v.Version != ""
	}
	return slices.Contains(oldAgyHooks, wire.Sha256(text))
}

var oldAgyHooks = []string{
	"186f53f24c6b31e43cd63c24cbf065d9c5e611bad77f01436e508a133ba15a68",
	"2c1de390aa6c7573863c1c1d22b3a316fe9cc57c3fe88c1dba68a9b937d5bd31",
	"55a5fda0d3f10dc33d4e25a32c2b713fdd77fb511bfa4e824ffaf9559b9a1997",
	"be6bad111306c60a38418cd2d5d465a1708a589edefd4cee661adcbd2c715550",
	"f2a64f33527705d11f1a770a7c9881aaa2af54267ad82725bd6a5313a031f9e8",
}
