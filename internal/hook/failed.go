package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// --- a turn that ended on an error (SimpleTerm if/error-kinds) --------------------------------

// failed tells of a turn that ended on an error: what the agent told, sorted into a kind, and say,
// its text for a person (JSON-escaped). A refused sign-in goes as auth, which the app waits on.
func (h *Hook) failed(t fault.Told, say string) {
	ev := h.fault(t, say)
	h.prep(h.turnParams("error", "", false))
	h.alert(ev)
	h.turnEnded()
}

// fault keeps the kind and the message of a failed turn for its event, which it names.
func (h *Hook) fault(t fault.Told, say string) (ev string) {
	h.Fault = fault.Of(t, time.Now())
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
// started this one (a loop or a schedule that keeps failing): it was told already. The kind is
// kept in run/<session>.fault until a turn ends well.
func (h *Hook) again() bool {
	f := h.run(h.Sid + ".fault")
	was := sys.Line(f, 1)
	_ = sys.Write(f, h.Fault.Kind+"\n")
	switch h.turnBy() {
	case "schedule", "task", "agent":
		return was == h.Fault.Kind
	}
	return false
}

// told is what the event's own fields say of its failed turn. Claude Code's and Grok Build's
// message for a person and the server's answer (error_details) are read together.
func (h *Hook) told() fault.Told {
	in := &h.In
	t := fault.Told{Text: strings.TrimSpace(jsonx.Decode(in.ErrText) + "\n" + jsonx.Decode(h.Last))}
	for _, n := range [...]string{in.ErrCode, in.Err} {
		if n != "" {
			t.Names = append(t.Names, jsonx.Decode(n))
		}
	}
	if n, ok := sys.Uint(in.ErrStatus); ok {
		t.Status = int(n)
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

var (
	reOrigin    = regexp.MustCompile("\"originatingMessageId\":\"([^\"\\\\]*)\"")
	reMessageID = regexp.MustCompile("\"messageId\":\"([A-Za-z0-9._:-]{1,128})\"")
	// Copilot's own words for an error and its provider's, the provider's first: they say more.
	reCopNames = [...]*regexp.Regexp{
		regexp.MustCompile("\"providerErrorCode\":\"([^\"\\\\]*)\""),
		regexp.MustCompile("\"providerErrorType\":\"([^\"\\\\]*)\""),
		regexp.MustCompile("\"errorType\":\"([^\"\\\\]*)\""),
	}
	reCopStatus = regexp.MustCompile("\"statusCode\":([0-9]{3})[^0-9]")
	// Codex: a word, or an object of one word with the status in it.
	reCxName   = regexp.MustCompile("\"codex_error_info\":[{]?\"([a-z_]+)\"")
	reCxStatus = regexp.MustCompile("\"http_status_code\":([0-9]{3})[^0-9]")
	reCxError  = regexp.MustCompile("\"error\":[{]")
)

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

// recordStart is where a watch of a record reads from: its last MiB; for Copilot after the
// last user.message there, whose messageId is the turn.
func recordStart(mode, file string, size int64) (off int64, turn string, ok bool) {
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

// copilotTold is what a session.error of Copilot's record tells; say its text (escaped).
func copilotTold(l string) (t fault.Told, say string) {
	say = jsonx.Str(l, "message")
	t = fault.Told{Text: jsonx.Decode(say), Status: status(submatch(reCopStatus, l))}
	if strings.Contains(l, "\"remediation\":\"sign_in\"") {
		t.Names = append(t.Names, "unauthorized")
	}
	for _, re := range reCopNames {
		if n := submatch(re, l); n != "" {
			t.Names = append(t.Names, n)
		}
	}
	return t, say
}

// codexTold is what the task_complete of a failed Codex turn tells.
func codexTold(l string) (t fault.Told, say string) {
	say = jsonx.Str(l, "message")
	t = fault.Told{Text: jsonx.Decode(say), Status: status(submatch(reCxStatus, l))}
	if n := submatch(reCxName, l); n != "" {
		t.Names = []string{n}
	}
	// A request the service calls wrong (HTTP 400) comes as its whole answer.
	var body struct {
		Error struct{ Message, Type, Code string }
	}
	if strings.HasPrefix(t.Text, "{") && json.Unmarshal([]byte(t.Text), &body) == nil && body.Error.Message != "" {
		t.Text, say = body.Error.Message, jsonx.TextAll(body.Error.Message)
		t.Names = append(t.Names, body.Error.Code, body.Error.Type)
	}
	return t, say
}

// turnVerdict is what a record says of a turn: fail with what the agent told, over (it ended
// without an error, or was stopped), end (the session went on), "" nothing yet.
type turnVerdict struct {
	V    string
	Told fault.Told
	Say  string
}

// copilotLine judges a line of Copilot's record for a turn: fail, or end (another turn, or a
// reply from byte cut on, as one before is the turn's own).
func copilotLine(l, turn string, at, cut int64) (r turnVerdict) {
	switch {
	case strings.Contains(l, "\"type\":\"session.error\""):
		if m := reOrigin.FindStringSubmatch(l); m != nil && turn != "" && turn != "-" && m[1] != turn {
			return r
		}
		r.V = "fail"
		r.Told, r.Say = copilotTold(l)
	case strings.Contains(l, "\"type\":\"user.message\""),
		strings.Contains(l, "\"type\":\"assistant.message\"") && at >= cut:
		r.V = "end"
	}
	return r
}

// codexLine judges a line of a Codex rollout for a turn: fail or over.
func codexLine(l, turn string) (r turnVerdict) {
	switch {
	case !strings.Contains(l, "\"turn_id\":\""+turn+"\""):
	case strings.Contains(l, "\"type\":\"task_complete\""):
		r.V = "over"
		if reCxError.MatchString(l) {
			r.V = "fail"
			r.Told, r.Say = codexTold(l)
		}
	case strings.Contains(l, "\"type\":\"turn_aborted\""):
		r.V = "over"
	}
	return r
}

// recordScan reads a record from an offset and gives the turn's verdict and where to read on.
// mode cx: Codex; cop: Copilot, the first verdict; copend: Copilot, how the last turn read ended.
func recordScan(mode, file string, off int64, turn string, cut int64) (r turnVerdict, next int64, ok bool) {
	size := sys.Size(file)
	if size < off {
		return r, off, false
	}
	s, err := sys.From(file, off, size-off)
	if err != nil {
		return r, off, false
	}
	n := wholeLines(s, func(l string, at int) bool {
		if mode == "cx" {
			r = codexLine(l, turn)
			return r.V == ""
		}
		v := copilotLine(l, turn, off+int64(at), cut)
		if mode == "copend" {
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

// failWatch starts the watch of a record (mode cop or cx; turn: Codex's turn id).
func (h *Hook) failWatch(mode, file, turn string) {
	size := sys.Size(file)
	if len(h.Links) == 0 || size < 0 {
		return
	}
	off, id, ok := recordStart(mode, file, size)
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
	h.later(Job{Kind: "fail", A: []string{mode, file, turn, sys.Line(h.run(h.Sid+".st"), 1), itoa(off)}, N: size})
}

func (h *Hook) runFailWatch(j *Job) {
	mode, file, turn, state := j.A[0], j.A[1], j.A[2], j.A[3]
	off, _ := sys.Uint(j.A[4])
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
		r, off, ok = recordScan(mode, file, off, turn, j.N)
	}
	if !mine() {
		return
	}
	if r.V == "fail" {
		if sys.Rename(mark, mark+".sent") != nil {
			return
		}
		ev := h.fault(r.Told, r.Say)
		h.X = h.turnParams("error", "", false)
		h.sendAgain(ev, "all")
	} else {
		_ = sys.Remove(mark)
	}
	// These turns end with no hook: the state comparison starts over, unless a newer
	// state went meanwhile (the next turn's running).
	if (r.V == "fail" || r.V == "over") && sys.Line(h.run(h.Sid+".st"), 1) == state {
		h.turnEnded()
	}
}

// copilotEnd: copilot -p ends a failed session with sessionEnd reason error. It gives what the
// turn's record says of the error, ok false when the watch sent that already. Copilot writes the
// record just after it starts this hook (0.07 s on 1.0.114): it is waited for 2 seconds at most.
func (h *Hook) copilotEnd() (t fault.Told, say string, ok bool) {
	mark := h.run(h.Sid + ".aw")
	turn, off := "", int64(-1)
	if f := strings.Fields(sys.Line(mark, 1)); len(f) > 3 && sys.Remove(mark) == nil {
		turn = f[1]
		if n, ok := sys.Uint(f[3]); ok {
			off = n
		}
	} else if sys.IsFile(mark + ".sent") {
		return t, "", false
	}
	// The last try's error, when the record says nothing.
	say = sys.Line(h.run(h.Sid+".cerr"), 1)
	t.Text = jsonx.Decode(say)
	first(&say, "error: the session ended on an error")
	rec := h.copilotRecord()
	if rec == "" {
		return t, say, true
	}
	if off < 0 {
		var found bool
		if off, turn, found = recordStart("cop", rec, sys.Size(rec)); !found {
			return t, say, true
		}
	}
	for n := 0; n < 10; n++ {
		r, _, read := recordScan("copend", rec, off, turn, 0)
		if r.V == "fail" {
			return r.Told, r.Say, true
		}
		if !read {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return t, say, true
}
