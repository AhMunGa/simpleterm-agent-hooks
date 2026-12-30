// Package ways hands a person's decision to a coding agent whose own window asks for it, for that very request.
//
// No hook is held for it: the agent's own policy has run by then, so a call that it allows by itself never waits for
// anybody. The agent takes the answer over a way of its own that names the request, and turns down one for a request
// that is over: what comes late, twice or after another window took its place changes nothing (SimpleTerm
// if/event-decision#ways).
package ways

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Choice is what the person decided.
type Choice struct {
	Allow   bool
	Reason  string    // of a denial, what the agent is told
	Answers []Written // of a question: one for each, in their order
}

// Written is the answer to one question: the options picked, by their place, and what was typed.
type Written struct {
	Picks []int
	Text  string
}

// Outcome is what became of a decision that was handed over.
type Outcome int

const (
	// Not: the agent did not get it, and its window stands as before.
	Not Outcome = iota
	// Took: the agent has it, for the request it was made for.
	Took
	// Late: that request was over, or is another by now. Nothing was done.
	Late
)

// Kind is what a request takes as its answer.
type Kind int

const (
	Other      Kind = iota // nothing that can be handed over
	Permission             // yes or no
	Question               // a choice or words for each question
)

// ErrGone: the agent no longer knows of the request, or of its session.
var ErrGone = errors.New("gone")

// callFor is how long one call to an agent on this machine may take.
const callFor = 5 * time.Second

// openFor is how long a server may take to say what is open: the hook that asks has an alert to send all the same.
const openFor = 2 * time.Second

// readPrivate reads a small file of the user's own that is closed to others: it names a server and what opens it.
func readPrivate(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > 64<<10 || !sys.Private(st) {
		return nil, errors.New("not private")
	}
	return os.ReadFile(path)
}

// call makes one request and gives the status and the body, 8 MiB at most.
func call(ctx context.Context, c *http.Client, r *http.Request) (int, []byte, error) {
	ctx, stop := context.WithTimeout(ctx, callFor)
	defer stop()
	resp, err := c.Do(r.WithContext(ctx))
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, b, err
}

// direct never leaves the address it was given: no proxy, no redirect.
func direct(t *http.Transport) *http.Client {
	t.Proxy = nil
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
