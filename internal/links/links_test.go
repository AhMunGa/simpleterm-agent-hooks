package links

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixture struct {
	t        *testing.T
	dir, run string
}

func (f fixture) put(id, kind string, age time.Duration) string {
	f.t.Helper()
	p := filepath.Join(f.dir, id+".conf")
	s := "v=1\nrelay=http://127.0.0.1:9\nlink=" + id + "\nsecret=" + strings.Repeat("a", 64) + "\nenc=" + strings.Repeat("b", 64) +
		"\nmac=" + strings.Repeat("c", 64) + "\n" + kind + "\n"
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f fixture) last(id string, ago time.Duration, code string) {
	f.t.Helper()
	at := time.Now().Add(-ago).Unix()
	taken := at
	if code != "200" {
		taken = 0
	}
	if err := os.WriteFile(LastFile(f.run, id), fmt.Appendf(nil, "%d %s %d\n", at, code, taken), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func has(list []string, f string) bool {
	for _, x := range list {
		if x == f {
			return true
		}
	}
	return false
}

func id(n int64) string { return fmt.Sprintf("%08x%024d", n, 0) }

// tab is the id of a device's nth tunnel: the device's tag, then a random part.
func tab(dev, n int64) string { return fmt.Sprintf("%08x%024x", dev, n+1) }

// One missed answer must not cost a device its place for good.
func TestListTriesAgain(t *testing.T) {
	day := 24 * time.Hour
	f := fixture{t, t.TempDir(), t.TempDir()}
	for n := range int64(40) {
		f.put(tab(n, 0), "kind=tunnel", time.Hour)
		f.last(tab(n, 0), time.Minute+time.Duration(n)*time.Second, "000")
	}
	asleep := f.put(tab(100, 0), "kind=tunnel", 5*day)
	Sent(f.run, tab(100, 0), "200")
	Sent(f.run, tab(100, 0), "000")
	if got := List(f.dir, f.run); !has(got, asleep) {
		t.Error("a device that answered today and missed one event is left out")
	}
	// The others are tried in turn.
	seen := map[string]bool{}
	for range 4 {
		for _, p := range List(f.dir, f.run) {
			seen[p] = true
			f.last(strings.TrimSuffix(filepath.Base(p), ".conf"), 0, "000")
		}
		// (The file's time has seconds.)
		es, _ := os.ReadDir(f.run)
		for _, e := range es {
			p := filepath.Join(f.run, e.Name())
			b, _ := os.ReadFile(p)
			var at, taken int64
			var code string
			_, _ = fmt.Sscan(string(b), &at, &code, &taken)
			_ = os.WriteFile(p, fmt.Appendf(nil, "%d %s %d\n", at-10, code, taken), 0o600)
		}
	}
	if len(seen) != 41 {
		t.Errorf("%d of 41 tunnels were tried in 4 events", len(seen))
	}
}

// A device with many connections takes one place before every other device has one.
func TestListOnePlacePerDevice(t *testing.T) {
	f := fixture{t, t.TempDir(), t.TempDir()}
	var want []string
	for n := range int64(30) {
		f.put(tab(1, n), "kind=tunnel", time.Hour)
		f.last(tab(1, n), time.Second, "200")
	}
	for n := range int64(9) {
		want = append(want, f.put(id(1000+n), "", 90*24*time.Hour+time.Duration(n)*time.Hour))
	}
	for n := range int64(5) {
		f.put(tab(50+n, 0), "kind=tunnel", time.Hour)
		want = append(want, f.put(tab(50+n, 1), "kind=tunnel", time.Minute))
	}
	got := List(f.dir, f.run)
	for _, p := range want {
		if !has(got, p) {
			t.Errorf("%s is left out", filepath.Base(p))
		}
	}
	if len(got) != Max || !strings.HasPrefix(filepath.Base(got[0]), "00000001") {
		t.Errorf("%d links, first %s", len(got), filepath.Base(got[0]))
	}
}

// What one tunnel of a device answered says nothing of the device's other ones.
func TestLastFilePerTunnel(t *testing.T) {
	if LastFile("r", tab(1, 0)) == LastFile("r", tab(1, 1)) {
		t.Error("two tunnels of one device share a file")
	}
}

// Runs read the file while others write it (a usage ask beside the done of the same turn): it
// is never found empty, which would be an app that is not connected.
func TestSentIsNeverFoundEmpty(t *testing.T) {
	dir, id := t.TempDir(), tab(1, 0)
	Sent(dir, id, "200")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				Sent(dir, id, "200")
			}
		}
	}()
	defer func() { close(stop); <-done }()
	for k := range 3000 {
		if at, code, taken := last(dir, id); at == 0 || code != "200" || taken == 0 {
			t.Fatalf("look %d: %d %q %d", k, at, code, taken)
		}
	}
}

