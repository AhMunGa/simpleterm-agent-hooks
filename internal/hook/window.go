package hook

import (
	"os"
	"path/filepath"
	"regexp"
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
	unk  string // the unknown waitingFor, for the log

	closed, shared bool // of the last look: the session waits on nothing; its window has other hooks on it
	seen           bool
	shut           int
}

// claudeStatus is what the session file says now.
type claudeStatus struct {
	mine, waiting bool
	waitingFor    string
	wat           string
	at            int64 // milliseconds
}

func (h *Hook) claudeStatus(pid int) (s claudeStatus, ok bool) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		dir = filepath.Join(sys.Home(), ".claude")
	}
	t, _ := sys.Head(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), 8192)
	g := jsonx.GetMap(t, "sessionId", "status", "waitingFor", "statusUpdatedAt")
	at, err := strconv.ParseInt(g["statusUpdatedAt"], 10, 64)
	if g["status"] == "" || err != nil {
		return s, false
	}
	return claudeStatus{mine: h.RawSid != "" && g["sessionId"] == h.RawSid, waiting: g["status"] == "waiting",
		waitingFor: g["waitingFor"], wat: g["statusUpdatedAt"], at: at}, true
}

func (w *claudeWindow) setMark() {
	w.mark = w.h.run("perm." + w.h.Sid + "." + strconv.Itoa(os.Getpid()))
	if sys.Write(w.mark, "") != nil {
		w.mark = ""
	}
}
func (w *claudeWindow) dropMark() {
	if w.mark != "" {
		_ = os.Remove(w.mark)
	}
}

