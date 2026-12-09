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
	if err := os.WriteFile(LastFile(f.run, id), fmt.Appendf(nil, "%d %s\n", time.Now().Add(-ago).Unix(), code), 0o600); err != nil {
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

func id(n int) string { return fmt.Sprintf("%08x%024d", n, 0) }

// Many files of ended connections, all before the live ones by name
// (AhMunGa/simple-term#327): the devices that are there keep their place.
func TestListKeepsLiveLinks(t *testing.T) {
	day := 24 * time.Hour
	for _, stale := range []string{"failed", "untried", "answered long ago"} {
		f := fixture{t, t.TempDir(), t.TempDir()}
		for n := range 40 {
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
	for n := range 30 {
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
