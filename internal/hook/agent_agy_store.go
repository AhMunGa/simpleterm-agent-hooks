package hook

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sqlite"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

// What Antigravity CLI keeps of a conversation as it goes on (if/transcript-antigravity#state) [measured 1.6.5]. No hook of
// it tells that a window opened, but its own store does, at once and wherever it runs: conversations/<id>.db has a row for
// each step, whose status says that it waits for the person, and conversation_summaries.db one for each conversation, whether
// it is in a turn. A sub-agent's conversation has both of its own. What the screen shows is never read for that: its words
// change with the version and the language, and its last lines are the user's own (statusLine).

// The status of a step. The others: 1 to come, 2 at work, 8 its words come in.
const (
	agyDone     = 3
	agyInvalid  = 4 // a call the tool does not take
	agyCanceled = 6
	agyFailed   = 7 // also one that the person refused
	agyWaits    = 9 // for the person: an approval or a question
)

// agyStores are the store of the conversation whose record is at tpath, and the one of all conversations, with its id
// there; "" where tpath is not in agy's own folder.
func agyStores(tpath string) (steps, all, id string) {
	logs, _ := filepath.Split(tpath)
	brain, id := filepath.Split(filepath.Dir(filepath.Dir(filepath.Clean(logs))))
	if filepath.Base(logs) != "logs" || filepath.Base(brain) != "brain" || id == "" {
		return "", "", ""
	}
	app := filepath.Dir(filepath.Clean(brain))
	return filepath.Join(app, "conversations", id+".db"), filepath.Join(app, "conversation_summaries.db"), id
}

// agyStep is the status of step idx, 0 for one that is not written yet.
func agyStep(store string, idx int64) (status int64, err error) {
	err = sqlite.Read(store, func(d *sqlite.DB) error {
		r, err := d.Row("steps", idx, "status")
		if err == nil {
			status = r[0].Int
		} else if errors.Is(err, sqlite.ErrNone) {
			status, err = 0, nil
		}
		return err
	})
	return status, err
}

// agyRests tells whether the conversation is in no turn; ok is false where nothing tells. It is written up to a
// second after the turn's last step, or its first.
func agyRests(all, id string) (rests, ok bool) {
	err := sqlite.Read(all, func(d *sqlite.DB) error {
		r, err := d.RowOf("conversation_summaries", id, "status")
		if err == nil {
			rests, ok = r[0].Text == "CASCADE_RUN_STATUS_IDLE", r[0].Text != ""
		}
		return err
	})
	return rests && err == nil, ok && err == nil
}

// agyPace is how long to wait before the next look at a step that began age ago. A look that finds nothing new reads some
// hundred bytes.
func agyPace(age time.Duration) time.Duration {
	switch {
	case age < time.Second:
		return 100 * time.Millisecond
	case age < 30*time.Second:
		return 250 * time.Millisecond
	}
	return time.Second
}

// agyWindow goes with one call of agy, by the status of its step. agy runs the calls of one answer side by side, and their
// hooks come in any order: each has its own, and only its own step ends it.
type agyWindow struct {
	h     *Hook
	store string
	step  int64
	now   int64 // its status at the last look
	place placeLook
	lost  bool // the store cannot be read
	among bool // and another call was open beside it
	since time.Time
}

func (a *agyWindow) look(told bool) see {
	var err error
	if a.now, err = agyStep(a.store, a.step); err == nil {
		if a.lost = false; a.now == agyWaits {
			return seeMine
		}
		return seeNone
	}
	if !a.lost {
		a.lost = true
		a.h.log("agy store not read err=" + cleanID(err.Error()))
	}
	// What its place was told by agy names no call: it is this one's where no other is open, once the hooks of the calls
	// beside it had their time.
	if !told && time.Since(a.since) < time.Second {
		return seeNone
	}
	if fs, _ := filepath.Glob(a.h.run("call." + a.h.AwSid + "." + a.h.AwWho + ".*")); len(fs) > 1 {
		a.among = true
	}
	if a.among && !told {
		return seeNone
	}
	return a.place.look(a.h.SubID != "")
}

// over: its step ended, or nothing more is to come of a call whose step nobody can read.
func (a *agyWindow) over() bool {
	switch a.now {
	case agyDone, agyInvalid, agyCanceled, agyFailed:
		return true
	}
	return a.lost && time.Since(a.since) > testSeconds("PW_FIRST", 10)
}

// placeLook asks the program that agy runs in what agy told it of itself (tabid.Tab.Told).
type placeLook struct {
	t   *tabid.Tab
	at  time.Time
	was see
}

func (p *placeLook) look(sub bool) see {
	ask, every := p.t.ToldCmd()
	if ask == nil {
		return seeLost
	}
	if time.Since(p.at) < every {
		return p.was
	}
	p.at = time.Now()
	out, err := sys.Output(testSeconds("PW_READ", 5), ask[0], ask[1:]...)
	switch told, ok := p.t.Told(out, "antigravity"); {
	case err != nil || !ok:
		p.was = seeLost
	case !told.Waits:
		p.was = seeNone
	// Its words tell whose window it is ("Approve subagent action"); tmux keeps none.
	case told.Msg != "" && strings.Contains(strings.ToLower(told.Msg), "subagent") != sub:
		p.was = seeOther
	default:
		p.was = seeMine
	}
	return p.was
}
