package hook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// A request that waits goes at once to an SSH tunnel that opens meanwhile
// (AhMunGa/simple-term#1410): the app reconnected (it was quit and opened again, its tab closed,
// the network changed) and writes a tunnel link file with a new id. Without this the hook
// waited only on the links it had at its start, and the reconnected app showed no buttons. No
// daemon: only a hook that waits looks, one stat of ~/.simpleterm/links every 250 ms, a look
// into it when its time changed, and every 2 seconds anyway (a file written within the same
// time stamp of the folder, file systems whose times are coarse).

const (
	relinkTick  = 250 * time.Millisecond
	relinkSweep = 8 // ticks between looks into the folder whatever its time says
	// relinkGrace is how long a request waits for the app's next connection when the
	// connection it waited on ended and no other link waits.
	relinkGrace = 20 * time.Second
)

// stamp is what a file's stat says of a change.
type stamp struct {
	mod  time.Time
	size int64
}

// relinker looks for tunnel link files that appear while a request waits.
type relinker struct {
	dir, runDir string
	since       time.Time        // a file older than this at the first look was there before the hook
	known       map[string]bool  // link ids that were the request's, or were looked at
	failed      map[string]stamp // files that could not be read yet: looked at again when they change
	found       chan *links.Link
}

func newRelinker(dir, runDir string, since time.Time, known []string) *relinker {
	w := &relinker{dir: dir, runDir: runDir, since: since, known: map[string]bool{}, failed: map[string]stamp{},
		found: make(chan *links.Link, links.Max)}
	for _, id := range known {
		w.known[id] = true
	}
	return w
}

// run looks at once (a tunnel written while the request went out), then on every change of
// the folder, and every relinkSweep ticks.
func (w *relinker) run(ctx context.Context) {
	t := time.NewTicker(relinkTick)
	defer t.Stop()
	var last time.Time
	if st, err := os.Stat(w.dir); err == nil {
		last = st.ModTime()
	}
	w.look(ctx, true)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := os.Stat(w.dir)
		if err != nil {
			continue
		}
		if !st.ModTime().Equal(last) || n%relinkSweep == 0 || w.changed() {
			last = st.ModTime()
			w.look(ctx, false)
		}
	}
}

// changed tells whether a file that could not be read has changed since.
func (w *relinker) changed() bool {
	for id, s := range w.failed {
		st, err := sys.Stat(filepath.Join(w.dir, id+".conf"))
		if err != nil {
			delete(w.failed, id)
			continue
		}
		if (stamp{st.ModTime(), st.Size()}) != s {
			return true
		}
	}
	return false
}

// look hands on every tunnel link file that is new to the request: a name of the link file
// form (as links.List), not one of the request's links, readable and not revoked. At the first
// look a file from before the hook started is not new (left out on purpose, links.Max); after
// it any file that appears is, whatever its time says (a home on a server whose clock is
// behind). A relay link that appears is left alone: a device paired meanwhile has no request
// to replay. Each id once.
func (w *relinker) look(ctx context.Context, first bool) {
	es, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok || !wire.IsHex(id, 32) || w.known[id] {
			continue
		}
		f := filepath.Join(w.dir, e.Name())
		st, err := sys.Stat(f)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if first && st.ModTime().Before(w.since) {
			w.known[id] = true
			continue
		}
		s := stamp{st.ModTime(), st.Size()}
		if old, ok := w.failed[id]; ok && old == s {
			continue
		}
		l, _ := links.Load(f, w.runDir)
		if l == nil {
			// Still being written, revoked, or no link file: again when it changes.
			w.failed[id] = s
			continue
		}
		delete(w.failed, id)
		w.known[id] = true
		if !l.Tunnel {
			continue
		}
		select {
		case w.found <- l:
		case <-ctx.Done():
			return
		}
	}
}

// replayed is how a tunnel answered a replay.
type replayed struct {
	k     *reqLink
	a     answer
	nonce string
	meta  wire.Meta
	dec   bool
}