// Many files of ended connections, all before the live ones by name
// (AhMunGa/simple-term#327): the devices that are there keep their place.
func TestListKeepsLiveLinks(t *testing.T) {
	day := 24 * time.Hour
	for _, stale := range []string{"failed", "untried", "answered long ago"} {
		f := fixture{t, t.TempDir(), t.TempDir()}
		for n := range int64(40) {
			f.put(id(n), "kind=tunnel", 2*day+time.Duration(n)*time.Minute)
			switch stale {
			case "failed":
				f.last(id(n), time.Hour, "000")
			case "answered long ago":
				f.last(id(n), day, "200")
			}
		}
		want := map[string]string{
			"live tunnel with an old file": f.put(id(0xf0000001), "kind=tunnel", 5*day),
			"relay of a phone, months old": f.put(id(0xf0000002), "", 90*day),
			"tunnel just made":             f.put(id(0xf0000003), "kind=tunnel", 0),
			"tunnel made again":            f.put(id(0xf0000004), "kind=tunnel", time.Minute),
		}
		f.last(id(0xf0000001), time.Minute, "200")
		f.last(id(0xf0000004), time.Hour, "000")
		revoked := f.put(id(0xf0000005), "", 0)
		if err := os.WriteFile(Revoked(f.run, id(0xf0000005)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got := List(f.dir, f.run)
		if len(got) != Max {
			t.Errorf("%s: %d links, want %d", stale, len(got), Max)
		}
		for what, p := range want {
			if !has(got, p) {
				t.Errorf("stale tunnels %s: %s is left out", stale, what)
			}
		}
		if has(got, revoked) {
			t.Errorf("%s: a revoked link is listed", stale)
		}
		if got[0] != want["live tunnel with an old file"] {
			t.Errorf("%s: the live tunnel is not first", stale)
		}
	}
}

// Revoked links take no place, and up to Max every other one counts.
func TestListRevokedTakeNoPlace(t *testing.T) {
	f := fixture{t, t.TempDir(), t.TempDir()}
	for n := range int64(30) {
		f.put(id(n), "", 0)
		if err := os.WriteFile(Revoked(f.run, id(n)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, b := f.put(id(100), "", time.Hour), f.put(id(101), "kind=tunnel", time.Hour)
	if got := List(f.dir, f.run); len(got) != 2 || !has(got, a) || !has(got, b) {
		t.Errorf("got %v", got)
	}
}

// alerts is the level of the link's device; a word that is no level is none said.
func TestLoadAlerts(t *testing.T) {
	f := fixture{t, t.TempDir(), t.TempDir()}
	for line, want := range map[string]string{"alerts=all": "all", "alerts=needs-reply": "needs-reply", "alerts=none": "none",
		"alerts=loud": "", "alerts=": "", "": ""} {
		if l, why := Load(f.put(id(8), line, 0), f.run); l == nil || l.Alerts != want {
			t.Errorf("%q: %+v %s", line, l, why)
		}
	}
}

// tunnel_routing=1 marks a relay link whose device would have a tunnel here while its app is
// connected; any other value, or none, does not. Older plugins skip the key.
func TestLoadTunnelRouting(t *testing.T) {
	f := fixture{t, t.TempDir(), t.TempDir()}
	for _, c := range []struct {
		line string
		want bool
	}{{"tunnel_routing=1", true}, {"tunnel_routing=0", false}, {"tunnel_routing=yes", false}, {"", false}} {
		p := f.put(id(7), c.line, 0)
		if l, why := Load(p, f.run); l == nil || l.TunnelRouting != c.want {
			t.Errorf("%q: %+v %s", c.line, l, why)
		}
	}
}
