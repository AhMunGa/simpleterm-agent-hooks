package ctl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Watch timings; tests shorten them.
var (
	pingEvery   = 20 * time.Second
	lifetime    = 30 * time.Minute // the app opens another watch when it still shows the session
	idleLimit   = 45 * time.Second // the service sends a heartbeat every 15 s
	retryFor    = 30 * time.Second // how long a lost service is looked for again
	settleDelay = 80 * time.Millisecond
)

// watchTypes are the events that change what the app shows.
var watchTypes = []string{
	"session.execution.started", "session.execution.succeeded", "session.execution.failed",
	"session.execution.interrupted", "session.inbox.enqueued", "session.inbox.delivered",
	"session.inbox.cancelled", "session.inbox.delivery.changed", "permission.asked",
	"permission.replied", "form.created", "form.replied", "form.cancelled",
}

// stopOnEOF is a channel closed when standard input ends (the app closed its side), or nil.
func stopOnEOF(on bool, stdin io.Reader) <-chan struct{} {
	if !on || stdin == nil {
		return nil
	}
	c := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(c)
	}()
	return c
}

// state is what the app shows of the session: whether it runs, its pending input, and the
// permission requests and forms waiting for an answer.
type state struct {
	Running     bool         `json:"running"`
	Items       []item       `json:"items"`
	Permissions []permission `json:"permissions"`
	Forms       []form       `json:"forms"`
}

func (s *service) state(ctx context.Context, sid string) (state, result) {
	var st state
	var r result
	if st.Items, r = s.inbox(ctx, sid); r.code != ExitOK {
		return st, r
	}
	if st.Running, r = s.running(ctx, sid); r.code != ExitOK {
		return st, r
	}
	if st.Permissions, r = s.permissions(ctx, sid); r.code != ExitOK {
		return st, r
	}
	if st.Forms, r = s.forms(ctx, sid); r.code != ExitOK {
		return st, r
	}
	return st, ok(nil)
}

// stream is one event subscription: a signal for each event of the session, and its end.
type stream struct {
	events chan struct{}
	done   chan error
	cancel context.CancelFunc
}

func (s *service) subscribe(ctx context.Context, sid string) (*stream, result) {
	ctx, cancel := context.WithCancel(ctx)
	q := url.Values{}
	for _, t := range watchTypes {
		q.Add("types", t)
	}
	req, err := s.request(ctx, "GET", "/api/event?"+q.Encode(), nil)
	if err != nil {
		cancel()
		return nil, result{code: ExitFailed, reason: Failed}
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.hc.Do(req)
	if err != nil {
		cancel()
		return nil, netResult(err, false)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		code := resp.StatusCode
		_ = resp.Body.Close()
		cancel()
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return nil, result{code: ExitUnavailable, reason: Auth, status: code}
		}
		return nil, result{code: ExitUnavailable, reason: Schema, status: code}
	}
	st := &stream{events: make(chan struct{}, 1), done: make(chan error, 1), cancel: cancel}
	lines := make(chan string)
	go func() {
		defer resp.Body.Close()
		br := bufio.NewReaderSize(resp.Body, 64<<10)
		for {
			l, err := readLine(br)
			if err != nil {
				close(lines)
				return
			}
			select {
			case lines <- l:
			case <-ctx.Done():
				close(lines)
				return
			}
		}
	}()
	go func() {
		idle := time.NewTimer(idleLimit)
		defer idle.Stop()
		for {
			select {
			case l, open := <-lines:
				if !open {
					st.done <- errors.New("ended")
					cancel()
					return
				}
				idle.Reset(idleLimit)
				if mine(l, sid) {
					select {
					case st.events <- struct{}{}:
					default:
					}
				}
			case <-idle.C:
				cancel()
				st.done <- errors.New("idle")
				return
			case <-ctx.Done():
				st.done <- ctx.Err()
				return
			}
		}
	}()
	return st, ok(nil)
}

// readLine is one line; a longer one than the buffer is passed over whole.
func readLine(br *bufio.Reader) (string, error) {
	l, err := br.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = br.ReadSlice('\n')
		}
		if err != nil {
			return "", err
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(l), "\r\n"), nil
}

