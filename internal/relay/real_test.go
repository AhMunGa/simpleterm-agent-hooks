package relay

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// TestAgainstARelay speaks with a relay that runs: SIMPLETERM_TEST_RELAY is "<address> <link id> <link secret> <device
// key>" of a device it knows, and "asks" at the end where it has no sockets. The simple-term repository starts one of
// each kind and calls this.
func TestAgainstARelay(t *testing.T) {
	f := strings.Fields(os.Getenv("SIMPLETERM_TEST_RELAY"))
	if len(f) < 4 {
		t.Skip("no relay")
	}
	l, key := &links.Link{URL: f[0], ID: f[1], Secret: f[2]}, f[3]
	quickest := 700 * time.Millisecond
	if len(f) > 4 {
		quickest = 5 * time.Second
	}
	env := wire.Seal(`{"v":2}`, strings.Repeat("a", 64), strings.Repeat("b", 64), "")
	rid, name := wire.RandHex(8), wire.RandHex(32)
	ask := Event{Rid: rid, Ev: "permission", Wait: 60, To: []Env{{l, env}, {&links.Link{URL: l.URL, ID: wire.RandHex(16), Secret: l.Secret}, env}}}
	r := Ingest(t.Context(), ask, 10*time.Second)
	if r.Code != 200 || r.Links[l.ID] != "sent" || r.Links[ask.To[1].Link.ID] != "unauthorized" {
		t.Fatalf("%+v", r)
	}
	ask.To = ask.To[1:]
	if r = Ingest(t.Context(), ask, 10*time.Second); r.Code != 401 || r.Err != "unauthorized" {
		t.Errorf("a link nobody knows, alone: %+v", r)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	news := make(chan Bell, 64)
	go Hear(ctx, Watch{Base: l.URL, Bell: name, Link: l, Say: func(b Bell) { news <- b }})
	until := func(what string, limit time.Duration, is func(Bell) bool) Bell {
		t.Helper()
		began, end := time.Now(), time.After(limit)
		for {
			select {
			case b := <-news:
				if is(b) {
					t.Logf("%s after %d ms", what, time.Since(began).Milliseconds())
					return b
				}
			case <-end:
				t.Fatalf("%s was not heard within %s", what, limit)
			}
		}
	}
	until("the empty bell", 5*time.Second, func(b Bell) bool { return len(b.Answers) == 0 && b.End == "" })
	time.Sleep(time.Second)
	id := wire.RandHex(16)
	press := `{"v":1,"rid":"` + rid + `","bell":"` + name + `","id":"` + id + `","until":` + strconv.FormatInt(time.Now().Add(time.Minute).UnixMilli(), 10) + `,"decision":"allow","dmac":"` + strings.Repeat("c", 64) + `"}`
	if code, body := links.Call(t.Context(), "POST", l.URL+"/v1/decide", l.ID+"."+key, press, 5*time.Second, 4096); code != 200 {
		t.Fatalf("the press: %d %s", code, body)
	}
	b := until("the press", quickest, func(b Bell) bool { return len(b.Answers) == 1 })
	if a := b.Answers[0]; a.Link != l.ID || a.ID != id || a.Decision != "allow" || a.At == 0 {
		t.Errorf("%+v", a)
	}

	over := Over{Rid: rid, Why: "window", Bell: name, To: []Shown{{l, rid}}}
	if r = End(t.Context(), over, 10*time.Second); r.Code != 200 || len(r.Unread) != 1 || r.Unread[0].ID != id {
		t.Errorf("a window over an answer nobody read: %+v", r)
	}
	over.Read = []string{id}
	if r = End(t.Context(), over, 10*time.Second); r.Code != 200 || r.Unread != nil {
		t.Errorf("a window: %+v", r)
	}
	until("the window", quickest, func(b Bell) bool { return b.End == "window" })
	over.Why, over.By, over.ID, over.Read = "applied", l.ID, id, nil
	if r = End(t.Context(), over, 10*time.Second); r.Code != 200 {
		t.Errorf("applied: %+v", r)
	}
	until("the end", quickest, func(b Bell) bool { return b.End == "applied" })
	// The same again changes nothing: a child and a later hook may both say it.
	if r = End(t.Context(), Over{Rid: rid, Why: "gone", Bell: name, To: []Shown{{l, rid}}}, 10*time.Second); r.Code != 200 {
		t.Errorf("a second end: %+v", r)
	}
	if b, code := Read(t.Context(), l.URL, name, 5*time.Second); code != 200 || b.End != "applied" {
		t.Errorf("the first end stands: %d %+v", code, b)
	}
	// How the doctor tries a link: nothing rings.
	r = End(t.Context(), Over{Rid: wire.RandHex(8), Why: "window", To: []Shown{{l, ""}}}, 10*time.Second)
	t.Logf("a link that is tried: %+v", r)
}
