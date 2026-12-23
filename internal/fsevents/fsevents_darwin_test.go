package fsevents

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
