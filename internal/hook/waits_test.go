package hook

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The ends of a session's kept waits reach its tunnels too (if/relay-wait-ends#alert-only,
// AhMunGa/simple-term#1541): Antigravity's answer to ask_question is told only by its next
// model call, which sends the app no state that would close the card.

func waitHook(t *testing.T) (*Hook, string, string) {
	t.Helper()
	h, _ := deliverHome(t, map[string]*fakeLink{"t1": newFake(t), "ra": newFake(t)})
	h.AwSid, h.AwWho, h.Ev = "s1", "m", evStop
	sp := wire.Spec{Lines: []jsonx.Line{{P: "req", T: 'o'}, {P: "req.id", T: 's', V: "st-" + h.Rid}}}
	h.Spec = &sp
	return h, h.Links[0], h.Links[1]
}

// endsOf are the results the session's ending hook queued for tunnels: link file to out and rrid.
func endsOf(t *testing.T, h *Hook) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, j := range h.jobs {
		if j.Kind != "results" {
			continue
		}
		for _, a := range j.To {
			got[a.File] = a.Ev.Spec.S("res.out") + " " + a.Ev.Spec.S("res.rrid") + " " + a.Ev.Spec.S("res.req")
		}
	}
	return got
}

func TestWaitEndsReachTunnels(t *testing.T) {
	// relays: what is written down for the relay link; before: the alert went out before the end.
	check := func(t *testing.T, h *Hook, tun, out string, before bool) {
		t.Helper()
		want := map[string]string{}
		if tun != "" {
			want[tun] = out + " " + h.Rid + " st-" + h.Rid
		}
		if got := endsOf(t, h); !maps.Equal(got, want) {
			t.Errorf("ends %v, want %v", got, want)
		}
		o, ok := readOwed(h.owedFile(h.Rid))
		if !ok || o.Why != out || o.Later == before || len(o.To) != 1 {
			t.Errorf("owed %+v", o)
		}
	}
	t.Run("alert-only", func(t *testing.T) {
		h, tun, _ := waitHook(t)
		h.keepAlert(h.Rid, "n")
		h.endWaits("terminal", false, "")
		check(t, h, tun, "terminal", false)
	})
	t.Run("session end, after the alert went", func(t *testing.T) {
		h, tun, _ := waitHook(t)
		h.keepAlert(h.Rid, "n")
		h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all"})
		h.Ev = evEnd
		h.endWaits("gone", false, "")
		check(t, h, tun, "gone", true)
	})
	// The session's level keeps the alert from the relay link: the tunnels still get it, and its end.
	t.Run("relays held", func(t *testing.T) {
		h, tun, relay := waitHook(t)
		id := strings.TrimSuffix(filepath.Base(relay), ".conf")
		if err := os.WriteFile(h.alertHeld(h.Rid), []byte("question "+id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.keepAlert(h.Rid, "n")
		h.endWaits("terminal", false, "")
		if got := endsOf(t, h); len(got) != 1 || !strings.HasPrefix(got[tun], "terminal ") || sys.IsFile(h.owedFile(h.Rid)) {
			t.Errorf("ends %v, want the tunnel's alone", got)
		}
	})
	// A tunnel whose link file went with its connection hears nothing; the relay does.
	t.Run("tunnel gone", func(t *testing.T) {
		h, tun, _ := waitHook(t)
		h.keepAlert(h.Rid, "n")
		h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all"})
		if err := os.Remove(tun); err != nil {
			t.Fatal(err)
		}
		h.endWaits("terminal", false, "")
		check(t, h, "", "terminal", true)
	})
}

// A request handed back to the window keeps every tunnel that was told: its card
// stays on the app until the answer in the window (if/relay-wait-ends#window).
func TestKeepTunnels(t *testing.T) {
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": newFake(t), "t2": newFake(t), "ra": newFake(t), "rb": newFake(t)})
	defer cancel()
	r.h.AwSid, r.h.AwWho, r.h.Agent = "s1", "m", "claude"
	took := answer{code: 200, push: "sent"}
	k["t1"].took, k["t1"].ans, k["t1"].rid = true, took, "1111111111111111"
	// A tunnel that never answered was not told.
	k["t2"].took, k["t2"].ans, k["t2"].rid = true, answer{push: "http000"}, "2222222222222222"
	r.keep()
	rec, err := os.ReadFile(r.h.run("aw.claude.s1.m." + r.h.Rid))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(rec), "\n") {
		if strings.HasPrefix(l, "l ") {
			kept = append(kept, l)
		}
	}
	want := []string{"l 1111111111111111 " + k["t1"].l.File}
	if strings.Join(kept, "|") != strings.Join(want, "|") {
		t.Errorf("kept %q, want %q", kept, want)
	}
	// And they are the links the request's own end tells.
	ends := endsTo(r.ends("window", nil, ""))
	if len(ends) != 1 || ends[k["t1"].l.File] != "window" {
		t.Errorf("window ends %v", ends)
	}
}

func TestTold(t *testing.T) {
	tun, relay := &links.Link{File: filepath.Join("x", "t"), Tunnel: true}, &links.Link{File: filepath.Join("x", "r")}
	ok := answer{code: 200, push: "sent"}
	for _, c := range []struct {
		name string
		k    reqLink
		want bool
	}{
		{"tunnel took", reqLink{l: tun, took: true, ans: ok}, true},
		{"tunnel suppressed", reqLink{l: tun, took: true, ans: answer{code: 200, push: "suppressed"}}, true},
		{"tunnel no answer", reqLink{l: tun, took: true, ans: answer{push: "http000"}}, false},
		{"tunnel replay on its way", reqLink{l: tun, inflight: true}, true},
		{"tunnel never sent", reqLink{l: tun}, false},
		{"relay took", reqLink{l: relay, ev: &Event{}, took: true, ans: ok}, true},
		{"relay no answer yet", reqLink{l: relay, ev: &Event{}}, true},
		{"relay no HTTP answer", reqLink{l: relay, ev: &Event{}, took: true, ans: answer{push: "http000"}}, true},
		{"relay a try of which got no answer", reqLink{l: relay, ev: &Event{}, took: true, lost: true, ans: answer{code: 200, push: "limited"}}, true},
		{"relay at its cap", reqLink{l: relay, ev: &Event{}, took: true, ans: answer{code: 200, push: "limited"}}, false},
		{"relay asked again", reqLink{l: relay, ev: &Event{}, took: true, rejects: 1, ans: answer{code: 200, push: "limited"}}, true},
		{"relay refused", reqLink{l: relay, ev: &Event{}, took: true, ans: answer{code: 400, push: "http400"}}, false},
		{"relay not sealed", reqLink{l: relay, ev: &Event{}, took: true, ans: answer{push: "seal"}}, false},
		{"relay not the request's", reqLink{l: relay}, false},
	} {
		if got := c.k.told() || c.k.mayShow(); got != c.want {
			t.Errorf("%s: told %v, want %v", c.name, got, c.want)
		}
	}
}
