// Package links reads ~/.simpleterm/links (SimpleTerm if/link-files) and talks
// HTTP to a link's relay or tunnel (if/relay-http, if/ssh-tunnel-http).
package links

import (
	"context"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Max is how many link files count.
const Max = 16

// Link is one link file.
type Link struct {
	File, URL, ID, Secret, Enc, Mac, Label string
	Tunnel                                 bool // the app's end of its SSH connection, on a loopback port
	// A relay link whose device reaches this host over an SSH tunnel whenever its app is connected
	// (tunnel_routing=1): with no tunnel link here, nobody will tell the relay that it showed the
	// event (if/relay-http#fast).
	TunnelRouting bool
}

// IsLevel tells whether v names an alert level (if/session-alerts-file#levels).
func IsLevel(v string) bool { return v == "all" || v == "needs-reply" || v == "none" }

// Short is the start of the link's id, for names and the log.
func (l *Link) Short() string { return l.ID[:8] }

// live is how long an answer of a tunnel counts (if/usage-ask#conditions).
const live = 10 * time.Minute

// LastFile holds the last event to a tunnel: its second, its HTTP code and the second of the
// last one that was taken (0: none).
func LastFile(runDir, id string) string {
	return filepath.Join(runDir, "tun."+id+".last")
}

// Sent keeps how a tunnel answered an event. In one step: the usage ask beside a turn's done
// reads it as the done's answer comes, and a file it finds empty is an app that is not
// connected, whose report is dropped.
func Sent(runDir, id string, code string) {
	f, now := LastFile(runDir, id), time.Now().Unix()
	ok := now
	if code != "200" {
		_, _, ok = last(runDir, id)
	}
	_ = sys.Write(f, strconv.FormatInt(now, 10)+" "+code+" "+strconv.FormatInt(ok, 10)+"\n")
}

func last(runDir, id string) (at int64, code string, taken int64) {
	p := strings.Fields(sys.Line(LastFile(runDir, id), 1))
	if len(p) < 2 {
		return 0, "", 0
	}
	at, _ = sys.Uint(p[0])
	if len(p) > 2 {
		taken, _ = sys.Uint(p[2])
	} else if p[1] == "200" {
		taken = at
	}
	return at, p[1], taken
}

// maxRelays is how many relay links come before tunnels that are not known to be there.
const maxRelays = 12

// How much there is to say for a tunnel.
const (
	answers = iota // it took the last event, within the last minutes
	untried        // written since the last try: a new connection
	before         // it took an event within a day
	silent
)

// List names the link files in use (a hex id each), Max at most. A revoked link takes
// no place. When there are more, files of connections that ended must not push out a
// device that is there (AhMunGa/simple-term#327). A device has one relay link and a tunnel
// per connection, whose ids start with the same 8 characters (if/link-files#tunnel-variant),
// and one way to a device is enough. So first one tunnel of each device that answers, then
// the relays, then the best tunnel of every other device, and only then second ones. Of
// tunnels that stay silent the one that waited longest goes first, so each is tried again.
func List(dir, runDir string) []string {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var all []string
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok || !wire.IsHex(id, 32) || !sys.IsFile(filepath.Join(dir, e.Name())) {
			continue
		}
		if _, err := os.Stat(Revoked(runDir, id)); err == nil {
			continue
		}
		all = append(all, filepath.Join(dir, e.Name()))
	}
	if len(all) <= Max {
		return all
	}
	type ranked struct {
		file, dev string
		class     int
		at        time.Time
		nth       int // of its device
	}
	var relays, tunnels []ranked
	now := time.Now()
	for _, f := range all {
		l, _ := Load(f, runDir)
		st, err := sys.Stat(f)
		if l == nil || err != nil {
			continue
		}
		r := ranked{file: f, dev: l.ID[:8], at: st.ModTime()}
		if !l.Tunnel {
			relays = append(relays, r)
			continue
		}
		at, code, taken := last(runDir, l.ID)
		tried, ok := time.Unix(at, 0), time.Unix(taken, 0)
		switch {
		// The second of the try and the file's time can be the same.
		case at == 0 || r.at.After(tried.Add(time.Second)):
			r.class = untried
		case code == "200" && now.Sub(tried) < live && now.Sub(tried) > -time.Minute:
			r.class, r.at = answers, tried
		case now.Sub(ok) < 24*time.Hour:
			r.class, r.at = before, ok
		default:
			r.class, r.at = silent, tried
		}
		tunnels = append(tunnels, r)
	}
	sort.SliceStable(relays, func(i, j int) bool { return relays[i].at.After(relays[j].at) })
	better := func(a, b ranked) bool {
		switch {
		case a.class != b.class:
			return a.class < b.class
		case a.class == silent:
			return a.at.Before(b.at)
		}
		return a.at.After(b.at)
	}
	sort.SliceStable(tunnels, func(i, j int) bool { return better(tunnels[i], tunnels[j]) })
	seen := map[string]int{}
	for k := range tunnels {
		tunnels[k].nth = seen[tunnels[k].dev]
		seen[tunnels[k].dev]++
	}
	sort.SliceStable(tunnels, func(i, j int) bool {
		if a, b := tunnels[i].nth, tunnels[j].nth; a != b {
			return a < b
		}
		return better(tunnels[i], tunnels[j])
	})
	n := 0
	for n < len(tunnels) && tunnels[n].nth == 0 && tunnels[n].class == answers {
		n++
	}
	var out []string
	k := min(len(relays), maxRelays)
	for _, g := range [...][]ranked{tunnels[:n], relays[:k], tunnels[n:], relays[k:]} {
		for _, r := range g {
			out = append(out, r.file)
		}
	}
	return out[:min(len(out), Max)]
}

