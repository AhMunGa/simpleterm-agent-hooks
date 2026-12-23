package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// takeOld runs the commands that take an agent's old plugin away.
func (h *host) takeOld(a agent) error {
	cmds := a.old(h)
	if len(cmds) == 0 {
		return nil
	}
	var last error
	for _, c := range cmds {
		if err := h.run(a, c...); err != nil {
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
	dir := filepath.Join(h.accountDir("claude"), "plugins")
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
	m, _ := c.config(h)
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
	settings(filepath.Join(h.accountDir("copilot"), "settings.json"), &s)
	if s.Enabled[oldCopilot] == true || s.Markets[oldMarket] != nil {
		return [][]string{{"plugin", "marketplace", "remove", oldMarket, "--force"}}
	}
	return nil
}

func (g grok) old(h *host) [][]string {
	t, _, _ := read(filepath.Join(h.accountDir("grok"), "installed-plugins", "registry.json"))
	if strings.Contains(t, `"simpleterm"`) {
		return [][]string{{"plugin", "uninstall", "simpleterm", "--confirm"}}
	}
	return nil
}

func (o openCode) old(h *host) (cmds [][]string) {
	for _, f := range [...]string{"opencode.json", "opencode.jsonc"} {
		t, _, _ := read(filepath.Join(o.conf(h), f))
		for _, m := range reOldSpec.FindAllStringSubmatch(strings.ReplaceAll(uncomment(t), "\\/", "/"), -1) {
			cmds = append(cmds, []string{"plugin", "remove", m[1]})
		}
	}
	return cmds
}
