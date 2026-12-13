package ctl

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// An OpenCode session runs in the server process that took its prompt: the background
// service, or the private server of a --standalone TUI. Both keep their sessions in the same
// database, so the service also finds a standalone TUI's session and would run it a second
// time beside that TUI (if/ext-opencode-service#owner). The plugin starts the hook from its
// server process, so each hook run notes that process for its session, and ctl drives a
// session only when no other live process has it.

// SessionID tells whether v has the shape of an OpenCode session id.
func SessionID(v string) bool { return reSid.MatchString(v) }

func ownerFile(sid string) string {
	return filepath.Join(sys.Home(), ".simpleterm", "run", "ocsrv."+sid)
}

// NoteServer records that process pid serves session sid (the hook's parent, the plugin's
// server). The run folder exists already.
func NoteServer(sid string, pid int) {
	if !SessionID(sid) || pid <= 1 {
		return
	}
	f, p := ownerFile(sid), strconv.Itoa(pid)
	if sys.Line(f, 1) != p {
		_ = sys.Put(f, p+"\n")
	}
}

// elsewhere: the last process that served the session is another live one than the service.
func elsewhere(sid string, service int) bool {
	p, err := strconv.Atoi(strings.TrimSpace(sys.Line(ownerFile(sid), 1)))
	return err == nil && p > 1 && p != service && sys.Alive(p)
}