// unknown keeps a waitingFor value for the log: 40 plain characters at most.
func (w *claudeWindow) unknown(v string) windowState {
	b := make([]byte, 0, 40)
	for i := 0; i < len(v) && len(b) < 40; i++ {
		c := v[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || strings.IndexByte(" ._-", c) >= 0 {
			b = append(b, c)
		}
	}
	w.unk = string(b)
	return winOther
}

// look is the state of a decidable request's window. "permission prompt" is the
// value of every permission request; a question has "input needed" too (Claude Code
// 2.1.322; 2.1.316 and 2.1.317 wrote "permission prompt" [measured]). Only a measured
// pair of tool and value counts.
func (w *claudeWindow) look() windowState {
	w.closed, w.shared = false, false
	if w.h.Agent != "claude" || w.pid == 0 || w.mark == "" {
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
			return w.unknown(s.waitingFor)
		}
		w.wat = s.wat
		_ = sys.Write(w.mark, s.wat+"\n")
	}
	// The session waits on nothing now. Another window in the place of the one first
	// seen is not that: the file does not say whose it is.
	gone := s.mine && !s.waiting
	if s.wat != w.wat {
		w.closed = gone
		return winShut
	}
	if st == winOther {
		return w.unknown(s.waitingFor)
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
func (w *claudeWindow) answered() bool {
	if w.h.Agent != "claude" {
		return false
	}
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

// --- the windows of undecidable requests ------------------------------------------------

// lookHeld is the state of the window of an undecidable request, by its kind.
func (w *claudeWindow) lookHeld(id, nid string) windowState {
	switch w.h.Hb.Kind {
	case "claude_ask", "claude_form":
		return w.lookAsk()
	case "agy_ask":
		return w.h.agyAskOpen(nid)
	case "grok_call", "grok_perm":
		return w.h.grokOpen(id)
	}
	return winShut
}

// lookAsk: a question from PreToolUse counts "input needed" or "permission prompt",
// not written before the hook started (the hook runs before the window); the MCP form
// counts "input needed", written at most 2 s after the hook started (the window comes
// first).
func (w *claudeWindow) lookAsk() windowState {
	s, ok := w.h.claudeStatus(w.pid)
	if !ok {
		return winUnknown
	}
	ask, st := w.h.Hb.Kind == "claude_ask", winShut
	if s.mine && s.waiting {
		st = winOther
		if s.waitingFor == "input needed" || (ask && s.waitingFor == "permission prompt") {
			st = winOpen
		}
	}
	if w.wat == "" {
		if st == winShut {
			return winUnknown
		}
		t0 := w.h.Start
		if (ask && s.at < t0*1000) || (!ask && s.at > (t0+2)*1000) {
			return winShut
		}
		if st == winOther {
			return w.unknown(s.waitingFor)
		}
		w.wat = s.wat
		w.setMark()
		if w.mark != "" {
			_ = sys.Write(w.mark, s.wat+"\n")
		}
	}
	if s.wat != w.wat {
		return winShut
	}
	if st == winOther {
		return w.unknown(s.waitingFor)
	}
	if st != winOpen || w.mark == "" {
		return winShut
	}
	return w.alone()
}

var (
	reStep     = regexp.MustCompile("\"step_index\" *: *([0-9]+)")
	reType     = regexp.MustCompile("\"type\" *: *\"([A-Za-z_]+)\"")
	reCalls    = regexp.MustCompile("\"tool_calls\" *:")
	reAskQ     = regexp.MustCompile("\"name\" *: *\"ask_question\"")
	rePermWait = regexp.MustCompile("\"type\": ?\"permission_requested\"")
)

// tailLines are the lines that are not empty in the last 64 KiB of a file; ok is
// false when it cannot be read or has none.
func tailLines(file string) (ls []string, ok bool) {
	s, cut, err := sys.Tail(file, 65536)
	if err != nil {
		return nil, false
	}
	if cut {
		_, s, _ = strings.Cut(s, "\n")
	}
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			ls = append(ls, l)
		}
	}
	return ls, len(ls) > 0
}

func lineType(l string) string {
	if m := reType.FindStringSubmatch(l); m != nil {
		return m[1]
	}
	return ""
}

// agyAskOpen: open while the transcript's last line is step nid - 1, a
// PLANNER_RESPONSE with an ask_question call. A step nid or later (the answer) closes
// it.
func (h *Hook) agyAskOpen(nid string) windowState {
	n, err := strconv.Atoi(nid)
	ls, ok := tailLines(inputFile(h.TPath))
	if !ok || err != nil {
		return winUnknown
	}
	step := -1
	for _, l := range ls {
		step = -1
		if m := reStep.FindStringSubmatch(l); m != nil {
			step, _ = strconv.Atoi(m[1])
		}
		if step >= n {
			return winShut
		}
	}
	last := ls[len(ls)-1]
	k := reCalls.FindStringIndex(last)
	if step != n-1 || lineType(last) != "PLANNER_RESPONSE" || k == nil || !reAskQ.MatchString(last[k[0]:]) {
		return winShut
	}
	return winOpen
}

// grokOpen: open while the last line of chat_history.jsonl is the assistant's call
// with the request's id and has no result. A permission window also needs the last
// line of events.jsonl to be permission_requested: after an allow the call stays
// without a result while the tool runs.
func (h *Hook) grokOpen(id string) windowState {
	f := inputFile(h.TPath)
	if f == "" {
		return winUnknown
	}
	ls, ok := tailLines(filepath.Join(filepath.Dir(f), "chat_history.jsonl"))
	if !ok {
		return winUnknown
	}
	has := func(l, key string) bool {
		return strings.Contains(l, "\""+key+"\":\""+id+"\"") || strings.Contains(l, "\""+key+"\": \""+id+"\"")
	}
	for _, l := range ls {
		if has(l, "tool_call_id") {
			return winShut
		}
	}
	if last := ls[len(ls)-1]; lineType(last) != "assistant" || !has(last, "id") {
		return winShut
	}
	if h.Hb.Kind != "grok_perm" {
		return winOpen
	}
	if ls, ok = tailLines(filepath.Join(filepath.Dir(f), "events.jsonl")); !ok {
		return winUnknown
	}
	if rePermWait.MatchString(ls[len(ls)-1]) {
		return winOpen
	}
	return winShut
}
