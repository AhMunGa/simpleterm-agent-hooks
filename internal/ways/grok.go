package ways

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Grok Build runs a session in a daemon of its own, one for each window or one that they share, and the window asks what
// the daemon has open [measured 2.0.25; on Windows 2.0.31]. The daemon listens on a socket, on Windows a named pipe, that the
// user alone can open. It tells every request that waits in a session, whole and under an id, and takes the answer for that
// id: ACCEPTED, or ALREADY_RESOLVED and NOT_FOUND for one that is over. A hook's "allow" is none (its own guide says so: 10-hooks.md).

const grokService = "http://grok/agent.v1.AgentHostService/"

// GrokAsk is a request that waits in a session.
type GrokAsk struct {
	ID      string
	Session string
	Kind    Kind
	Call    string // the id of the tool call
	// What: shell, edit, delete, read, fetch, search, mcp or other, with what is asked in Fields (tool, command, path, before,
	// after, url, query, title, server, name, args).
	What      string
	Fields    map[string]string
	Questions []GrokQuestion
	// Grok asks for some of these as a query of its own, whose answer goes by its kind and carries its number.
	query  string
	number int64
}

// GrokQuestion is one of a request's questions.
type GrokQuestion struct {
	ID            string
	Prompt        string
	AllowMultiple bool
	Options       []struct{ ID, Label string }
}

// Grok is a daemon that has a session, and what waits there, which it tells as it changes.
type Grok struct {
	Socket  string
	session string
	c       *http.Client
	stop    context.CancelFunc

	mu    sync.Mutex
	open  []GrokAsk
	heard bool  // the list was told
	err   error // the daemon tells no more
	first chan struct{}
}

// GrokSockets are the sockets a session's daemon may listen on, those of the processes above this one first. home is
// Grok's folder.
func GrokSockets(home string, above []int) (out []string) {
	dir := filepath.Join(home, "agent-host")
	for _, p := range above {
		out = append(out, filepath.Join(dir, "daemon-"+strconv.Itoa(p)+".sock"))
	}
	globs := []string{filepath.Join(dir, "daemon*.sock"), filepath.Join(home, "leader*.sock.daemon")}
	if !sys.Windows {
		// A path that is too long for a socket has it in a folder of the user's own. (A pipe's file has no such limit, and
		// nothing would say whose a folder of that name is there.)
		globs = append(globs, filepath.Join(os.TempDir(), "grok-"+strconv.Itoa(os.Getuid()), "daemon-*.sock"))
	}
	for _, g := range globs {
		fs, _ := filepath.Glob(g)
		out = append(out, fs...)
	}
	var there []string
	for _, f := range out {
		if !slices.Contains(there, f) && grokOwn(f) {
			there = append(there, f)
		}
	}
	return there
}

// grokOwn tells whether f is a way in that only the user has: the socket, or on Windows the plain file that names the pipe.
func grokOwn(f string) bool {
	st, err := os.Lstat(f)
	if err != nil || !sys.Private(st) {
		return false
	} else if sys.Windows {
		return st.Mode().IsRegular()
	}
	return st.Mode()&os.ModeSocket != 0
}

// FindGrok are the daemons behind sockets that have the session, asked side by side: one that does not answer (it was
// stopped, say) holds up none. Close ends each.
func FindGrok(ctx context.Context, sockets []string, session string) (out []*Grok) {
	found := make([]*Grok, len(sockets))
	var wg sync.WaitGroup
	for k, s := range sockets {
		wg.Go(func() { found[k], _ = OpenGrok(ctx, s, session) })
	}
	wg.Wait()
	for _, g := range found {
		if g != nil {
			out = append(out, g)
		}
	}
	return out
}