// mine: an event line of the session (data.sessionID, a form's data.form.sessionID) or the
// stream's greeting, which follows a reconnect.
func mine(line, sid string) bool {
	d, has := strings.CutPrefix(line, "data:")
	if !has {
		return false
	}
	var e struct {
		Type string `json:"type"`
		Data struct {
			SessionID string `json:"sessionID"`
			Form      struct {
				SessionID string `json:"sessionID"`
			} `json:"form"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(d)), &e) != nil {
		return false
	}
	return e.Type == "server.connected" || e.Data.SessionID == sid || e.Data.Form.SessionID == sid
}

// watch streams state lines: one at the start and one after each change, a ping now and then,
// "wait" while the service is gone, and "end" with the reason before it gives up. It ends when
// standard input ends (stop), when the app's channel no longer takes a line, or at lifetime.
func watch(o *Out, req Request, stop <-chan struct{}) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	end := func(r result) int {
		_ = o.Line(map[string]any{"type": "end", "reason": r.reason})
		if r.code == ExitOK {
			return ExitOK
		}
		return r.code
	}
	life := time.NewTimer(lifetime)
	defer life.Stop()
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	last := ""
	var s *service
	var sub *stream
	lostSince := time.Time{}
	retry := time.NewTimer(0)
	defer retry.Stop()
	settle := time.NewTimer(time.Hour)
	settle.Stop()
	defer settle.Stop()
	var events <-chan struct{}
	var done <-chan error
	publish := func() (int, bool) {
		st, r := s.state(ctx, req.Sid)
		if r.code != ExitOK {
			if r.reason == Unreachable || r.code == ExitFailed {
				return 0, false // the stream's end says so
			}
			return end(r), true
		}
		b, _ := json.Marshal(st)
		if string(b) != last {
			last = string(b)
			if o.Line(map[string]any{"type": "state", "version": s.version, "running": st.Running,
				"items": nonNil(st.Items), "permissions": nonNilP(st.Permissions), "forms": nonNilF(st.Forms)}) != nil {
				return ExitFailed, true
			}
		}
		return 0, false
	}
	for {
		select {
		case <-stop:
			return ExitOK
		case <-life.C:
			return end(result{code: ExitOK, reason: "lifetime"})
		case <-ping.C:
			if o.Line(map[string]any{"type": "ping"}) != nil {
				return ExitFailed
			}
		case <-retry.C:
			// (Re)connect: the registration is read again, its password may be new.
			var r result
			if s, r = discover(ctx); s != nil {
				if elsewhere(req.Sid, s.pid) {
					return end(unavailable(Session))
				}
				if r = s.session(ctx, req.Sid); r.code == ExitOK {
					sub, r = s.subscribe(ctx, req.Sid)
				}
			}
			if r.code != ExitOK {
				if r.reason != Unreachable && r.reason != NoService && r.code != ExitFailed {
					return end(r)
				}
				if lostSince.IsZero() {
					lostSince = time.Now()
				}
				if time.Since(lostSince) > retryFor {
					return end(r)
				}
				retry.Reset(backoff(time.Since(lostSince)))
				continue
			}
			lostSince = time.Time{}
			last = "" // after a wait the app hears the state again
			events, done = sub.events, sub.done
			if code, stop := publish(); stop {
				sub.cancel()
				return code
			}
		case <-events:
			settle.Reset(settleDelay)
		case <-settle.C:
			if code, stop := publish(); stop {
				sub.cancel()
				return code
			}
		case <-done:
			sub.cancel()
			events, done = nil, nil
			if o.Line(map[string]any{"type": "wait"}) != nil {
				return ExitFailed
			}
			lostSince = time.Now()
			retry.Reset(backoff(0))
		}
	}
}

func backoff(lost time.Duration) time.Duration {
	switch {
	case lost < 2*time.Second:
		return 250 * time.Millisecond
	case lost < 10*time.Second:
		return time.Second
	}
	return 3 * time.Second
}

func nonNil(v []item) []item {
	if v == nil {
		return []item{}
	}
	return v
}

func nonNilP(v []permission) []permission {
	if v == nil {
		return []permission{}
	}
	return v
}

func nonNilF(v []form) []form {
	if v == nil {
		return []form{}
	}
	return v
}
