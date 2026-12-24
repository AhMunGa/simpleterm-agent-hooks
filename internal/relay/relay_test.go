package relay

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
)

const (
	idA  = "0123456789abcdef0123456789abcdef"
	idB  = "fedcba9876543210fedcba9876543210"
	bell = "beefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeef"
)

func link(id, url string) *links.Link {
	return &links.Link{ID: id, URL: url, Secret: strings.Repeat("5", 64)}
}

func TestCallsAreAsTheRelayReadsThem(t *testing.T) {
	var path, auth, got string
	answer := `{"ok":true,"links":{"` + idA + `":"sent","` + idB + `":"limited"}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, auth, got = r.URL.Path, r.Header.Get("Authorization"), string(b)
		_, _ = io.WriteString(w, answer)
	}))
	defer s.Close()
	// An address may have a path of its own: the account's.
	a, b := link(idA, s.URL+"/a/name"), link(idB, s.URL+"/a/name")
	r := Ingest(t.Context(), Event{Rid: "0011223344556677", Ev: "permission", Wait: 540, To: []Env{{a, `{"v":1}`}, {b, `{"v":1}`}}}, time.Second)
	want := `{"v":1,"rid":"0011223344556677","ev":"permission","links":[{"id":"` + idA + `","key":"` + a.Secret + `","env":{"v":1}},{"id":"` + idB + `","key":"` + b.Secret + `","env":{"v":1}}],"wait":540}`
	if path != "/a/name/v1/ingest" || auth != "" || got != want {
		t.Errorf("%s, Authorization %q\n%s\nwant\n%s", path, auth, got, want)
	}
	if r.Code != 200 || r.Links[idA] != "sent" || r.Links[idB] != "limited" || r.Again() {
		t.Errorf("%+v", r)
	}
	Ingest(t.Context(), Event{Rid: "0011223344556677", Ev: "question", Wait: 9, Fast: true, Drop: &Drop{bell, idA, idB}, To: []Env{{a, "{}"}}}, time.Second)
	if want = `"wait":9,"fast":true,"drop":{"bell":"` + bell + `","link":"` + idA + `","id":"` + idB + `"}}`; !strings.HasSuffix(got, want) {
		t.Errorf("%s\nwant at its end\n%s", got, want)
	}

	answer = `{"ok":true,"unread":[{"link":"` + idB + `","id":"` + idB + `","decision":"deny","dmac":"x","at":9},{"link":"` + idA + `","id":"` + idA + `","decision":"allow","dmac":"y","dext":{"v":1,"iv":"i","ct":"c","mac":"m"},"at":7},{"link":"no","id":"no","decision":"allow","at":1}]}`
	r = End(t.Context(), Over{Rid: "0011223344556677", Why: "window", Bell: bell, Read: []string{idA}, To: []Shown{{a, "0011223344556677"}, {b, "8899aabbccddeeff"}}}, time.Second)
	want = `{"v":1,"rid":"0011223344556677","links":[{"id":"` + idA + `","key":"` + a.Secret + `"},{"id":"` + idB + `","key":"` + b.Secret + `","rid":"8899aabbccddeeff"}],"why":"window","bell":"` + bell + `","read":["` + idA + `"]}`
	if path != "/a/name/v1/end" || got != want {
		t.Errorf("%s\n%s\nwant\n%s", path, got, want)
	}
	if len(r.Unread) != 2 || r.Unread[0].Link != idA || r.Unread[0].Dext == nil || r.Unread[0].Dext.V != "1" || r.Unread[1].Decision != "deny" {
		t.Errorf("unread, the first first and without what has no form: %+v", r.Unread)
	}
}

func TestWhatIsWorthAnotherTry(t *testing.T) {
	for _, c := range []struct {
		r    Reply
		want bool
	}{{Reply{}, true}, {Reply{Code: 408}, true}, {Reply{Code: 429}, true}, {Reply{Code: 502}, true}, {Reply{Code: 503, Err: "not-now"}, true},
		{Reply{Code: 503, Err: "service-disabled"}, false}, {Reply{Code: 503, Err: "status-disabled"}, false}, {Reply{Code: 400}, false}, {Reply{Code: 401}, false}, {Reply{Code: 413}, false}, {Reply{Code: 200}, false}} {
		if c.r.Again() != c.want {
			t.Errorf("%+v: again %v", c.r, !c.want)
		}
	}
	// A page of a hotel's network is no answer of a relay.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	defer s.Close()
	if r := End(t.Context(), Over{Why: "gone", To: []Shown{{link(idA, s.URL), ""}}}, time.Second); r.Code != 0 || !r.Again() {
		t.Errorf("%+v", r)
	}
	if _, code := Read(t.Context(), s.URL, bell, time.Second); code != 0 {
		t.Errorf("a bell of %d", code)
	}
}

func TestLinksOfARelayGoTogether(t *testing.T) {
	a, b, c := link("a", "https://one"), link("b", "https://two"), link("c", "https://one")
	got := By([]*links.Link{a, b, c}, func(l *links.Link) *links.Link { return l })
	if len(got) != 2 || len(got[0]) != 2 || got[0][1] != c || got[1][0] != b {
		t.Errorf("%v", got)
	}
}

// --- a relay with sockets, and what may go wrong with them

// stand is a relay of one bell. trouble says what its sockets do.
type stand struct {
	*httptest.Server
	mu      sync.Mutex
	why     string
	conns   []net.Conn
	trouble string
	asked   atomic.Int32
	opened  atomic.Int32
	pings   atomic.Int32
}

func (s *stand) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.why == "" {
		return `{"ok":true,"answers":{}}`
	}
	return `{"ok":true,"answers":{},"end":{"why":"` + s.why + `","at":1}}`
}

// set changes the bell, and tells the sockets, but where they are in trouble.
func (s *stand) set(why string) {
	s.mu.Lock()
	s.why = why
	conns := s.conns
	s.mu.Unlock()
	if s.trouble == "silent" {
		return
	}
	for _, c := range conns {
		_, _ = c.Write(frame(opText, []byte(s.text()), s.trouble == "parts"))
	}
}

func frame(op byte, data []byte, parts bool) []byte {
	one := func(op byte, fin bool, d []byte) []byte {
		b := []byte{op}
		if fin {
			b[0] |= 0x80
		}
		if len(d) < 126 {
			b = append(b, byte(len(d)))
		} else {
			b = binary.BigEndian.AppendUint16(append(b, 126), uint16(len(d)))
		}
		return append(b, d...)
	}
	if !parts {
		return one(op, true, data)
	}
	// In two parts, and a ping between them.
	return append(append(one(op, false, data[:5]), one(opPing, true, []byte("x"))...), one(opMore, true, data[5:])...)
}

func newStand(t *testing.T, trouble string) *stand {
	s := &stand{trouble: trouble}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bell {
			http.Error(w, "{}", 401)
			return
		}
		up := r.Header.Get("Upgrade") == "websocket"
		if up {
			s.opened.Add(1)
		} else {
			s.asked.Add(1)
		}
		switch {
		case trouble == "gone":
			w.WriteHeader(410)
			_, _ = io.WriteString(w, `{"ok":false,"error":"revoked"}`)
			return
		case !up, trouble == "unknown":
			_, _ = io.WriteString(w, s.text())
			return
		case trouble == "blocked":
			// A proxy that takes the call and says nothing.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		case trouble == "refused":
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("X-Link") != idA+"."+strings.Repeat("5", 64) {
			t.Error("a socket without its link")
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"))
		if trouble == "mute" {
			return
		}
		_, _ = c.Write(frame(opText, []byte(s.text()), trouble == "parts"))
		if trouble == "full" || trouble == "close" {
			// Only the word: the connection stays open after it.
			code := map[string]uint16{"full": 1013, "close": 1001}[trouble]
			_, _ = c.Write(frame(opClose, binary.BigEndian.AppendUint16(nil, code), false))
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		s.mu.Unlock()
		go func() {
			for {
				var h [6]byte
				if _, err := io.ReadFull(rw, h[:]); err != nil {
					return
				}
				_, _ = io.CopyN(io.Discard, rw, int64(h[1]&0x7f))
				if h[0]&15 == opPing {
					s.pings.Add(1)
					if trouble != "silent" {
						_, _ = c.Write(frame(opPong, nil, false))
					}
				}
			}
		}()
	}))
	t.Cleanup(s.Close)
	return s
}

func quick(t *testing.T) {
	old := []any{firstLine, pingEvery, pongLimit, asleep, tickEvery, every, calm, reopenMax, links.Jitter}
	firstLine, pingEvery, pongLimit, tickEvery, calm, reopenMax = 200*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, 150*time.Millisecond, 100*time.Millisecond
	every = func(time.Duration) time.Duration { return 30 * time.Millisecond }
	links.Jitter = func(d time.Duration) time.Duration { return min(d, 200*time.Millisecond) }
	t.Cleanup(func() {
		firstLine, pingEvery, pongLimit, asleep, tickEvery = old[0].(time.Duration), old[1].(time.Duration), old[2].(time.Duration), old[3].(time.Duration), old[4].(time.Duration)
		every, calm, reopenMax, links.Jitter = old[5].(func(time.Duration) time.Duration), old[6].(time.Duration), old[7].(time.Duration), old[8].(func(time.Duration) time.Duration)
	})
}

// hears waits on the bell of s and tells what it says, each change once.
func hears(t *testing.T, s *stand, l *links.Link) (news chan string, done chan bool) {
	ctx, cancel := context.WithCancel(t.Context())
	news, done = make(chan string, 16), make(chan bool, 1)
	last, over := "?", make(chan struct{})
	go func() {
		defer close(over)
		done <- Hear(ctx, Watch{Base: s.URL, Bell: bell, Link: l, Say: func(b Bell) {
			if b.End != last {
				last = b.End
				news <- last
			}
		}})
	}()
	t.Cleanup(func() { cancel(); <-over })
	return news, done
}

func within(t *testing.T, news chan string, want string, d time.Duration) {
	t.Helper()
	select {
	case got := <-news:
		if got != want {
			t.Fatalf("heard %q, want %q", got, want)
		}
	case <-time.After(d):
		t.Fatalf("never heard %q", want)
	}
}

func TestEveryAnswerIsHeardWhateverTheSocketDoes(t *testing.T) {
	for _, trouble := range []string{"", "parts", "unknown", "mute", "silent", "close", "full", "refused", "blocked"} {
		t.Run(trouble, func(t *testing.T) {
			quick(t)
			s := newStand(t, trouble)
			news, _ := hears(t, s, link(idA, s.URL))
			within(t, news, "", 2*time.Second)
			time.Sleep(50 * time.Millisecond)
			s.set("gone")
			within(t, news, "gone", 2*time.Second)
			time.Sleep(300 * time.Millisecond)
			asked, opened := s.asked.Load(), s.opened.Load()
			switch trouble {
			case "", "parts":
				if asked != 1 || opened != 1 || s.pings.Load() == 0 {
					t.Errorf("a good socket: asked %d times, opened %d, %d pings", asked, opened, s.pings.Load())
				}
			case "unknown", "refused", "full":
				if opened != 1 {
					t.Errorf("opened again: %d", opened)
				}
			case "mute", "silent", "close", "blocked":
				if opened < 2 || asked < 2 {
					t.Errorf("asked %d times, opened %d", asked, opened)
				}
			}
		})
	}
}

func TestABellThatIsGoneIsWaitedForNoMore(t *testing.T) {
	quick(t)
	s := newStand(t, "gone")
	_, done := hears(t, s, link(idA, s.URL))
	select {
	case gone := <-done:
		if !gone || s.asked.Load() != 1 {
			t.Errorf("gone %v, asked %d times", gone, s.asked.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("it still waits")
	}
}

func TestAComputerThatSleptAsksAtOnce(t *testing.T) {
	quick(t)
	// Every tick is late enough.
	asleep = -time.Hour
	s := newStand(t, "")
	hears(t, s, link(idA, s.URL))
	for end := time.Now().Add(2 * time.Second); s.asked.Load() < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("asked %d times", s.asked.Load())
		}
	}
}

func TestFramesThatAreNone(t *testing.T) {
	for name, b := range map[string]string{
		"masked": "\x81\x81aaaab", "a bit nobody agreed on": "\xc1\x01a", "a part of nothing": "\x80\x01a", "a message in a message": "\x01\x01a\x81\x01b",
		"too long": "\x81\x7f\x00\x00\x00\x01\x00\x00\x00\x00", "longer than any number": "\x81\x7f\xff\xff\xff\xff\xff\xff\xff\xff", "cut": "\x81\x05ab",
	} {
		r := reader{r: bufio.NewReader(strings.NewReader(b))}
		if op, data, err := r.next(); err == nil {
			t.Errorf("%s: %d %q", name, op, data)
		}
	}
}

func FuzzFrames(f *testing.F) {
	f.Add([]byte("\x81\x02{}"))
	f.Add(frame(opText, []byte(`{"ok":true}`), true))
	f.Fuzz(func(t *testing.T, b []byte) {
		r := reader{r: bufio.NewReader(strings.NewReader(string(b)))}
		for {
			_, data, err := r.next()
			if err != nil {
				return
			}
			if len(data) > maxBell {
				t.Fatal("too long")
			}
			_, _ = parse(string(data))
			_ = json.Valid(data)
		}
	})
}
