package ways

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// agyStand is agy's server as measured on 1.6.6: a step takes one answer while it waits, and refuses every other.
type agyStand struct {
	*httptest.Server
	mu     sync.Mutex
	step   int64
	asks   string // what the step asks, "": it waits for nothing
	given  []map[string]any
	hidden atomic.Int32 // calls without the token
	cut    bool         // the answer is taken and the connection cut
	before func()       // comes between the look at the step and its answer
}

const agyConv, agyTraj = "11111111-2222-4333-8444-555555555555", "99999999-2222-4333-8444-555555555555"

func shellAsk(cmd string) string {
	return fmt.Sprintf(`{"permission":{"resource":{"action":"command","target":%q},"actionDescription":"run"}}`, cmd)
}

func newAgyStand(t *testing.T, asks string) (*agyStand, string) {
	s := &agyStand{step: 6, asks: asks}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	app := t.TempDir()
	s.register(t, app, "cli_1.json", os.Getpid(), 0o600)
	return s, app
}

func (s *agyStand) register(t *testing.T, app, name string, pid int, mode os.FileMode) {
	port := s.URL[strings.LastIndexByte(s.URL, ':')+1:]
	if err := os.MkdirAll(filepath.Join(app, "daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(app, "daemon", name)
	if err := os.WriteFile(f, []byte(fmt.Sprintf(`{"httpPort":%s,"csrfToken":"stand-in","pid":%d}`, port, pid)), mode); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(f, mode)
}

func (s *agyStand) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Codeium-Csrf-Token") != "stand-in" {
		s.hidden.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in struct {
		CascadeID   string
		StepOffset  int64
		Interaction map[string]any
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.CascadeID != agyConv {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch filepath.Base(r.URL.Path) {
	case "GetCascadeTrajectorySteps":
		s.mu.Lock()
		status, asks := "CORTEX_STEP_STATUS_DONE", ""
		if s.asks != "" {
			status, asks = "CORTEX_STEP_STATUS_WAITING", `,"requestedInteraction":`+s.asks
		}
		s.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"steps":[{"status":%q,"metadata":{"sourceTrajectoryStepInfo":{"trajectoryId":%q,"stepIndex":%d}}%s}]}`,
			status, agyTraj, in.StepOffset, asks)
	case "HandleCascadeUserInteraction":
		if s.before != nil {
			s.before()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.asks == "" || in.Interaction["trajectoryId"] != agyTraj || in.Interaction["stepIndex"] != float64(s.step) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"unknown","message":"input not registered for step"}`))
			return
		}
		s.asks, s.given = "", append(s.given, in.Interaction)
		if s.cut {
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte("{}"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *agyStand) set(asks string) { s.mu.Lock(); s.asks = asks; s.mu.Unlock() }

func findAgy(t *testing.T, app string) (*Agy, AgyAsk) {
	t.Helper()
	a, ask, err := FindAgy(context.Background(), app, os.Getpid(), agyConv, 6)
	if err != nil {
		t.Fatal(err)
	}
	return a, ask
}

func TestAgyAnswersItsStep(t *testing.T) {
	for _, c := range []struct {
		choice Choice
		want   string
	}{
		{Choice{Allow: true}, `{"allow":true,"scope":"PERMISSION_SCOPE_ONCE"}`},
		{Choice{}, `{"allow":false}`},
		{Choice{Reason: "use the \"old\" one"}, `{"allow":false,"userDenyInstruction":"use the \"old\" one"}`},
	} {
		s, app := newAgyStand(t, shellAsk("npm test"))
		a, ask := findAgy(t, app)
		if !ask.Waits || ask.Kind != Permission {
			t.Fatalf("ask %+v", ask)
		}
		if got := a.Hand(context.Background(), ask, c.choice); got != Took {
			t.Errorf("%+v: %v", c.choice, got)
		}
		if b, _ := json.Marshal(s.given[0]["permission"]); string(b) != c.want {
			t.Errorf("gave %s, want %s", b, c.want)
		}
		if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Late || len(s.given) != 1 {
			t.Errorf("the same again: %v, %d given", got, len(s.given))
		}
	}
}

// What was decided for one window is never given to another, though the step is the same.
func TestAgyAsksForSomethingElse(t *testing.T) {
	s, app := newAgyStand(t, shellAsk("ls"))
	a, ask := findAgy(t, app)
	s.set(shellAsk("rm -rf build"))
	if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Late || len(s.given) != 0 {
		t.Errorf("another request of the step: %v, given %v", got, s.given)
	}
	s.set("")
	if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Late || len(s.given) != 0 {
		t.Errorf("answered at the terminal: %v", got)
	}
}

// The person answers at the terminal between our look and our answer: agy refuses ours.
func TestAgyAnsweredMeanwhile(t *testing.T) {
	s, app := newAgyStand(t, shellAsk("ls"))
	a, ask := findAgy(t, app)
	s.before = func() { s.set("") }
	if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Late || len(s.given) != 0 {
		t.Errorf("%v, given %v", got, s.given)
	}
}

func TestAgyOneOfManyAnswers(t *testing.T) {
	s, app := newAgyStand(t, shellAsk("ls"))
	a, ask := findAgy(t, app)
	var took atomic.Int32
	var wg sync.WaitGroup
	for n := range 16 {
		wg.Go(func() {
			if a.Hand(context.Background(), ask, Choice{Allow: n%2 == 0}) == Took {
				took.Add(1)
			}
		})
	}
	wg.Wait()
	if took.Load() != 1 || len(s.given) != 1 {
		t.Errorf("%d took it, %d given", took.Load(), len(s.given))
	}
}

func TestAgyCutOff(t *testing.T) {
	s, app := newAgyStand(t, shellAsk("ls"))
	a, ask := findAgy(t, app)
	s.cut = true
	if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Took {
		t.Errorf("taken, and the connection cut: %v", got)
	}
	s, app = newAgyStand(t, shellAsk("ls"))
	a, ask = findAgy(t, app)
	s.Close()
	if got := a.Hand(context.Background(), ask, Choice{Allow: true}); got != Not {
		t.Errorf("no server: %v", got)
	}
}

func TestAgyQuestions(t *testing.T) {
	const q = `{"askQuestion":{"questions":[{"question":"Which?","options":[{"id":"o1","text":"red"},{"id":"o2","text":"blue"}]},
		{"question":"Why?","isMultiSelect":true,"options":[{"id":"a","text":"x"},{"id":"b","text":"y"}]}]}}`
	s, app := newAgyStand(t, q)
	a, ask := findAgy(t, app)
	if ask.Kind != Question {
		t.Fatalf("%+v", ask)
	}
	for _, bad := range []Choice{{Allow: true}, {Allow: true, Answers: []Written{{Picks: []int{2}}, {Text: "z"}}}, {Allow: true, Answers: []Written{{Picks: []int{0}}, {}}},
		{Allow: true, Answers: []Written{{Picks: []int{0, 1}}, {Text: "z"}}}} { // (two for a question that takes one)
		if got := a.Hand(context.Background(), ask, bad); got != Not || len(s.given) != 0 {
			t.Errorf("%+v: %v", bad, got)
		}
	}
	if got := a.Hand(context.Background(), ask, Choice{Allow: true, Answers: []Written{{Picks: []int{1}}, {Picks: []int{0, 1}, Text: "both"}}}); got != Took {
		t.Fatal(got)
	}
	b, _ := json.Marshal(s.given[0]["askQuestion"])
	for _, want := range []string{`"selectedOptionIds":["o2"]`, `"selectedOptionIds":["a","b"]`, `"writeInResponse":"both"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s not in %s", want, b)
		}
	}
}

// Only the user's own file, closed to others, of a process that runs, names a server.
func TestAgyServers(t *testing.T) {
	s, app := newAgyStand(t, shellAsk("ls"))
	_ = os.RemoveAll(filepath.Join(app, "daemon"))
	s.register(t, app, "open.json", os.Getpid(), 0o644)
	s.register(t, app, "gone.json", 1<<22+7, 0o600)
	if _, _, err := FindAgy(context.Background(), app, os.Getpid(), agyConv, 6); err == nil && os.PathSeparator == '/' {
		t.Error("a file open to others, or of a process that ended, was used")
	}
	// A server that several windows share: another process than the hook's.
	s.register(t, app, "shared.json", os.Getppid(), 0o600)
	if _, ask, err := FindAgy(context.Background(), app, os.Getpid(), agyConv, 6); err != nil || !ask.Waits {
		t.Errorf("shared: %v", err)
	}
	if _, _, err := FindAgy(context.Background(), app, os.Getpid(), "00000000-0000-4000-8000-000000000000", 6); err == nil {
		t.Error("another conversation was found")
	}
	if s.hidden.Load() != 0 {
		t.Error(strconv.Itoa(int(s.hidden.Load())) + " calls without the token")
	}
}
