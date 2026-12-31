package hook

import (
	"encoding/binary"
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

// agyAsk is a step that asked the person: when its window came to wait, and when it was answered (0: it waits). Nanoseconds.
type agyAsk struct{ step, asked, left int64 }

// agyBeside is how many calls of one answer are looked at on either side of one.
const agyBeside = 16

// agyFront is the step whose window is in front, of those around idx that wait: agy shows one window at a time and no word of
// it says whose. ok is false where none waits.
func agyFront(store string, idx int64) (front agyAsk, ok bool, err error) {
	err = sqlite.Read(store, func(d *sqlite.DB) error {
		var all []agyAsk
		for n := max(idx-agyBeside, 0); n <= idx+agyBeside; n++ {
			r, err := d.Row("steps", n, "status", "metadata")
			if errors.Is(err, sqlite.ErrNone) {
				if n > idx {
					break
				}
				continue
			} else if err != nil {
				return err
			}
			all = append(all, agyAsks(n, r[0].Int, r[1].Text)...)
		}
		front, ok = agyFirst(all)
		return nil
	})
	return front, ok, err
}

// agyFirst is the one in front of asks. When a window is answered, the lowest step of those that wait by then takes its place [measured
// 1.6.5: 32 of 32]. Before that it is the first that asked, as a rule: of calls that asked within some milliseconds of each other
// agy may show another one first (2 of 17). Both wait then, so what is told is true; that a key of the app answers the
// very call its card names, the app sees to.
func agyFirst(asks []agyAsk) (front agyAsk, ok bool) {
	var last int64
	for _, a := range asks {
		last = max(last, a.left)
	}
	behind := func(a agyAsk) bool { return a.asked <= last }
	for _, a := range asks {
		switch {
		case a.left != 0:
			continue
		case !ok, behind(a) && !behind(front),
			behind(a) == behind(front) && (behind(a) && a.step < front.step || !behind(a) && a.asked < front.asked):
			front, ok = a, true
		}
	}
	return front, ok
}

// agyAsks are the waits of a step by its metadata: field 26 has a list (1) of its statuses (1) and when each began (2: seconds 1,
// nanoseconds 2). One whose status says that it waits is there also where that cannot be read.
func agyAsks(step, status int64, meta string) (asks []agyAsk) {
	protoEach(meta, func(f int, _ uint64, states string) {
		if f != 26 {
			return
		}
		protoEach(states, func(f int, _ uint64, state string) {
			var is uint64
			var at int64
			protoEach(state, func(f int, n uint64, s string) {
				if f == 1 {
					is = n
				} else if f == 2 {
					protoEach(s, func(f int, n uint64, _ string) {
						if f == 1 {
							at += int64(n) * 1e9
						} else if f == 2 {
							at += int64(n)
						}
					})
				}
			})
			if n := len(asks); n > 0 && asks[n-1].left == 0 {
				asks[n-1].left = at
			}
			if is == agyWaits {
				asks = append(asks, agyAsk{step: step, asked: at})
			}
		})
	})
	if n := len(asks); status == agyWaits && (n == 0 || asks[n-1].left != 0) {
		asks = append(asks, agyAsk{step: step})
	}
	return asks
}

// protoEach gives the fields of a protobuf message, a number or bytes each, up to what makes no sense.
func protoEach(b string, f func(field int, n uint64, s string)) {
	for b != "" {
		key, k := binary.Uvarint([]byte(b[:min(len(b), binary.MaxVarintLen64)]))
		if k <= 0 {
			return
		}
		b = b[k:]
		var n uint64
		var s string
		size := 0
		switch key & 7 {
		case 0, 2:
			if n, k = binary.Uvarint([]byte(b[:min(len(b), binary.MaxVarintLen64)])); k <= 0 {
				return
			}
			b = b[k:]
			if key&7 == 2 {
				size = int(min(n, 1<<30))
			}
		case 1:
			size = 8
		case 5:
			size = 4
		default:
			return
		}
		if size > len(b) {
			return
		}
		s, b = b[:size], b[size:]
		f(int(key>>3), n, s)
	}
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
	h      *Hook
	sure   bool // a question of the model's always asks: it is told of where nothing can be read as well
	store  string
	step   int64
	now    int64 // its status at the last look that told it
	place  placeLook
	failed int  // looks in a row that could not read the store
	among  bool // and another call was open beside it
	since  time.Time
	past   time.Time // when a window of it was over that the store still had (again)
}

// agyLeaves is how long an answered window may still be on its way out of the store. What waits after that is the next one.
const agyLeaves = 2 * time.Second

// again: a window of the call is over, and the call may ask once more, for something else.
func (a *agyWindow) again() bool {
	if a.now == agyWaits {
		a.past = time.Now()
	}
	return !a.lost() && !a.over()
}

// agySettle is how long after a window asked another call beside it, which asked before it, may still be on its way into the store.
const agySettle = 50 * time.Millisecond

func (a *agyWindow) look(told bool) see {
	now, err := agyStep(a.store, a.step)
	if err == nil {
		a.now, a.failed = now, 0
		switch {
		case now != agyWaits:
			a.past = time.Time{}
			return seeNone
		case told:
			return seeMine
		case time.Since(a.past) < agyLeaves:
			return seeNone
		}
		// The window of another call may stand before it: it is told once its own is in front.
		front, ok, err := agyFront(a.store, a.step)
		switch {
		case err != nil, ok && front.asked != 0 && time.Since(time.Unix(0, front.asked)) < agySettle:
			return seeMaybe
		case ok && front.step != a.step:
			return seeOther
		}
		return seeMine
	}
	if a.failed++; a.failed == 1 {
		a.h.log("agy store not read err=" + cleanID(err.Error()))
	}
	// (One read may fail while agy writes: what is told stands, and nothing new is.)
	if a.failed < agyLost {
		if told {
			return seeLost
		}
		return seeNone
	}
	if a.sure {
		return seeMine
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
	return a.lost() && time.Since(a.since) > testSeconds("PW_FIRST", 10)
}

// agyLost is after how many reads in a row that failed the store counts as one that cannot be read.
const agyLost = 3

func (a *agyWindow) lost() bool { return a.failed >= agyLost }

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
