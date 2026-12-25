package hook

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Whether the agent's own window for a request is still open, as far as its own
// record tells for sure (if/ssh-tunnel-wait#open-window).
type windowState int

const (
	winOpen    windowState = iota
	winShut                // closed, another one, or nothing to tell by
	winUnknown             // not known yet: the agent may record it a moment later
	winOther               // the session waits with a value that is none of this tool's
)

// claudeWindow follows the window of one request in Claude Code's session file,
// sessions/<agent pid>.json.
type claudeWindow struct {
	h    *Hook
	pid  int    // the agent, 0: not known
	mark string // run/perm.<session>.<pid>, "": none (a subagent's request: never told from the file)
	wat  string // statusUpdatedAt of the window first seen

	closed, shared bool // of the last look: the session waits on nothing; its window has other hooks on it
	seen           bool
	behind         bool // the window first seen stood before this request
	shut           int
}

// claudeStatus is what the session file says now.
type claudeStatus struct {
	mine, waiting bool
	status        string
	waitingFor    string
	wat           string
	at            int64 // milliseconds
	clicks        bool  // takesClicks: a card stands under a call (untold)
}

func (h *Hook) claudeStatus(pid int) (s claudeStatus, ok bool) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		dir = filepath.Join(sys.Home(), ".claude")
	}
	t, _ := sys.Head(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), 8192)
	g := jsonx.GetMap(t, "sessionId", "status", "waitingFor", "statusUpdatedAt", "takesClicks")
	at, err := strconv.ParseInt(g["statusUpdatedAt"], 10, 64)
	if g["status"] == "" || err != nil {
		return s, false
	}
	return claudeStatus{mine: h.RawSid != "" && g["sessionId"] == h.RawSid, waiting: g["status"] == "waiting", status: g["status"],
		waitingFor: g["waitingFor"], wat: g["statusUpdatedAt"], at: at, clicks: g["takesClicks"] == "true"}, true
}

func (w *claudeWindow) setMark() {
	w.mark = w.h.run("perm." + w.h.Sid + "." + strconv.Itoa(os.Getpid()))
	if sys.Write(w.mark, "") != nil {
		w.mark = ""
	}
}

// leave: a window that stands on is the session's still (ownWindow).
func (w *claudeWindow) leave(still bool) {
	if w.mark == "" {
		return
	}
	if still && !w.behind {
		saw := w.wat
		first(&saw, "0")
		_ = sys.Write(w.h.run(w.h.Sid+".ownwin"), saw+" "+itoa(w.h.Start)+"\n")
	}
	_ = sys.Remove(w.mark)
}

// look is the state of a decidable request's window. "permission prompt" is the
// value of every permission request; a question has "input needed" too (Claude Code
// 2.1.322; 2.1.316 and 2.1.317 wrote "permission prompt" [measured]). Only a measured
// pair of tool and value counts.
func (w *claudeWindow) look() windowState {
	w.closed, w.shared = false, false
	if w.pid == 0 || w.mark == "" {
		return winShut
	}
	s, ok := w.h.claudeStatus(w.pid)
	if !ok {
		return winUnknown
	}
	st := winShut
	if s.mine && s.waiting {
		st = winOther
		if s.waitingFor == "permission prompt" || (s.waitingFor == "input needed" && w.h.Tool == "AskUserQuestion") {
			st = winOpen
		}
	}
	if w.wat == "" {
		if st == winShut {
			return winUnknown
		}
		// The window shown when the hook started (Claude records it 3 ms after to 100 ms
		// before [measured]): a later one may come after the user answered this request.
		if s.at > (w.h.Start+2)*1000 {
			return winShut
		}
		if st == winOther {
			return winOther
		}
		w.wat = s.wat
		// One that stood before may be a subagent's.
		t := s.wat + "\n"
		if w.behind = s.at < (w.h.Start-1)*1000; w.behind {
			t += "behind\n"
		}
		_ = sys.Write(w.mark, t)
	}
	// The session waits on nothing now. Another window in the place of the one first
	// seen is not that: the file does not say whose it is.
	gone := s.mine && !s.waiting
	if s.wat != w.wat {
		w.closed = gone
		return winShut
	}
	if st == winOther {
		return winOther
	}
	if st != winOpen {
		w.closed = gone
		return winShut
	}
	st = w.alone()
	w.shared = st == winShut
	return st
}

// alone tells whether no other permission hook of this session waits on the same
// window. Claude Code shows the requests of parallel calls in one window ("1 of 2")
// and its session file stays as it was from one to the next [measured 2.1.316]: which
// one is open cannot be told. A hook of an earlier window holds another value.
func (w *claudeWindow) alone() windowState {
	ms, _ := filepath.Glob(w.h.run("perm." + w.h.Sid + ".*"))
	st := winOpen
	for _, m := range ms {
		if m == w.mark {
			continue
		}
		pid, ok := sys.Uint(m[strings.LastIndexByte(m, '.')+1:])
		if !ok || !sys.Alive(int(pid)) {
			continue
		}
		switch sys.Line(m, 1) {
		case "":
			st = winUnknown
		case w.wat:
			return winShut
		}
	}
	return st
}

// answered is true when the window closed while the hook lives on: answered at the
// terminal (if/ssh-tunnel-wait#window-closed). Claude Code keeps a permission hook
// until the allowed tool ends [measured], so the tool's end can be minutes away. The
// hook must have seen its window open, and two looks in a row must then say the
// session waits on nothing. Ending a request the user can still answer in the app is
// the worse mistake, so only the plain reading ends it.
func (w *claudeWindow) answered() string {
	if w.over() {
		return "window closed"
	}
	return ""
}

func (w *claudeWindow) over() bool {
	st := w.look()
	switch {
	case st == winOpen || w.shared:
		w.seen, w.shut = true, 0
		return false
	case !w.closed:
		w.shut = 0
		return false
	}
	if !w.seen {
		return false
	}
	w.shut++
	return w.shut >= 2
}
