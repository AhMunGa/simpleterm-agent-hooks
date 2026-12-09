package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Copilot CLI and Codex tell a refused sign-in only in their own record, as the turn
// ends; their failure hooks come for every try, a 401 that a retry fixes too
// (hist/hook-events#d11). From the turn's first failure the record is read every half
// second, 120 seconds at most: a turn that ended on a refused sign-in is one auth
// event. A retry that worked, another error, another turn, or a record of another shape
// ends the watch with nothing sent. One watch a turn: run/<session>.aw holds its rid,
// the turn (Copilot: its user.message's messageId, else -), its start and the offset;
// the watch renames it to .aw.sent when it sends.

const recordMax = 1 << 20

var (
	reOrigin    = regexp.MustCompile("\"originatingMessageId\":\"([^\"\\\\]*)\"")
	reMessageID = regexp.MustCompile("\"messageId\":\"([A-Za-z0-9._:-]{1,128})\"")
	reErrType   = regexp.MustCompile("\"errorType\":\"([^\"\\\\]*)\"")
	reStatus401 = regexp.MustCompile("\"statusCode\":401[^0-9]")
	reHTTP401   = regexp.MustCompile("\"http_status_code\":401[^0-9]")
)

// wholeLines calls fn with each complete line of s and its offset, until fn is false;
// it returns where the complete lines end. A line still being written is read next time.
func wholeLines(s string, fn func(l string, at int) bool) int {
	at, on := 0, true
	for {
		k := strings.IndexByte(s[at:], '\n')
		if k < 0 {
			return at
		}
		if on {
			on = fn(s[at:at+k], at)
		}
		at += k + 1
	}
}

// authStart is where a watch of a record reads from: its last MiB; for Copilot after the
// last user.message there, whose messageId is the turn.
func authStart(mode, file string, size int64) (off int64, turn string, ok bool) {
	base := max(size-recordMax, 0)
	s, err := sys.From(file, base, size-base)
	if err != nil {
		return 0, "", false
	}
	skip := base > 0
	if skip {
		k := strings.IndexByte(s, '\n')
		if k < 0 {
			return size, "", true
		}
		off = int64(k) + 1
	}
	wholeLines(s, func(l string, at int) bool {
		if skip {
			skip = false
			return true
		}
		if mode == "cop" && strings.Contains(l, "\"type\":\"user.message\"") {
			off, turn = int64(at+len(l)+1), ""
			if m := reMessageID.FindStringSubmatch(l); m != nil {
				turn = m[1]
			}
		}
		return true
	})
	return base + off, turn, true
}

// copilotLine judges a line of Copilot's record for a turn: auth, error, on (the session
// went on: another turn, or a reply from byte cut on, as one before is the turn's own).
func copilotLine(l, turn string, at, cut int64) (v, text string) {
	switch {
	case strings.Contains(l, "\"type\":\"session.error\""):
		if m := reOrigin.FindStringSubmatch(l); m != nil && turn != "" && turn != "-" && m[1] != turn {
			return "", ""
		}
		text = jsonx.Str(l, "message")
		kind := ""
		if m := reErrType.FindStringSubmatch(l); m != nil {
			kind = m[1]
			text = kind + ": " + text
		}
		if strings.Contains(l, "\"remediation\":\"sign_in\"") ||
			((kind == "authentication" || kind == "authorization") && reStatus401.MatchString(l)) {
			return "auth", text
		}
		return "error", text
	case strings.Contains(l, "\"type\":\"user.message\""),
		strings.Contains(l, "\"type\":\"assistant.message\"") && at >= cut:
		return "on", ""
	}
	return "", ""
}

// authScan reads a record from an offset and gives the verdict ("" none yet), where to
// read on and, for auth, the error's text. mode cx: Codex's end of the turn (auth, over);
// cop: Copilot's (auth, over, or end: the session went on); copend: the error that ends
// the last turn read, if any (auth, error).
func authScan(mode, file string, off int64, turn string, cut int64) (v string, next int64, text string, ok bool) {
	size := sys.Size(file)
	if size < off {
		return "", off, "", false
	}
	s, err := sys.From(file, off, size-off)
	if err != nil {
		return "", off, "", false
	}
	n := wholeLines(s, func(l string, at int) bool {
		if mode == "cx" {
			if !strings.Contains(l, "\"turn_id\":\""+turn+"\"") {
				return true
			}
			if strings.Contains(l, "\"type\":\"task_complete\"") {
				v = "over"
				if strings.Contains(l, "\"codex_error_info\":\"unauthorized\"") || reHTTP401.MatchString(l) {
					v, text = "auth", jsonx.Str(l, "message")
				}
			} else if strings.Contains(l, "\"type\":\"turn_aborted\"") {
				v = "over"
			}
			return v == ""
		}
		r, t := copilotLine(l, turn, off+int64(at), cut)
		switch {
		case r == "":
		case mode == "copend" && r == "on":
			v, text = "", ""
		case mode == "copend":
			v, text = r, t
		case r == "auth":
			v, text = r, t
		case r == "error":
			v = "over"
		default:
			v = "end"
		}
		return mode == "copend" || v == ""
	})
	if v != "auth" {
		text = ""
	}
	return v, off + int64(n), text, true
}

