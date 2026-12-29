package hook

import (
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
)

// --- a turn that ended on an error (SimpleTerm if/error-kinds) --------------------------------

// failed tells of a turn that ended on an error: what the agent told, sorted into a kind, and say,
// its text for a person (JSON-escaped). A refused sign-in goes as auth, which the app waits on.
func (h *Hook) failed(t fault.Told, say string) {
	ev := h.fault(t, say)
	h.prep(byForm, h.turnParams("error", "", false))
	h.alert(ev)
	h.turnEnded()
}

// fault keeps the kind and the message of a failed turn for its event, which it names.
func (h *Hook) fault(t fault.Told, say string) (ev string) {
	h.Fault = fault.Of(t, time.Now())
	if h.Fault.Kind == fault.Limit && h.Fault.Reset == 0 {
		h.Fault.Reset = usage.CacheIn(h.StDir).Full(usage.AccountOf(h.Agent), time.Now().Unix())
	}
	h.MsgF = say
	if h.MsgF == "" && len(t.Names) > 0 {
		h.MsgF = jsonx.TextAll(t.Names[0])
	}
	first(&h.MsgF, "error")
	if h.Fault.Kind == fault.Auth {
		return "auth"
	}
	return "error"
}

// again tells whether the session's last turn ended on the same kind of error and no person
// started this one (a loop or a schedule that keeps failing): it was told already. Two of a kind
// that is not known may be two different ones. The kind is kept in run/<session>.fault until a turn
// ends well.
func (h *Hook) again() bool {
	f := h.run(h.Sid + ".fault")
	was := sys.Line(f, 1)
	_ = sys.Write(f, h.Fault.Kind+"\n")
	switch h.turnBy() {
	case "schedule", "task", "agent":
		return was == h.Fault.Kind && was != fault.Unknown
	}
	return false
}

var reDetails = regexp.MustCompile(`^([45][0-9]{2})\b`)

// told is what the event's own fields say of its failed turn. Claude Code's and Grok Build's
// message for a person and the server's answer (error_details) are read together. forms: where the agent
// writes a code into them.
func (h *Hook) told(forms ...*regexp.Regexp) fault.Told {
	in := &h.In
	t := fault.Told{Text: strings.TrimSpace(jsonx.Decode(in.ErrText) + "\n" + jsonx.Decode(h.Last)), Forms: forms}
	for _, n := range [...]string{in.ErrCode, in.Err} {
		if n != "" {
			t.Names = append(t.Names, jsonx.Decode(n))
		}
	}
	if n, ok := sys.Uint(in.ErrStatus); ok {
		t.Status = int(n)
	} else {
		// "429 Too Many Requests": the server's answer begins with its status.
		t.Status = status(submatch(reDetails, in.ErrText))
	}
	t.Reset, _ = sys.Uint(in.ErrReset)
	return t
}

// Copilot CLI and Codex tell that a turn failed only in their own record, as it ends; their
// failure hooks come for every try, one that a retry fixes too. From the turn's first failure
// the record is read every half second, 120 seconds at most: a turn that ended on an error is
// one event. A retry that worked, another turn, or a record of another shape ends the watch
// with nothing sent. One watch a turn: run/<session>.aw holds its rid, the turn (Copilot: its
// user.message's messageId, else -), its start and the offset; the watch renames it to
// .aw.sent when it sends.

const recordMax = 1 << 20

func submatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func status(s string) int {
	n, _ := sys.Uint(s)
	return int(n)
}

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

// turnVerdict is what a record says of a turn: fail with what the agent told, over (it ended
// without an error, or was stopped), end (the session went on), "" nothing yet.
type turnVerdict struct {
	V    string
	Told fault.Told
	Say  string
}

// recordStart is where a watch of a record reads from: its last MiB, after the last
// line there that starts a turn (opens).
func (h *Hook) recordStart(file string, size int64) (off int64, turn string, ok bool) {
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
		if t, is := h.agent().opens(l); is {
			off, turn = int64(at+len(l)+1), t
		}
		return true
	})
	return base + off, turn, true
}

// recordScan reads a record from an offset and gives the turn's verdict and where to read on.
// last: how the last turn read ended, else the first verdict.
func (h *Hook) recordScan(file string, off int64, turn string, cut int64, last bool) (r turnVerdict, next int64, ok bool) {
	size := sys.Size(file)
	if size < off {
		return r, off, false
	}
	s, err := sys.From(file, off, size-off)
	if err != nil {
		return r, off, false
	}
	n := wholeLines(s, func(l string, at int) bool {
		v := h.agent().verdict(l, turn, off+int64(at), cut)
		if last {
			if v.V == "end" {
				r = turnVerdict{}
			} else if v.V != "" {
				r = v
			}
			return true
		}
		r = v
		return r.V == ""
	})
	return r, off + int64(n), true
}

// failWatch starts the watch of a record; turn: "" where the record alone names it (opens).
func (h *Hook) failWatch(file, turn string) {
	size := sys.Size(file)
	if !h.Linked || size < 0 {
		return
	}
	off, id, ok := h.recordStart(file, size)
	if !ok {
		return
	}
	first(&turn, id)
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
	h.prep(byForm, h.turnParams("error", "", false))
	if sys.Replace(mark, h.Rid+" "+turn+" "+itoa(now)+" "+itoa(off)+"\n", 0o600) != nil {
		return
	}
	// size: a reply written before it is the turn's own, not a retry that worked.
	h.later(Job{Kind: "fail", A: []string{file, turn, sys.Line(h.run(h.Sid+".st"), 1), itoa(off)}, N: size})
}

func (h *Hook) runFailWatch(j *Job) {
	file, turn, state := j.A[0], j.A[1], j.A[2]
	off, _ := sys.Uint(j.A[3])
	mark := h.run(h.Sid + ".aw")
	mine := func() bool {
		f := strings.Fields(sys.Line(mark, 1))
		return len(f) > 0 && f[0] == h.Rid
	}
	r, ok := turnVerdict{}, true
	for end := time.Now().Add(120 * time.Second); ok && r.V == "" && time.Now().Before(end); {
		time.Sleep(500 * time.Millisecond)
		if !mine() {
			return
		}
		r, off, ok = h.recordScan(file, off, turn, j.N, false)
	}
	if !mine() {
		return
	}
	// (Asked before anything goes out: a worker's failure goes as a state of its own.)
	same := sys.Line(h.run(h.Sid+".st"), 1) == state
	if r.V == "fail" {
		if sys.Rename(mark, mark+".sent") != nil {
			return
		}
		ev := h.fault(r.Told, r.Say)
		h.X = rests(byForm, h.turnParams("error", "", false))
		h.sendAgain(ev, "all")
	} else {
		_ = sys.Remove(mark)
	}
	// These turns end with no hook: the state comparison starts over, unless a newer
	// state went meanwhile (the next turn's running).
	if (r.V == "fail" || r.V == "over") && same {
		h.turnEnded()
		h.sessTurn("idle", "")
	}
}
