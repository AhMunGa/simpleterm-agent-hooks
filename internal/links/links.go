// Package links reads ~/.simpleterm/links (SimpleTerm if/link-files) and talks
// HTTP to a link's relay or tunnel (if/relay-http, if/ssh-tunnel-http).
package links

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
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
	Fmt2                                   bool // takes decision extensions and decidable questions
}

// Short is the start of the link's id, for names and the log.
func (l *Link) Short() string { return l.ID[:8] }

// live is how long an answer of a tunnel counts (if/usage-ask#conditions).
const live = 10 * time.Minute

// LastFile holds the second and the HTTP code of the last event to a tunnel.
func LastFile(runDir, id string) string {
	return filepath.Join(runDir, "tun."+id[:8]+".last")
}

// List names the link files in use (a hex id each), Max at most. A revoked link takes
// no place. When there are more, files of connections that ended long ago must not push
// out a device that is there (AhMunGa/simple-term#327): first the tunnels that answered
// lately, then relays and tunnels not tried since they were written, by turns and the
// newest first (a phone's relay link is older than the tunnel files that each connection
// leaves), last the tunnels that did not answer.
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
		file string
		at   time.Time
	}
	var up, relays, fresh, down []ranked
	for _, f := range all {
		l, _ := Load(f, runDir)
		st, err := os.Stat(f)
		if l == nil || err != nil {
			continue
		}
		r := ranked{f, st.ModTime()}
		if !l.Tunnel {
			relays = append(relays, r)
			continue
		}
		p := strings.Fields(sys.Line(LastFile(runDir, l.ID), 1))
		var tried time.Time
		if len(p) == 2 {
			if t, ok := sys.Uint(p[0]); ok {
				tried = time.Unix(t, 0)
			}
		}
		ago := time.Since(tried)
		switch {
		// Written again since (a new connection), or never tried. The second of the try
		// and the file's time can be the same.
		case tried.IsZero() || r.at.After(tried.Add(time.Second)):
			fresh = append(fresh, r)
		case p[1] != "200":
			down = append(down, r)
		case ago < live && ago > -time.Minute:
			r.at = tried
			up = append(up, r)
		default:
			r.at = tried
			fresh = append(fresh, r)
		}
	}
	for _, g := range [...][]ranked{up, relays, fresh, down} {
		sort.SliceStable(g, func(i, j int) bool { return g[i].at.After(g[j].at) })
	}
	var out []string
	take := func(g []ranked) {
		for _, r := range g {
			out = append(out, r.file)
		}
	}
	take(up)
	for k := 0; k < max(len(relays), len(fresh)); k++ {
		take(relays[min(k, len(relays)):min(k+1, len(relays))])
		take(fresh[min(k, len(fresh)):min(k+1, len(fresh))])
	}
	take(down)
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
		case "fmt":
			l.Fmt2 = val == "2"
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
	if _, err := os.Stat(Revoked(runDir, l.ID)); err == nil {
		return nil, ""
	}
	return l, ""
}

// Revoked is the mark of a link its relay has ended.
func Revoked(runDir, id string) string { return filepath.Join(runDir, id+".revoked") }

var clients struct {
	sync.Once
	local, remote *http.Client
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
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, l.URL+path, rd)
	if err != nil {
		return 0, ""
	}
	req.Header.Set("Authorization", "Bearer "+l.ID+"."+l.Secret)
	req.Header.Set("User-Agent", "simpleterm-hook/1")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client(l.URL).Do(req)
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