// OpenGrok is the daemon behind socket, which has the session.
func OpenGrok(ctx context.Context, socket, session string) (*Grok, error) {
	if !grokOwn(socket) {
		return nil, errors.New("not the user's own")
	}
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	// (What it dials ends with run. The client itself lets go of an idle connection alone, which one is not yet as its call ends.)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := dialGrok(ctx, socket)
		if err == nil {
			context.AfterFunc(run, func() { _ = c.Close() })
		}
		return c, err
	}
	g := &Grok{Socket: socket, session: session, stop: stop, first: make(chan struct{}), c: direct(&http.Transport{Protocols: &p, DialContext: dial})}
	go g.listen(run)
	wait, done := context.WithTimeout(ctx, openFor)
	defer done()
	select {
	case <-g.first:
	case <-wait.Done():
		stop()
		return nil, wait.Err()
	}
	if _, err := g.Open(); err != nil {
		stop()
		return nil, err
	}
	return g, nil
}

// Close ends the connection.
func (g *Grok) Close() { g.stop() }

// Open is what waits in the session now; an error where the daemon tells no more (it ended, or the session closed).
func (g *Grok) Open() ([]GrokAsk, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.open), g.err
}

// listen reads what waits, told whole at the start and at each change, until the daemon or the session ends.
func (g *Grok) listen(ctx context.Context) {
	over := func(err error) {
		g.mu.Lock()
		if g.err = err; !g.heard {
			g.heard = true
			close(g.first)
		}
		g.mu.Unlock()
	}
	in, _ := json.Marshal(map[string]string{"sessionId": g.session})
	r, err := http.NewRequestWithContext(ctx, "POST", grokService+"WatchSessionInteractions", bytes.NewReader(frame(in)))
	if err != nil {
		over(err)
		return
	}
	r.Header.Set("Content-Type", "application/connect+json")
	r.Header.Set("Connect-Protocol-Version", "1")
	resp, err := g.c.Do(r)
	if err != nil {
		over(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		over(errors.New("http " + strconv.Itoa(resp.StatusCode)))
		return
	}
	for {
		var head [5]byte
		if _, err = io.ReadFull(resp.Body, head[:]); err != nil {
			over(err)
			return
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > 32<<20 {
			over(errors.New("too large"))
			return
		}
		b := make([]byte, n)
		if _, err = io.ReadFull(resp.Body, b); err != nil {
			over(err)
			return
		}
		if head[0]&2 != 0 { // the end of the stream, with why
			over(ErrGone)
			return
		}
		var got struct {
			Snapshot, State *struct{ Interactions []json.RawMessage }
		}
		if json.Unmarshal(b, &got) != nil {
			continue
		}
		list := got.Snapshot
		if got.State != nil {
			list = got.State
		}
		if list == nil {
			continue
		}
		var open []GrokAsk
		for _, i := range list.Interactions {
			if a, ok := grokAsk(g.session, i); ok {
				open = append(open, a)
			}
		}
		g.mu.Lock()
		if g.open = open; !g.heard {
			g.heard = true
			close(g.first)
		}
		g.mu.Unlock()
	}
}

func frame(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b))), b...)
}