// relink starts the look for new tunnels while the request waits; grace: the request waits
// relinkGrace for the app's next connection when the one it waited on ends (when the agent's
// own window shows while the hook waits, so the wait holds nothing up).
func (r *request) relink(grace bool) {
	var ids []string
	for _, k := range r.links {
		ids = append(ids, k.l.ID)
	}
	// A coarse file time (FAT: 2 seconds) can be before the hook's start.
	r.rl = newRelinker(r.h.linkDir(), r.h.runDir(), r.h.T0.Add(-2*time.Second), ids)
	// Replays and the relays' first answers (relaysLater), links.Max each at most: a send never
	// waits for the loop.
	r.replays = make(chan replayed, 2*links.Max)
	r.grace = grace
	go r.rl.run(r.ctx)
}

func (r *request) foundLinks() <-chan *links.Link {
	if r.rl == nil {
		return nil
	}
	return r.rl.found
}

// replay sends the request to a tunnel that opened while it waits: its rid and req.id, a
// nonce of that link's own, the time it is now (a tunnel takes no event more than 5 minutes
// off), marked replay so the app shows it though it may have seen the rid, with the seconds it has
// waited already: an app that was closed says since when it waits. The tunnel's answer
// comes back to the loop (replayDone), which then waits on it as on the others. Not more than
// links.Max tunnels a request, as many as it may have had at its start.
func (r *request) replay(l *links.Link) {
	h := r.h
	for _, k := range r.links {
		if k.l.ID == l.ID {
			return
		}
	}
	if r.replayN >= links.Max {
		h.log("replay link="+l.Short(), "skipped: "+itoa(links.Max)+" replays")
		return
	}
	r.replayN++
	h.Now = time.Now().Unix()
	h.TS = h.Now
	h.respec()
	e := h.newEvent(r.ev, h.Rid)
	e.WaitOv, e.Replay, e.Nonce, e.WaitSec = "", true, newNonce(), r.waitSec()
	e.Waited = max(h.Now-h.Start, 1)
	k := &reqLink{l: l, rid: h.Rid, inflight: true}
	r.links = append(r.links, k)
	// The guard of simpleterm ask hears of it before it goes.
	if r.added != nil {
		r.added(k)
	}
	body, meta := h.seal(l, e)
	if body == "" {
		k.inflight = false
		k.ans, k.took = answer{push: "seal"}, true
		return
	}
	h.log("replay link="+l.Short(), "ev="+r.ev)
	go func() {
		a := h.post(r.ctx, l, r.ev, body, 5*time.Second)
		// The app may write the link file a moment before its tunnel takes connections:
		// twice more, a second apart.
		for try := 1; a.code == 0 && try < 3 && r.ctx.Err() == nil; try++ {
			select {
			case <-r.ctx.Done():
			case <-time.After(time.Second):
				a = h.post(r.ctx, l, r.ev, body, 5*time.Second)
			}
		}
		r.replays <- replayed{k, a, e.Nonce, meta, true}
	}()
}

// replayDone takes the tunnel's answer and waits on it when it said sent.
func (r *request) replayDone(d replayed) {
	d.k.inflight = false
	d.k.meta = d.meta
	r.note(d.k, d.a, d.nonce, d.dec)
	r.poll(d.k)
}

// reconnecting tells whether the request waits for the app's next connection: a tunnel's
// connection ended while the request waited on it, not longer than relinkGrace ago.
func (r *request) reconnecting() bool {
	if r.rl == nil || !r.grace || r.lost.IsZero() {
		return false
	}
	g := relinkGrace
	if n, ok := sys.Uint(sys.TestEnv("RECONNECT")); ok {
		g = time.Duration(n) * time.Second
	}
	return time.Since(r.lost) < g
}

// heard keeps the time a tunnel's connection ended under a wait.
func (r *request) heard(g gotVerdict) {
	if g.v.gone {
		r.lost = time.Now()
	}
}
