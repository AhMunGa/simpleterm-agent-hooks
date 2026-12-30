package admin

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/setup"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
)

// Check is one thing that can be wrong. Fix is what to do, "" when it is fine.
type Check struct {
	ID    string `json:"id"`
	State string `json:"state"` // ok, warn or fail
	Why   string `json:"why,omitempty"`
	Fix   string `json:"fix,omitempty"`
}

// Doctor is the answer of doctor --json. It holds no key, address, host name, label, prompt
// or error text: a link is the first 8 characters of its id, as in the log, and paths below
// the home folder start with ~.
type Doctor struct {
	V       int             `json:"v"`
	Version string          `json:"version"`
	OS      string          `json:"os"`
	OK      bool            `json:"ok"`
	Checks  []Check         `json:"checks"`
	Links   []hook.LinkTest `json:"links"`
	Agents  []setup.Agent   `json:"agents"`
	Asks    []hook.AskState `json:"asks"`
	Tab     hook.TabState   `json:"tab"`
	Alerts  hook.AlertState `json:"alerts"`
	Conf    map[string]any  `json:"conf"`
}

func tilde(p string) string {
	if r, ok := strings.CutPrefix(p, sys.Home()); ok && p != "" {
		return "~" + r
	}
	return p
}

// Examine runs the checks. test says which links are also sent a test alert.
func Examine(test func(link string) bool) Doctor {
	s := setup.Status()
	d := Doctor{V: 1, Version: version.Version, OS: platform(), OK: true, Agents: s.Agents, Conf: hook.Settings()}
	for k := range d.Agents {
		d.Agents[k].Bin = tilde(d.Agents[k].Bin)
	}
	add := func(id, state, why, fix string) {
		d.Checks = append(d.Checks, Check{id, state, why, fix})
		d.OK = d.OK && state != "fail"
	}
	bin := installDir()
	cur, _ := current(bin)
	switch {
	case cur == "":
		add("binary", "fail", "not_installed", "hooks call "+tilde(filepath.Join(bin, pointer))+", which is not there: run the install command of the README")
	case cur != version.Version:
		add("binary", "warn", "other_version", "hooks run version "+cur+", this program is "+version.Version)
	default:
		add("binary", "ok", "", "")
	}
	if st, err := os.Stat(filepath.Join(sys.Home(), ".simpleterm")); err != nil {
		add("folder", "fail", "missing", "connect once with SimpleTerm, or link a device")
	} else if !sys.Windows && st.Mode().Perm()&0o077 != 0 {
		add("folder", "warn", "open_to_others", "chmod 700 ~/.simpleterm")
	} else {
		add("folder", "ok", "", "")
	}
	for _, a := range d.Agents {
		id := "agent." + a.Agent
		switch {
		case a.State == setup.Unknown:
			add(id, "warn", "unreadable", "")
		case s.On == nil || !*s.On:
			add(id, "warn", "not_set_up", "simpleterm-hook setup")
		case a.State == setup.Off && a.Why != "":
			add(id, "warn", strings.ReplaceAll(a.Why, "-", "_"), "simpleterm-hook setup")
		case a.State == setup.Off:
			add(id, "warn", "turned_off", "turn SimpleTerm's hooks on in this agent")
		case a.State != setup.On:
			add(id, "fail", strings.ReplaceAll(cmp.Or(a.Why, "missing"), "-", "_"), "simpleterm-hook setup")
		case a.Why != "":
			add(id, "warn", strings.ReplaceAll(a.Why, "-", "_"), "turn all of SimpleTerm's hooks on in this agent")
		default:
			add(id, "ok", "", "")
		}
	}
	if len(d.Agents) == 0 {
		add("agents", "warn", "none_found", "")
	}
	d.Links = hook.TestLinks(test)
	up := 0
	for _, l := range d.Links {
		if l.State == "ok" {
			up++
		}
	}
	switch {
	case len(d.Links) == 0:
		add("links", "fail", "none", "link this host in SimpleTerm")
	case up == 0:
		add("links", "fail", "none_answers", "open SimpleTerm and connect to this host")
	default:
		add("links", "ok", "", "")
	}
	// RHEL, AlmaLinux and Rocky Linux 10's tmux 3.3a-12 to 3.3a-14 can abort its server on
	// capture-pane, which the plugin skips there (the watch of Codex's plan picker).
	if nvr := tabid.TmuxCaptureRisk(); nvr != "" {
		add("tmux", "warn", "el10_capture_pane_crash", nvr+" can abort the tmux server, with every session in it, on capture-pane:"+
			" upgrade tmux past 3.3a-14.el10 (sudo dnf upgrade tmux); until then the plugin does not read tmux panes")
	}
	d.Asks, d.Tab, d.Alerts = hook.AskStates(usage.Agents), hook.Tab(), hook.Alerts()
	for _, a := range d.Asks {
		if a.Stopped {
			add("usage."+a.Agent, "warn", "stopped", "delete run/ask."+a.Agent+".off and run/ask."+a.Agent+".fail in ~/.simpleterm to ask again")
		} else if a.SignedOut {
			add("usage."+a.Agent, "warn", "signed_out", "sign in to this agent again")
		}
	}
	return d
}

// Print writes the checks for people.
func (d Doctor) Print() {
	fmt.Println("simpleterm-hook " + d.Version + " (" + d.OS + ")")
	for _, c := range d.Checks {
		l := fmt.Sprintf("%-5s %s", c.State, c.ID)
		if c.Why != "" {
			l += ": " + strings.ReplaceAll(c.Why, "_", " ")
		}
		if c.Fix != "" {
			l += " - " + c.Fix
		}
		fmt.Println(l)
	}
	for _, l := range d.Links {
		t := fmt.Sprintf("link  %s %s: %s", l.Link, l.Kind, l.State)
		if l.HTTP > 0 {
			t += fmt.Sprintf(" (HTTP %d, %d ms)", l.HTTP, l.MS)
		}
		if l.Test != "" {
			t += ", test alert: " + l.Test
		}
		fmt.Println(t)
	}
}
