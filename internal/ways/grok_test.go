//go:build !windows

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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// grokStand is Grok's daemon as measured on 2.0.25: HTTP/2 on a socket, what waits in a session told whole at each change,
// and an answer taken once by its id.
type grokStand struct {
	mu    sync.Mutex
	open  []string // ids
	over  map[string]bool
	given []map[string]any
	tell  chan struct{}
	sock  string
	srv   *http.Server
}

const grokSession = "357ab2af-facf-4028-89f4-f41415707314"

func newGrokStand(t *testing.T, ids ...string) *grokStand {
	home, err := os.MkdirTemp("/tmp", "stg") // (a socket's path is short)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	s := &grokStand{open: ids, over: map[string]bool{}, tell: make(chan struct{}, 16), sock: filepath.Join(home, "agent-host", "daemon-7.sock")}
	if err = os.Mkdir(filepath.Dir(s.sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", s.sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(s.sock, 0o600)
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	s.srv = &http.Server{Protocols: &p, Handler: http.HandlerFunc(s.serve)}
	go s.srv.Serve(l)
	t.Cleanup(func() { _ = s.srv.Close() })
	return s
}

func (s *grokStand) list() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var is []string
	for _, id := range s.open {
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
	g, err := FindGrok(context.Background(), GrokSockets(filepath.Dir(filepath.Dir(s.sock)), []int{7}), grokSession)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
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
		open[0].Fields["command"] != "cp a one:host:1" || open[0].Fields["folder"] != "/w" {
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
		`{"askQuestionInteractionResponse":{"result":{"success":{"answers":[{"freeformText":"green","questionId":"c","selectedOptionIds":[]},{"freeformText":"","questionId":"s","selectedOptionIds":["1","2"]}]}}}}`,
		`{"askQuestionInteractionResponse":{"result":{"rejected":{"reason":"later"}}}}`,
	} {
		if b, _ := json.Marshal(s.given[k]["interactionResponse"]); string(b) != want {
			t.Errorf("gave %s\nwant %s", b, want)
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
	if _, err := FindGrok(context.Background(), []string{s.sock}, grokSession); err == nil {
		t.Error("found behind a socket nobody listens on")
	}
}

func TestGrokSockets(t *testing.T) {
	s := newGrokStand(t)
	home := filepath.Dir(filepath.Dir(s.sock))
	if _, err := FindGrok(context.Background(), []string{s.sock}, "00000000-0000-4000-8000-000000000000"); err == nil {
		t.Error("a daemon without the session was taken")
	}
	_ = os.Chmod(s.sock, 0o666)
	if got := GrokSockets(home, nil); len(got) != 0 {
		t.Errorf("a socket open to others: %v", got)
	}
	_ = os.Chmod(s.sock, 0o600)
	_ = os.WriteFile(filepath.Join(home, "agent-host", "daemon-8.sock"), nil, 0o600)
	if got := GrokSockets(home, []int{8, 7}); !slices.Equal(got, []string{s.sock}) {
		t.Errorf("a file that is no socket: %v", got)
	}
}
