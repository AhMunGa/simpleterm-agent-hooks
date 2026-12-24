package relay

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
)

// A bell over a socket (if/server-doors#socket): the relay says at once what is new in it, first what stands. It is a
// messenger only. The bell is the keeper: whatever happens to a socket, the hook asks (Hear). A relay that knows no
// sockets answers as without one.

// How a socket ended.
type ending int

const (
	broken  ending = iota // silent, cut or closed: ask at once, open another a while later
	never                 // this relay or what stands before it has no sockets
	crowded               // too many of this account (1013): another one would push somebody else out
	refused               // the link is not let in
)

// Variables: a test does not wait.
var (
	firstLine = 5 * time.Second  // until the bell as it stands has to be here
	pingEvery = 30 * time.Second // so that a connection that died is noticed
	pongLimit = 5 * time.Second
	asleep    = 10 * time.Second // a wall clock that is so much ahead of the ticks: this computer slept
	tickEvery = time.Second
)

// sockets is a transport that never speaks HTTP/2, over which a connection cannot be taken over.
func sockets(u string) *http.Transport {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	return &http.Transport{Proxy: links.Proxy(u), DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second, Protocols: p, DisableCompression: true, DisableKeepAlives: true}
}

// listen opens a socket for a bell, as link l, and gives say every line of it, until it ends. heard: a line came, so
// the relay was well.
func listen(ctx context.Context, base, bell string, l *links.Link, say func(Bell)) (end ending, heard bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	late := time.AfterFunc(firstLine, cancel)
	defer late.Stop()
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	k := base64.StdEncoding.EncodeToString(key)
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/v1/bell", nil)
	if err != nil {
		return never, false
	}
	for name, v := range map[string]string{"Authorization": "Bearer " + bell, "X-Link": l.ID + "." + l.Secret, "User-Agent": links.Agent,
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": k} {
		req.Header.Set(name, v)
	}
	t := sockets(base)
	defer t.CloseIdleConnections()
	resp, err := t.RoundTrip(req)
	if err != nil {
		return broken, false
	}
	defer resp.Body.Close()
	conn, both := resp.Body.(io.ReadWriteCloser)
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return refused, false
	case resp.StatusCode == 429:
		return crowded, false
	case resp.StatusCode == 410 || resp.StatusCode >= 500:
		// The next asking hears which.
		return broken, false
	case resp.StatusCode != 101 || !both || resp.Header.Get("Sec-WebSocket-Accept") != accept(k):
		return never, false
	}

	type frame struct {
		op   byte
		data []byte
		err  error
	}
	frames := make(chan frame)
	go func() {
		r := reader{r: bufio.NewReader(conn)}
		for {
			op, data, err := r.next()
			select {
			case frames <- frame{op, data, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	// The wall clock alone tells of a sleep: the other one stands still meanwhile.
	wall := func() time.Time { return time.Now().Round(0) }
	seen, pinged, waiting := wall(), time.Now(), false
	for {
		select {
		case <-ctx.Done():
			return broken, heard
		case <-tick.C:
			now := wall()
			slept := now.Sub(seen) > tickEvery+asleep
			seen = now
			switch since := time.Since(pinged); {
			case slept, waiting && since > pongLimit:
				return broken, heard
			case !waiting && since > pingEvery:
				waiting, pinged = true, time.Now()
				if write(conn, opPing, nil) != nil {
					return broken, heard
				}
			}
		case f := <-frames:
			switch {
			case f.err != nil:
				return broken, heard
			case f.op == opText:
				b, ok := parse(string(f.data))
				if !ok {
					return broken, heard
				}
				late.Stop()
				heard = true
				say(b)
			case f.op == opPing:
				if write(conn, opPong, f.data) != nil {
					return broken, heard
				}
			case f.op == opPong:
				waiting = false
			case f.op == opClose:
				// The connection may stay open after this: nobody waits for its end.
				_ = write(conn, opClose, nil)
				if len(f.data) >= 2 && binary.BigEndian.Uint16(f.data) == 1013 {
					return crowded, heard
				}
				return broken, heard
			}
		}
	}
}

func accept(key string) string {
	s := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(s[:])
}

// Frames (RFC 6455): the few kinds there are here.
const (
	opMore  = 0
	opText  = 1
	opClose = 8
	opPing  = 9
	opPong  = 10
)

// reader puts messages together from their parts.
type reader struct {
	r     *bufio.Reader
	begun byte // the kind of the message whose parts are coming, 0: none
	sofar []byte
}

// next gives the next whole message, or a frame of control, which may come between the parts of one.
func (x *reader) next() (op byte, data []byte, err error) {
	for {
		var h [2]byte
		if _, err := io.ReadFull(x.r, h[:]); err != nil {
			return 0, nil, err
		}
		fin, op, n := h[0]&0x80 != 0, h[0]&15, uint64(h[1]&0x7f)
		if h[1]&0x80 != 0 || h[0]&0x70 != 0 {
			return 0, nil, errors.New("not a frame of a server")
		}
		var ext [8]byte
		switch n {
		case 126:
			_, err = io.ReadFull(x.r, ext[6:])
			n = binary.BigEndian.Uint64(ext[:])
		case 127:
			_, err = io.ReadFull(x.r, ext[:])
			n = binary.BigEndian.Uint64(ext[:])
		}
		if err != nil {
			return 0, nil, err
		}
		if n > maxBell || n+uint64(len(x.sofar)) > maxBell {
			return 0, nil, errors.New("too long")
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(x.r, data); err != nil {
			return 0, nil, err
		}
		if op >= opClose {
			return op, data, nil
		}
		if (op == opMore) != (x.begun != 0) {
			return 0, nil, errors.New("parts out of order")
		}
		if op != opMore {
			x.begun = op
		}
		x.sofar = append(x.sofar, data...)
		if fin {
			op, data = x.begun, x.sofar
			x.begun, x.sofar = 0, nil
			return op, data, nil
		}
	}
}

// write sends a frame of control, masked as a client's have to be.
func write(w io.Writer, op byte, data []byte) error {
	data = data[:min(len(data), 125)]
	b := make([]byte, 6, 6+len(data))
	b[0], b[1] = 0x80|op, 0x80|byte(len(data))
	_, _ = rand.Read(b[2:6])
	for i, c := range data {
		b = append(b, c^b[2+i%4])
	}
	_, err := w.Write(b)
	return err
}

// --- asking and listening together

// Watch is a bell that is waited on. Link, where there is one, opens a socket; without one the bell is only asked for.
type Watch struct {
	Base, Bell string
	Link       *links.Link
	// Say gets the bell whenever it is read, also when nothing is new in it.
	Say func(Bell)
}

// Variables: a test does not wait.
var (
	// every is how long it is until the bell is asked for again: often in the first minute, then less.
	every = func(waited time.Duration) time.Duration {
		if waited < time.Minute {
			return 3 * time.Second
		}
		return 10 * time.Second
	}
	// calm is the same while the account has too many sockets.
	calm      = 10 * time.Second
	reopenMax = 30 * time.Second
	nap       = func(ctx context.Context, d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
	}
	readLimit = 10 * time.Second
)

// Hear waits on a bell until ctx ends. It asks, then listens, and asks again at once whenever listening ends, so that
// nothing falls between. gone: the relay said that there is nothing to wait for any more (410).
func Hear(ctx context.Context, w Watch) (gone bool) {
	began, wait := time.Now(), time.Second
	socket, crowd := w.Link != nil, false
	var reopen time.Time
	for ctx.Err() == nil {
		b, code := Read(ctx, w.Base, w.Bell, readLimit)
		switch code {
		case 200:
			w.Say(b)
		case 410:
			return true
		}
		if code == 200 && socket && !time.Now().Before(reopen) {
			end, heard := listen(ctx, w.Base, w.Bell, w.Link, w.Say)
			if heard {
				wait = time.Second
			}
			socket, crowd = end == broken, crowd || end == crowded
			reopen = time.Now().Add(links.Jitter(wait))
			wait = min(2*wait, reopenMax)
			if end != never {
				continue
			}
		}
		d := every(time.Since(began))
		if crowd {
			d = calm
		}
		d = links.Jitter(d)
		if left := time.Until(reopen); socket && left > 0 {
			d = min(d, left)
		}
		nap(ctx, d)
	}
	return false
}

// Listens tells whether a relay's address may have sockets: any but a tunnel's.
func Listens(l *links.Link) bool { return !l.Tunnel && strings.HasPrefix(l.URL, "http") }
