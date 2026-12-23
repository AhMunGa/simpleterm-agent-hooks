package setup

import (
	"fmt"
	"io"
	"strings"
)

var names = map[string]string{"claude-code": "Claude Code", "codex": "Codex", "antigravity": "Antigravity CLI",
	"grok-build": "Grok Build", "opencode": "OpenCode", "copilot-cli": "Copilot CLI"}

// says are the codes of why in words, for people.
var says = map[string]string{
	"not-ours":       "a file that is not SimpleTerm's has its name there",
	"no-command":     "its command was not found: run this in a shell where it starts",
	"command-failed": "its own command did not take the plugin",
	"old-plugin":     "the SimpleTerm plugin of before is still installed: remove it in the agent, then run setup again",
	"agent-too-old":  "this version cannot read SimpleTerm's files: update it, then run setup again",
	"not-approved":   "it does not run SimpleTerm's hooks: look at /hooks in it",
	"incomplete":     "not all of it is there: run simpleterm-hook setup",
	"symlink":        "a symbolic link is in the place of a file",
	"not-a-file":     "a folder is in the place of a file",
	"not-own":        "a file there is another user's",
	"permission":     "no permission to write there",
	"no-space":       "the disk is full",
	"read-only":      "the disk is read-only",
	"busy":           "another setup is running",
	"no-home":        "there is no home folder",
}

func say(code string) string {
	if s := says[code]; s != "" {
		return s
	}
	return code
}

// Done tells whether the command did all of what it was asked.
func (r Report) Done(command string) bool {
	if !r.OK {
		return false
	}
	for _, a := range r.Agents {
		if on := a.State == On; (command == "remove" && a.State != Missing) || (command == "setup" && r.On != nil && *r.On && !on) {
			return false
		}
	}
	return true
}

// Print writes the report for people.
func (r Report) Print(w io.Writer, command string) {
	if !r.OK {
		_, _ = fmt.Fprintln(w, "Nothing was changed: "+say(r.Error)+".")
		return
	}
	var on []string
	for _, a := range r.Agents {
		if a.State == On && !a.Off {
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
	case command == "remove":
		_, _ = fmt.Fprintln(w, "SimpleTerm is out of every coding agent of this host.")
	default:
		_, _ = fmt.Fprintln(w, "No coding agent is connected with SimpleTerm.")
	}
	for _, a := range r.Agents {
		switch {
		case a.State == On && a.Off:
			_, _ = fmt.Fprintln(w, names[a.Agent]+": you turned its hooks off in the agent.")
		case a.State != On && a.Why != "":
			_, _ = fmt.Fprintln(w, names[a.Agent]+": not connected, "+say(a.Why)+".")
		case a.State == Unknown:
			_, _ = fmt.Fprintln(w, names[a.Agent]+": its files could not be read.")
		}
	}
}
