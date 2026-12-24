package fsevents

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type heard struct {
	mu sync.Mutex
	es []Event
}

func (h *heard) hear(es []Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.es = append(h.es, es...)
}

func (h *heard) wait(t *testing.T, path string, flags uint32) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		h.mu.Lock()
		for _, e := range h.es {
			if e.Path == path && e.Flags&flags != 0 {
				h.mu.Unlock()
				return
			}
		}
		h.mu.Unlock()
	}
	t.Fatalf("not heard: %s %x", path, flags)
}

func open(t *testing.T) (string, *heard) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &heard{}
	s, err := Open(dir, h.hear)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return dir, h
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A Go version that breaks this package shows here (doc.go).
func TestHearsAChange(t *testing.T) {
	dir, h := open(t)
	deep := filepath.Join(dir, "a", "한글 폴더")
	must(t, os.MkdirAll(deep, 0o755))
	h.wait(t, deep, Created)
	f := filepath.Join(deep, "f.txt")
	must(t, os.WriteFile(f, []byte("x"), 0o644))
	h.wait(t, f, Created|Modified)
	must(t, os.Rename(f, f+"2"))
	h.wait(t, f+"2", Renamed)
	must(t, os.Remove(f+"2"))
	h.wait(t, f+"2", Removed)
	must(t, os.RemoveAll(dir))
	h.wait(t, dir, RootChanged)
}

// The callback runs on a thread that is not Go's. Signals, child processes, the collector and
// streams that come and go must not meet it there.
func TestStandsAmongSignals(t *testing.T) {
	dir, h := open(t)
	end := time.Now().Add(3 * time.Second)
	var all sync.WaitGroup
	busy := func(do func(n int)) {
		all.Add(1)
		go func() {
			defer all.Done()
			for n := 0; time.Now().Before(end); n++ {
				do(n)
			}
		}()
	}
	busy(func(n int) {
		_ = os.WriteFile(filepath.Join(dir, strings.Repeat("n", 1+n%50)), []byte{byte(n)}, 0o644)
	})
	busy(func(int) {
		_ = syscall.Kill(os.Getpid(), syscall.SIGCHLD)
		_ = syscall.Kill(os.Getpid(), syscall.SIGURG)
		time.Sleep(50 * time.Microsecond)
	})
	busy(func(int) { _ = exec.Command("/usr/bin/true").Run() })
	busy(func(int) {
		b := make([]*int, 1000)
		for i := range b {
			b[i] = new(int)
		}
		time.Sleep(time.Millisecond)
	})
	for time.Now().Before(end) {
		s, err := Open(dir, func([]Event) {})
		must(t, err)
		time.Sleep(20 * time.Millisecond)
		s.Close()
	}
	all.Wait()
	last := filepath.Join(dir, "last")
	must(t, os.WriteFile(last, nil, 0o644))
	h.wait(t, last, Created)
}

// A stream is closed and another opened when the rules of a repository change, also while everything
// in it is written.
func TestClosesInAStorm(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	end := time.Now().Add(12 * time.Second)
	var all sync.WaitGroup
	for g := range 6 {
		d := filepath.Join(dir, strings.Repeat("d", 100), strconv.Itoa(g))
		must(t, os.MkdirAll(d, 0o755))
		all.Add(1)
		go func() {
			defer all.Done()
			for i := 0; time.Now().Before(end); i++ {
				_ = os.WriteFile(filepath.Join(d, strings.Repeat("f", 100)+strconv.Itoa(i%5000)), nil, 0o644)
			}
		}()
	}
	files := func() int {
		es, _ := os.ReadDir("/dev/fd")
		return len(es)
	}
	before := files()
	var events atomic.Int64
	for n := 0; time.Now().Before(end); n++ {
		s, err := Open(dir, func(es []Event) {
			for _, e := range es {
				if !strings.HasPrefix(e.Path, dir) {
					t.Errorf("not a path of it: %q", e.Path)
				}
			}
			events.Add(int64(len(es)))
		})
		must(t, err)
		time.Sleep(time.Duration(60+n%90) * time.Millisecond)
		s.Close()
	}
	all.Wait()
	// The system closes what it opened for a stream's folder and those above it a little later.
	ended := time.Now()
	for files() > before+3 {
		if time.Since(ended) > 20*time.Second {
			t.Fatalf("%d files are open, %d were", files(), before)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if events.Load() == 0 {
		t.Error("nothing was heard")
	}
}