func copilotHome() string {
	if d := os.Getenv("COPILOT_HOME"); d != "" {
		return d
	}
	return filepath.Join(sys.Home(), ".copilot")
}

// copilotRecord is Copilot CLI's record of this session (measured on 1.0.114), only for
// an id that is a plain folder name.
func (h *Hook) copilotRecord() string {
	if h.RawSid == "" || h.RawSid != h.Sid {
		return ""
	}
	f := filepath.Join(copilotHome(), "session-state", h.Sid, "events.jsonl")
	if !sys.IsFile(f) {
		return ""
	}
	return f
}

// authWatch starts the watch of a record (mode cop or cx; turn: Codex's turn id).
func (h *Hook) authWatch(mode, file, turn string) {
	size := sys.Size(file)
	if len(h.Links) == 0 || size < 0 {
		return
	}
	off, id, ok := authStart(mode, file, size)
	if !ok {
		return
	}
	if mode == "cop" {
		turn = id
	}
	if turn == "" {
		turn = "-"
	}
	mark, now := h.run(h.Sid+".aw"), time.Now().Unix()
	// A watch of this turn still runs (a token older than a watch lasts is one that
	// died), or it sent already.
	if f := strings.Fields(sys.Line(mark, 1)); len(f) > 2 && f[1] == turn {
		if t, ok := sys.Uint(f[2]); ok && now-t < 125 {
			return
		}
	}
	if f := strings.Fields(sys.Line(mark+".sent", 1)); turn != "-" && len(f) > 1 && f[1] == turn {
		return
	}
	h.Last, h.TLast = "", ""
	h.prep(h.turnParams("error", "", false))
	if sys.Replace(mark, h.Rid+" "+turn+" "+itoa(now)+" "+itoa(off)+"\n", 0o600) != nil {
		return
	}
	// size: a reply written before it is the turn's own, not a retry that worked.
	h.later(Job{Kind: "auth", A: []string{mode, file, turn, sys.Line(h.run(h.Sid+".st"), 1), itoa(off)}, N: size})
}

func (h *Hook) runAuthWatch(j *Job) {
	mode, file, turn, state := j.A[0], j.A[1], j.A[2], j.A[3]
	off, _ := sys.Uint(j.A[4])
	mark := h.run(h.Sid + ".aw")
	mine := func() bool {
		f := strings.Fields(sys.Line(mark, 1))
		return len(f) > 0 && f[0] == h.Rid
	}
	v, text, ok := "", "", true
	for end := time.Now().Add(120 * time.Second); ok && v == "" && time.Now().Before(end); {
		time.Sleep(500 * time.Millisecond)
		if !mine() {
			return
		}
		v, off, text, ok = authScan(mode, file, off, turn, j.N)
	}
	if !mine() {
		return
	}
	if v == "auth" {
		if sys.Rename(mark, mark+".sent") != nil {
			return
		}
		h.MsgF = text
		h.sendAgain("auth", "all")
	} else {
		_ = os.Remove(mark)
	}
	// These turns end with no hook: the state comparison starts over, unless a newer
	// state went meanwhile (the next turn's running).
	if (v == "auth" || v == "over") && sys.Line(h.run(h.Sid+".st"), 1) == state {
		h.turnEnded()
	}
}

// copilotEnd: copilot -p ends a failed session with sessionEnd reason error. It is auth
// with the error's text when the turn's record says its sign-in was refused, "" when the
// watch sent that already, else error. Copilot writes the record just after it starts
// this hook (0.07 s on 1.0.114): it is waited for 2 seconds at most.
func (h *Hook) copilotEnd() (ev, text string) {
	mark := h.run(h.Sid + ".aw")
	turn, off := "", int64(-1)
	if f := strings.Fields(sys.Line(mark, 1)); len(f) > 3 && os.Remove(mark) == nil {
		turn = f[1]
		if n, ok := sys.Uint(f[3]); ok {
			off = n
		}
	} else if sys.IsFile(mark + ".sent") {
		return "", ""
	}
	rec := h.copilotRecord()
	if rec == "" {
		return "error", ""
	}
	if off < 0 {
		var ok bool
		if off, turn, ok = authStart("cop", rec, sys.Size(rec)); !ok {
			return "error", ""
		}
	}
	for n := 0; n < 10; n++ {
		v, _, t, ok := authScan("copend", rec, off, turn, 0)
		if v == "auth" {
			return v, t
		}
		if !ok || v != "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "error", ""
}
