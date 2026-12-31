package ways

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// grokStand is Grok's daemon as measured on 2.0.25: HTTP/2 on a socket (listenGrok), what waits in a session told whole at each change,
// and an answer taken once by its id.
type grokStand struct {
	mu    sync.Mutex
	open  []string // ids
	over  map[string]bool
	given []map[string]any
	tell  chan struct{}
	sock  string
	srv   *http.Server
	conns atomic.Int32 // open
}

const grokSession = "357ab2af-facf-4028-89f4-f41415707314"

func newGrokStand(t *testing.T, ids ...string) *grokStand {
	home, err := os.MkdirTemp(grokTemp, "stg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	s := &grokStand{open: ids, over: map[string]bool{}, tell: make(chan struct{}, 16), sock: filepath.Join(home, "agent-host", "daemon-7.sock")}
	if err = os.Mkdir(filepath.Dir(s.sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := listenGrok(s.sock)
	if err != nil {
		t.Fatal(err)
	}
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	s.srv = &http.Server{Protocols: &p, Handler: http.HandlerFunc(s.serve)}
	go s.srv.Serve(counted{l, &s.conns})
	t.Cleanup(func() { _ = s.srv.Close() })
	return s
}

// grokOthers are requests of other kinds, by their messages in the program (AgentHostApproval*Details, WebFetchRequestQuery).
var grokOthers = map[string]string{
	"write": `{"interactionId":%q,"execApproval":{"toolCallId":"c1","operation":{"type":"WRITE","write":{"path":"/w/a","diffString":"two","before":"one\n","after":"two\n"}}}}`,
	"gone":  `{"interactionId":%q,"execApproval":{"toolCallId":"c2","operation":{"type":"DELETE","delete":{"path":"/w/b"}}}}`,
	"mcp":   `{"interactionId":%q,"execApproval":{"toolCallId":"c3","operation":{"type":"MCP","mcp":{"toolName":"put","providerIdentifier":"db","args":{"k":1}}}}}`,
	"tool":  `{"interactionId":%q,"execApproval":{"toolCallId":"c4","operation":{"type":"TOOL","tool":{"toolName":"Goal","title":"Set a goal"}}}}`,
	"fetch": `{"interactionId":%q,"interactionQuery":{"id":3,"webFetchRequestQuery":{"args":{"url":"https://e.test/x","toolCallId":"c5"}}}}`,
	"find":  `{"interactionId":%q,"interactionQuery":{"id":4,"webSearchRequestQuery":{"args":{"searchTerm":"go 1.27","toolCallId":"c6"}}}}`,
	"form":  `{"interactionId":%q,"mcpElicitation":{"message":"?"}}`,
}

func (s *grokStand) list() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var is []string
	for _, id := range s.open {
		if raw := grokOthers[id]; raw != "" {
			is = append(is, fmt.Sprintf(raw, id))
			continue
		}
		if strings.HasPrefix(id, "q") {
			is = append(is, fmt.Sprintf(`{"interactionId":%q,"interactionQuery":{"askQuestionInteractionQuery":{"args":{"title":"T","questions":[
				{"id":"c","prompt":"Which color?","options":[{"id":"r","label":"red"},{"id":"b","label":"blue"}]},
				{"id":"s","prompt":"Which sizes?","allowMultiple":true,"options":[{"id":"1","label":"S"},{"id":"2","label":"L"}]}]},"toolCallId":"call-q"}}}`, id))
			continue
		}
		is = append(is, fmt.Sprintf(`{"interactionId":%q,"turnId":"t","execApproval":{"toolCallId":"call-%s","operation":{"type":"SHELL","shell":{"command":"cp a %s","workingDirectory":"/w"}},"hookToolName":"Shell"}}`, id, id, id))
	}
	return []byte(`{"interactions":[` + strings.Join(is, ",") + `]}`)
}

func (s *grokStand) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	send := func(flag byte, what string) {
		h := binary.BigEndian.AppendUint32([]byte{flag}, uint32(len(what)))
		_, _ = w.Write(append(h, what...))
		w.(http.Flusher).Flush()
	}
	switch r.URL.Path {
	case "/agent.v1.AgentHostService/WatchSessionInteractions":
		w.Header().Set("Content-Type", "application/connect+json")
		if !strings.Contains(string(b), grokSession) {
			send(2, `{"error":{"code":"not_found"}}`)
			return
		}
		send(0, `{"snapshot":`+string(s.list())+"}")
		for {
			select {
			case <-r.Context().Done():
				return
			case <-s.tell:
				send(0, `{"state":`+string(s.list())+"}")
			}
		}
	case "/agent.v1.AgentHostService/RespondToInteraction":
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		id, _ := in["interactionId"].(string)
		s.mu.Lock()
		status := "NOT_FOUND"
		if in["sessionId"] == grokSession {
			if k := slices.Index(s.open, id); k >= 0 {
				s.open, s.over[id], status = slices.Delete(s.open, k, k+1), true, "ACCEPTED"
				s.given = append(s.given, in)
			} else if s.over[id] {
				status = "ALREADY_RESOLVED"
			}
		}
		s.mu.Unlock()
		if status == "ACCEPTED" {
			s.tell <- struct{}{}
		}
		_, _ = w.Write([]byte(`{"status":"AGENT_HOST_INTERACTION_RESPONSE_STATUS_` + status + `"}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func openStand(t *testing.T, s *grokStand) *Grok {
	t.Helper()
	gs := FindGrok(context.Background(), GrokSockets(filepath.Dir(filepath.Dir(s.sock)), []int{7}), grokSession)
	if len(gs) != 1 || gs[0].Socket != s.sock {
		t.Fatalf("%+v", gs)
	}
	t.Cleanup(gs[0].Close)
	return gs[0]
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func TestGrokAnswersOneRequest(t *testing.T) {
	s := newGrokStand(t, "one:host:1", "two:host:2")
	g := openStand(t, s)
	open, err := g.Open()
	if err != nil || len(open) != 2 || open[0].Kind != Permission || open[0].What != "shell" || open[0].Call != "call-one:host:1" ||
		open[0].Fields["command"] != "cp a one:host:1" {
		t.Fatalf("%v %+v", err, open)
	}
	if got := g.Hand(context.Background(), open[1], Choice{Reason: "not now"}); got != Took {
		t.Fatal(got)
	}
	if b, _ := json.Marshal(s.given[0]["execApproval"]); string(b) != `{"approved":false,"reason":"not now"}` || s.given[0]["interactionId"] != "two:host:2" {
		t.Errorf("gave %v", s.given)
	}
	eventually(t, "the answered request stays open", func() bool { o, _ := g.Open(); return len(o) == 1 && o[0].ID == "one:host:1" })
	// The same again, one that never was, and one of another session.
	other := open[0]
	other.ID = "never"
	stranger := open[0]
	stranger.Session = "00000000-0000-4000-8000-000000000000"
	for _, a := range []GrokAsk{open[1], other, stranger} {
		if got := g.Hand(context.Background(), a, Choice{Allow: true}); got != Late || len(s.given) != 1 {
			t.Errorf("%s: %v, %d given", a.ID, got, len(s.given))
		}
	}
	// A request that takes no yes or no is not answered.
	if got := g.Hand(context.Background(), GrokAsk{ID: "one:host:1", Session: grokSession}, Choice{Allow: true}); got != Not || len(s.given) != 1 {
		t.Errorf("another kind: %v", got)
	}
}

func TestGrokQuestions(t *testing.T) {
	s := newGrokStand(t, "q:0", "q:1")
	g := openStand(t, s)
	open, _ := g.Open()
	if len(open) != 2 || open[0].Kind != Question || open[0].Call != "call-q" || len(open[0].Questions) != 2 || open[0].Questions[1].Options[1].Label != "L" {
		t.Fatalf("%+v", open)
	}
	for _, bad := range []Choice{
		{Allow: true},
		{Allow: true, Answers: []Written{{Picks: []int{0}}, {}}},
		{Allow: true, Answers: []Written{{Picks: []int{2}}, {Picks: []int{0}}}},
		{Allow: true, Answers: []Written{{Picks: []int{0, 1}}, {Picks: []int{0}}}}, // several, where one is asked for
	} {
		if got := g.Hand(context.Background(), open[0], bad); got != Not || len(s.given) != 0 {
			t.Errorf("%+v: %v", bad, got)
		}
	}
	if got := g.Hand(context.Background(), open[0], Choice{Allow: true, Answers: []Written{{Text: "green"}, {Picks: []int{0, 1}}}}); got != Took {
		t.Fatal(got)
	}
	if got := g.Hand(context.Background(), open[1], Choice{Reason: "later"}); got != Took {
		t.Fatal(got)
	}
	for k, want := range []string{
		`{"id":0,"askQuestionInteractionResponse":{"result":{"success":{"answers":[{"freeformText":"green","questionId":"c","selectedOptionIds":[]},{"freeformText":"","questionId":"s","selectedOptionIds":["1","2"]}]}}}}`,
		`{"id":0,"askQuestionInteractionResponse":{"result":{"rejected":{"reason":"later"}}}}`,
	} {
		if b, _ := json.Marshal(s.given[k]["interactionResponse"]); !sameJSON(string(b), want) {
			t.Errorf("gave %s\nwant %s", b, want)
		}
	}
}

func sameJSON(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// Every kind says what an answer would let happen, and takes it in its own form; a form of an MCP server takes none.
func TestGrokKinds(t *testing.T) {
	for _, c := range []struct{ id, what, field, value, yes, no string }{
		{"write", "edit", "before", "one\n", `{"execApproval":{"approved":true}}`, `{"execApproval":{"approved":false,"reason":"no"}}`},
		{"gone", "delete", "path", "/w/b", `{"execApproval":{"approved":true}}`, `{"execApproval":{"approved":false,"reason":"no"}}`},
		{"mcp", "mcp", "args", `{"k":1}`, `{"execApproval":{"approved":true}}`, `{"execApproval":{"approved":false,"reason":"no"}}`},
		{"tool", "other", "title", "Set a goal", `{"execApproval":{"approved":true}}`, `{"execApproval":{"approved":false,"reason":"no"}}`},
		{"fetch", "fetch", "url", "https://e.test/x", `{"interactionResponse":{"id":3,"webFetchRequestResponse":{"approved":{}}}}`,
			`{"interactionResponse":{"id":3,"webFetchRequestResponse":{"rejected":{"reason":"no"}}}}`},
		{"find", "search", "query", "go 1.27", `{"interactionResponse":{"id":4,"webSearchRequestResponse":{"approved":{}}}}`,
			`{"interactionResponse":{"id":4,"webSearchRequestResponse":{"rejected":{"reason":"no"}}}}`},
		{"form", "other", "", "", "", ""},
	} {
		for _, allow := range []bool{true, false} {
			s := newGrokStand(t, c.id)
			g := openStand(t, s)
			open, _ := g.Open()
			if len(open) != 1 || open[0].What != c.what || open[0].Fields[c.field] != c.value || (open[0].Kind == Permission) != (c.yes != "") {
				t.Fatalf("%s: %+v", c.id, open)
			}
			want, how := c.no, Choice{Reason: "no"}
			if allow {
				want, how = c.yes, Choice{Allow: true}
			}
			got := g.Hand(context.Background(), open[0], how)
			if want == "" {
				if got != Not || len(s.given) != 0 {
					t.Errorf("%s: %v %v", c.id, got, s.given)
				}
				continue
			}
			if got != Took {
				t.Fatalf("%s: %v", c.id, got)
			}
			delete(s.given[0], "sessionId")
			delete(s.given[0], "interactionId")
			if b, _ := json.Marshal(s.given[0]); !sameJSON(string(b), want) {
				t.Errorf("%s gave %s\nwant %s", c.id, b, want)
			}
		}
	}
}

func TestGrokOneOfManyAnswers(t *testing.T) {
	s := newGrokStand(t, "one:host:1")
	g := openStand(t, s)
	open, _ := g.Open()
	var took atomic.Int32
	var wg sync.WaitGroup
	for n := range 16 {
		wg.Go(func() {
			if g.Hand(context.Background(), open[0], Choice{Allow: n%2 == 0}) == Took {
				took.Add(1)
			}
		})
	}
	wg.Wait()
	if took.Load() != 1 || len(s.given) != 1 {
		t.Errorf("%d took it, %d given", took.Load(), len(s.given))
	}
}

func TestGrokDaemonEnds(t *testing.T) {
	s := newGrokStand(t, "one:host:1")
	g := openStand(t, s)
	open, _ := g.Open()
	_ = s.srv.Close()
	eventually(t, "a daemon that ended still tells", func() bool { _, err := g.Open(); return err != nil })
	if got := g.Hand(context.Background(), open[0], Choice{Allow: true}); got != Not {
		t.Error(got)
	}
	if gs := FindGrok(context.Background(), []string{s.sock}, grokSession); len(gs) != 0 {
		t.Error("found behind a socket nobody listens on")
	}
}

// counted tells how many of a listener's connections are open.
type counted struct {
	net.Listener
	open *atomic.Int32
}

type countedConn struct {
	net.Conn
	over func()
}

func (l counted) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.open.Add(1)
	return countedConn{c, sync.OnceFunc(func() { l.open.Add(-1) })}, nil
}

func (c countedConn) Close() error { c.over(); return c.Conn.Close() }

// A daemon that is let go of, answered or not, or that says nothing in time, keeps no connection of ours.
func TestGrokLetsGo(t *testing.T) {
	s := newGrokStand(t, "one:host:1")
	for range 20 {
		g := openStand(t, s)
		open, _ := g.Open()
		if len(open) == 1 {
			g.Hand(context.Background(), open[0], Choice{Allow: true})
		}
		g.Close()
	}
	eventually(t, "closed, and still connected", func() bool { return s.conns.Load() == 0 })
	mute := filepath.Join(filepath.Dir(s.sock), "daemon-6.sock")
	l, err := listenGrok(mute)
	if err != nil {
		t.Fatal(err)
	}
	var ends, came atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			came.Add(1)
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close(); ends.Add(1) }()
		}
	}()
	defer l.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if g, err := OpenGrok(context.Background(), mute, grokSession); err == nil {
				g.Close()
				t.Error("one that says nothing was taken")
			}
		})
	}
	wg.Wait()
	eventually(t, "given up, and still connected", func() bool { return came.Load() == 8 && ends.Load() == 8 })
}