func urlOK(u string) bool {
	if u == "" {
		return false
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && !strings.ContainsRune(".:/_~%-", rune(c)) {
			return false
		}
	}
	if r, ok := strings.CutPrefix(u, "https://"); ok {
		return r != ""
	}
	// Plain http on this machine only.
	for _, h := range [...]string{"http://127.0.0.1", "http://localhost"} {
		if r, ok := strings.CutPrefix(u, h); ok && (r == "" || r[0] == ':' || r[0] == '/') {
			return true
		}
	}
	return false
}

// Load reads one link file. why says what is wrong with it, "" for a revoked or
// missing one.
func Load(file, runDir string) (l *Link, why string) {
	if n := sys.Size(file); n < 0 {
		return nil, ""
	} else if n > 4096 {
		return nil, "too-large"
	}
	text, err := sys.Head(file, 4096)
	if err != nil {
		return nil, ""
	}
	if l, why = Parse(file, text); l == nil {
		return nil, why
	}
	if _, err := os.Stat(Revoked(runDir, l.ID)); err == nil {
		return nil, ""
	}
	return l, ""
}

// Parse reads the text of link file file as Load does, revoked or not. why says what is wrong
// with it: version, fields or relay.
func Parse(file, text string) (l *Link, why string) {
	l = &Link{File: file}
	v := ""
	for _, line := range strings.Split(text, "\n") {
		if len(line) > 512 {
			continue
		}
		k, val, _ := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		switch k {
		case "v":
			v = val
		case "relay":
			l.URL = strings.TrimSuffix(val, "/")
		case "link":
			l.ID = val
		case "secret":
			l.Secret = val
		case "enc":
			l.Enc = val
		case "mac":
			l.Mac = val
		case "label":
			l.Label = val
		case "kind":
			l.Tunnel = val == "tunnel"
		case "tunnel_routing":
			l.TunnelRouting = val == "1"
		}
	}
	switch {
	case v != "1":
		return nil, "version"
	case !wire.IsHex(l.ID, 32) || !wire.IsHex(l.Secret, 64) || !wire.IsHex(l.Enc, 64) || !wire.IsHex(l.Mac, 64):
		return nil, "fields"
	case !urlOK(l.URL):
		return nil, "relay"
	}
	return l, ""
}

// Revoked is the mark of a link its relay has ended.
func Revoked(runDir, id string) string { return filepath.Join(runDir, id+".revoked") }

// Jitter is a pause as it is waited: a random 0.75 to 1.25 of d, so that the hooks of many hosts do not come to a relay
// in step. A variable: tests wait no random time.
var Jitter = func(d time.Duration) time.Duration { return d*3/4 + rand.N(d/2+1) }

// Agent is what this program calls itself.
const Agent = "simpleterm-hook/1"

var clients struct {
	sync.Once
	local, remote *http.Client
}

// Proxy is how a request to u goes out: never over a proxy to this machine, the user's proxy to a relay.
func Proxy(u string) func(*http.Request) (*url.URL, error) {
	_ = client(u) // ALL_PROXY is read
	if strings.HasPrefix(u, "http://") {
		return nil
	}
	return http.ProxyFromEnvironment
}

// client: no proxy ever for this machine (a tunnel, or a relay under test), the
// user's proxy for a relay. Connections are kept for the next request of a wait.
func client(u string) *http.Client {
	clients.Do(func() {
		// curl's ALL_PROXY; Go reads only HTTPS_PROXY and NO_PROXY.
		if os.Getenv("HTTPS_PROXY")+os.Getenv("https_proxy") == "" {
			for _, n := range [...]string{"ALL_PROXY", "all_proxy"} {
				if p := os.Getenv(n); p != "" {
					_ = os.Setenv("HTTPS_PROXY", p)
					break
				}
			}
		}
		mk := func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
			return &http.Client{
				Transport: &http.Transport{
					Proxy:               proxy,
					DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
					TLSHandshakeTimeout: 5 * time.Second,
					ForceAttemptHTTP2:   true,
					MaxIdleConnsPerHost: 4,
					IdleConnTimeout:     30 * time.Second,
					DisableCompression:  true,
				},
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
		}
		clients.local, clients.remote = mk(nil), mk(http.ProxyFromEnvironment)
	})
	if strings.HasPrefix(u, "http://") {
		return clients.local
	}
	return clients.remote
}

// Do sends one request and gives the HTTP status (0: no answer) and the first
// max bytes of the answer.
func (l *Link) Do(ctx context.Context, method, path, body string, limit time.Duration, max int64) (int, string) {
	return Call(ctx, method, l.URL+path, l.ID+"."+l.Secret, body, limit, max)
}

// Call is Do to any address under a relay's or a tunnel's: bearer is what it is asked with, "" for nothing.
func Call(ctx context.Context, method, url, bearer, body string, limit time.Duration, max int64) (int, string) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, ""
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("User-Agent", Agent)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client(url).Do(req)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max))
	if err != nil {
		return 0, ""
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 65536)) // so the connection is used again
	return resp.StatusCode, string(b)
}
