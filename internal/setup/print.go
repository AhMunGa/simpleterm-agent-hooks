package setup

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

var names = map[string]string{"claude-code": "Claude Code", "codex": "Codex", "antigravity": "Antigravity CLI",
	"grok-build": "Grok Build", "opencode": "OpenCode", "copilot-cli": "Copilot CLI"}

// says are the codes of why in words, for people.
var says = map[string]string{
	"not-ours":       "something of yours has SimpleTerm's name there, and is left as it is",
	"no-command":     "its command was not found: run this in a shell where it starts",
	"command-failed": "its own command did not take the plugin",
	"old-plugin":     "the SimpleTerm plugin of before is still installed: remove it in the agent, then run setup again",
	"not-approved":   "it does not run SimpleTerm's hooks: look at /hooks in it",
	"incomplete":     "not all of it is there: run simpleterm-hook setup",
	"partly-off":     "you turned some of its hooks off in the agent",
	"symlink":        "a symbolic link is in the place of a file",
	"not-a-file":     "a folder is in the place of a file",
	"not-own":        "a file there is another user's",
	"permission":     "no permission to write there",
	"no-space":       "the disk is full",
	"read-only":      "the disk is read-only",
	"busy":           "another setup is running",
	"failed":         "a file could not be read or written",
	"no-home":        "there is no home folder",
	"bad-agent":      "that is no coding agent it knows",
	offHere:          "SimpleTerm is off here: run simpleterm-hook setup first",
}

func say(code string) string {
	if s := says[code]; s != "" {
		return s
	}
	return code
}

// Done tells whether the command did all of what it was asked. An agent whose user turned ours off in it is
// as it should be, but remove takes ours out of it too.
func (r Report) Done(command string) bool {
	if !r.OK {
		return false
	}
	for _, a := range r.Agents {
		if (command == "remove" && a.State != Missing) || (command == "setup" && r.On != nil && *r.On && a.State != On && a.State != Off) {
			return false
		}
	}
	return true
}

// DoneOne is Done of One: whether the agent app is as it was asked.
func (r Report) DoneOne(app string, on bool) bool {
	if !r.OK {
		return false
	}
	k := slices.IndexFunc(r.Agents, func(a Agent) bool { return a.Agent == app })
	if k < 0 {
		return !on
	}
	a := r.Agents[k]
	if on {
		return a.State == On || a.State == Off && a.Why == ""
	}
	return a.State == Off && (a.Why == "" || a.Why == why(errTakenOut)) || a.State == Missing && a.Why == ""
}

// Print writes the report for people.
func (r Report) Print(w io.Writer, command string) {
	if !r.OK {
		code := r.Error
		if r.Detail != "" {
			code = r.Detail
		}
		_, _ = fmt.Fprintln(w, "Nothing was changed: "+say(code)+".")
		return
	}
	var on []string
	for _, a := range r.Agents {
		if a.State == On {
			on = append(on, names[a.Agent])
		}
	}
	switch {
	case len(r.Agents) == 0:
		_, _ = fmt.Fprintln(w, "No coding agent was found here. Run simpleterm-hook setup again once there is one.")
	case len(on) > 0:
		_, _ = fmt.Fprintln(w, "Connected with SimpleTerm: "+strings.Join(on, ", ")+".")
		if command == "setup" {
			_, _ = fmt.Fprintln(w, "A session that is open now is connected once you start it again.")
		}
	case command == "remove" && r.On != nil && !*r.On && r.Done(command):
		_, _ = fmt.Fprintln(w, "SimpleTerm is out of every coding agent of this host.")
	case command == "remove" && r.On != nil && !*r.On:
		_, _ = fmt.Fprintln(w, "SimpleTerm is off here, but it could not be taken out of every agent. What is left does nothing.")
	default:
		_, _ = fmt.Fprintln(w, "No coding agent is connected with SimpleTerm.")
	}
	for _, a := range r.Agents {
		switch {
		case a.State == Off && a.Why == why(errTakenOut):
			_, _ = fmt.Fprintln(w, names[a.Agent]+": off, SimpleTerm was taken out of it. simpleterm-hook setup --agent "+a.Agent+" puts it back.")
		case a.State == Off && command != "remove":
			_, _ = fmt.Fprintln(w, names[a.Agent]+": off, you turned its hooks off in the agent.")
		case a.State == On && a.Why != "":
			_, _ = fmt.Fprintln(w, names[a.Agent]+": "+say(a.Why)+".")
		case a.Why != "" && command == "remove":
			_, _ = fmt.Fprintln(w, names[a.Agent]+": "+say(a.Why)+".")
		case a.State != On && a.Why != "":
			_, _ = fmt.Fprintln(w, names[a.Agent]+": not connected, "+say(a.Why)+".")
		case a.State == Unknown:
			_, _ = fmt.Fprintln(w, names[a.Agent]+": its files could not be read.")
		}
	}
}