func grokAsk(session string, raw json.RawMessage) (a GrokAsk, ok bool) {
	type web struct {
		Args struct{ URL, SearchTerm, ToolCallID string }
	}
	var i struct {
		InteractionID string
		ExecApproval  *struct {
			ToolCallID   string
			HookToolName string
			Operation    map[string]json.RawMessage
		}
		InteractionQuery struct {
			ID                          int64
			AskQuestionInteractionQuery *struct {
				Args       struct{ Questions []GrokQuestion }
				ToolCallID string
			}
			WebFetchRequestQuery, WebSearchRequestQuery *web
		}
	}
	if json.Unmarshal(raw, &i) != nil || i.InteractionID == "" {
		return a, false
	}
	a = GrokAsk{ID: i.InteractionID, Session: session, What: "other", Fields: map[string]string{}, number: i.InteractionQuery.ID}
	if q := i.InteractionQuery.AskQuestionInteractionQuery; q != nil && len(q.Args.Questions) > 0 {
		a.Kind, a.Call, a.What, a.Questions = Question, q.ToolCallID, "question", q.Args.Questions
	} else if q := i.InteractionQuery.WebFetchRequestQuery; q != nil {
		a.Kind, a.Call, a.What, a.query, a.Fields["url"] = Permission, q.Args.ToolCallID, "fetch", "webFetchRequestResponse", q.Args.URL
	} else if q := i.InteractionQuery.WebSearchRequestQuery; q != nil {
		a.Kind, a.Call, a.What, a.query, a.Fields["query"] = Permission, q.Args.ToolCallID, "search", "webSearchRequestResponse", q.Args.SearchTerm
	}
	if i.ExecApproval == nil {
		return a, true
	}
	a.Kind, a.Call, a.Fields["tool"] = Permission, i.ExecApproval.ToolCallID, i.ExecApproval.HookToolName
	// One of the operation's fields has the details, under its own name. (A change is its before and after: diffString is the new
	// text alone.)
	for name, what := range map[string]string{"shell": "shell", "write": "edit", "delete": "delete", "read": "read", "mcp": "mcp", "tool": "other", "task": "other"} {
		var d struct {
			Command, Path, Before, After, Title, Description, ToolName, ProviderIdentifier string
			Args                                                                           json.RawMessage
		}
		b, is := i.ExecApproval.Operation[name]
		if !is || json.Unmarshal(b, &d) != nil {
			continue
		}
		a.What = what
		for k, v := range map[string]string{"command": d.Command, "path": d.Path, "before": d.Before, "after": d.After, "title": d.Title + d.Description,
			"server": d.ProviderIdentifier, "name": d.ToolName, "args": string(d.Args)} { // (one of title and description, by the kind)
			if v != "" {
				a.Fields[k] = v
			}
		}
	}
	return a, true
}

// answer is what the daemon takes for c, nil where that is no answer to the request.
func (a GrokAsk) answer(c Choice) map[string]any {
	no := map[string]any{}
	if c.Reason != "" {
		no["reason"] = c.Reason
	}
	to := func(query string, result any) map[string]any {
		return map[string]any{"interactionResponse": map[string]any{"id": a.number, query: result}}
	}
	switch {
	case a.query != "" && c.Allow:
		return to(a.query, map[string]any{"approved": map[string]any{}})
	case a.query != "":
		return to(a.query, map[string]any{"rejected": no})
	case a.Kind == Permission:
		no["approved"] = c.Allow
		return map[string]any{"execApproval": no}
	case a.Kind != Question:
		return nil
	}
	result := map[string]any{"rejected": no}
	if c.Allow {
		if len(c.Answers) != len(a.Questions) {
			return nil
		}
		var said []map[string]any
		for k, q := range a.Questions {
			w, picks := c.Answers[k], []string{}
			for _, p := range w.Picks {
				if p < 0 || p >= len(q.Options) {
					return nil
				}
				picks = append(picks, q.Options[p].ID)
			}
			if (len(picks) == 0 && w.Text == "") || (len(picks) > 1 && !q.AllowMultiple) {
				return nil
			}
			said = append(said, map[string]any{"questionId": q.ID, "selectedOptionIds": picks, "freeformText": w.Text})
		}
		result = map[string]any{"success": map[string]any{"answers": said}}
	}
	return to("askQuestionInteractionResponse", map[string]any{"result": result})
}

// Hand gives request a its answer.
func (g *Grok) Hand(ctx context.Context, a GrokAsk, c Choice) Outcome {
	answer := a.answer(c)
	if answer == nil {
		return Not
	}
	answer["sessionId"], answer["interactionId"] = a.Session, a.ID
	in, _ := json.Marshal(answer)
	r, err := http.NewRequest("POST", grokService+"RespondToInteraction", bytes.NewReader(in))
	if err != nil {
		return Not
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Connect-Protocol-Version", "1")
	code, b, err := call(ctx, g.c, r)
	var said struct{ Status string }
	switch {
	case err == nil && code == http.StatusOK && json.Unmarshal(b, &said) == nil:
		switch said.Status {
		case "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED":
			return Took
		case "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED", "AGENT_HOST_INTERACTION_RESPONSE_STATUS_NOT_FOUND":
			return Late
		}
	case err == nil && code == http.StatusNotFound:
		return Late // the session is closed
	}
	return Not
}
