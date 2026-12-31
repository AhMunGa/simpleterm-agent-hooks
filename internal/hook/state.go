package hook

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What scan and doctor tell of the hooks' own state. Nothing here is a secret or a text of
// the user's.

// Settings are the values of agent-hook.conf as the hooks take them: seconds, and true for a
// switch that is on (done_delay is the default of Claude Code and Grok Build).
func Settings() map[string]any {
	h := New("notify", "")
	out := map[string]any{}
	if h == nil {
		return out
	}
	for _, k := range confKeys {
		switch k.kind {
		case kSecs:
			out[k.name] = h.confSecs(k.name)
		case kFlag:
			out[k.name] = h.usageOn()
		case kWord:
			out[k.name] = h.confOn(k.name)
		}
	}
	return out
}

// LinkTest is how one link answered.
type LinkTest struct {
	Link  string `json:"link"`
	Kind  string `json:"kind"`  // relay or tunnel
	State string `json:"state"` // ok, revoked, refused, no_answer, error or bad_file
	HTTP  int    `json:"http,omitempty"`
	MS    int64  `json:"ms,omitempty"`
	Last  *Last  `json:"last,omitempty"`
	Test  string `json:"test,omitempty"` // the push result of --send-test
}

// Last is the last event a tunnel was sent.
type Last struct {
	At   int64 `json:"at"`
	HTTP int64 `json:"http"`
}

// TestLinks asks every link for a decision on a request that does not exist: one that is
// reachable and takes this host says so. One test is true of is also sent a test alert.
func TestLinks(test func(link string) bool) []LinkTest {
	h := New("notify", "")
	if h == nil {
		return []LinkTest{}
	}
	es, _ := os.ReadDir(h.linkDir())
	var files []string
	for _, e := range es {
		if id, ok := strings.CutSuffix(e.Name(), ".conf"); ok && wire.IsHex(id, 32) && len(files) < 64 {
			files = append(files, h.linkDir()+string(os.PathSeparator)+e.Name())
		}
	}
	out := make([]LinkTest, len(files))
	idOf := func(f string) string { return f[len(f)-37 : len(f)-5] }
	if slices.ContainsFunc(files, func(f string) bool { return test(idOf(f)) }) {
		// The test alert says where the doctor ran, as notify does (if/event-v2#script): made once,
		// before the links are tried side by side (each a copy of this run).
		h.setWorkDir()
		h.prep(noClaim, nil)
	}
	var wg sync.WaitGroup
	for k, f := range files {
		id := idOf(f)
		t := &out[k]
		t.Link, t.Kind = id[:8], "relay"
		if tunnelKind(f) {
			t.Kind = "tunnel"
			p := strings.Fields(sys.Line(links.LastFile(h.runDir(), id), 1) + " - -")
			if at, ok := sys.Uint(p[0]); ok {
				code, _ := sys.Uint(p[1])
				t.Last = &Last{at, code}
			}
		}
		if _, err := os.Stat(links.Revoked(h.runDir(), id)); err == nil {
			t.State = "revoked"
			continue
		}
		l, _ := links.Load(f, h.runDir())
		if l == nil {
			t.State = "bad_file"
			continue
		}
		wg.Go(func() { h.testLink(l, t, test(id)) })
	}
	wg.Wait()
	return out
}

func (h *Hook) testLink(l *links.Link, t *LinkTest, test bool) {
	limit := 10 * time.Second
	if l.Tunnel {
		limit = 3 * time.Second
	}
	t0 := time.Now()
	var code int
	var word string
	if l.Tunnel {
		var body string
		code, body = l.Do(context.Background(), "GET", "/v1/decision?rid="+wire.RandHex(8)+"&wait=0", "", limit, 4096)
		word = jsonx.GetMap(body, "error")["error"]
	} else {
		// A window that is over, of a request nobody has: nothing is written and nobody rings.
		r := relay.End(context.Background(), relay.Over{Rid: wire.RandHex(8), Why: inWindow, To: []relay.Shown{{Link: l}}}, limit)
		code, word = r.Code, r.Links[l.ID]
	}
	t.HTTP, t.MS = code, time.Since(t0).Milliseconds()
	switch {
	case code == 0:
		t.State = "no_answer"
	case code == 410 || word == "revoked":
		t.State = "revoked"
	case code == 401 || code == 403 || word == "unauthorized":
		t.State = "refused"
	case code == 200 || (code == 404 && (word == "not-found" || word == "unknown")):
		t.State = "ok"
	default:
		t.State = "error"
	}
	if !test || t.State != "ok" {
		return
	}
	c := h.fork()
	c.MsgF = "This is a test alert from simpleterm-hook doctor."
	a := c.ingest(context.Background(), l, c.newEvent("test", wire.RandHex(8)), 0)
	t.Test = a.push
}

// AskState is where the usage asks of one agent stand.
type AskState struct {
	Agent     string `json:"agent"`
	CfgHash   string `json:"cfgHash"`
	At        int64  `json:"at,omitempty"`   // when the cache's values were true
	Last      int64  `json:"last,omitempty"` // when the last ask started
	Err       string `json:"err,omitempty"`
	Stopped   bool   `json:"stopped"`
	SignedOut bool   `json:"signed_out"`
}

// AskStates reads the ask files and the cache of the agents.
func AskStates(names []string) []AskState {
	out := []AskState{}
	h := New("notify", "")
	if h == nil {
		return out
	}
	for _, n := range names {
		a := usage.AccountOf(n)
		s := AskState{Agent: n, CfgHash: a.Hash()}
		slot := h.run("ask." + n + "." + s.CfgHash)
		s.Last, _ = sys.Uint(sys.Line(slot, 1))
		s.SignedOut = sys.IsFile(slot + ".auth")
		e, ok := usage.CacheIn(h.StDir).Load(a)
		if ok {
			s.At = e.At
			if e.Err != nil {
				s.Err = *e.Err
			}
		}
		if a := agents[n]; a != nil && a.probe() != nil {
			if exe := resolve(FindAgent(n)); exe != "" {
				if v := h.askVersion(n, exe); v != "" {
					s.Stopped = h.askStopped(n, v) || h.askFails(n, v) >= 3
				}
			}
		}
		if ok || s.Last > 0 || s.Stopped || s.SignedOut {
			out = append(out, s)
		}
	}
	return out
}

// TabState is what the tab detection says of the terminal doctor runs in.
type TabState struct {
	St  string `json:"st"`
	Why string `json:"why,omitempty"`
	Mux string `json:"mux,omitempty"`
	App bool   `json:"simpleterm"` // a SimpleTerm session
}

// Tab runs the tab detection.
func Tab() TabState {
	h := New("notify", "")
	if h == nil {
		return TabState{}
	}
	t := h.tab()
	return TabState{t.St, t.Why, t.Mux, os.Getenv("SIMPLETERM") == "1"}
}

// AlertState is the file of the sessions' alert levels.
type AlertState struct {
	File  string `json:"file"` // none, ok, newer or unreadable
	Lines int    `json:"lines"`
}

// Alerts looks at ~/.simpleterm/session-alerts.
func Alerts() AlertState {
	h := New("notify", "")
	if h == nil || sys.Size(h.alertFile()) < 0 {
		return AlertState{File: "none"}
	}
	s, err := sys.Head(h.alertFile(), alertsMax)
	head, rest, _ := strings.Cut(s, "\n")
	switch {
	case err != nil || !strings.HasPrefix(head, "v="):
		return AlertState{File: "unreadable"}
	case head != "v=1":
		return AlertState{File: "newer"}
	}
	return AlertState{File: "ok", Lines: strings.Count(rest, "\n")}
}
