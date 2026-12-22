package sys

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// symlink makes a symbolic link, or skips the test where the system refuses one (Windows
// without the right to make them).
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip("no symbolic links here:", err)
	}
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestSave(t *testing.T) {
	d := t.TempDir()
	data := []byte("claude_wait=60\r\n# \xc7\xd1\xb1\xdb\n")
	t.Run("new file", func(t *testing.T) {
		p := filepath.Join(d, "new")
		got, err := Save(p, data, SaveOpts{Mode: 0o600, Keep: true, Follow: true})
		if err != nil || got != p {
			t.Fatal(got, err)
		}
		if b, _ := os.ReadFile(p); string(b) != string(data) {
			t.Errorf("%q", b)
		}
		if !Windows && mode(t, p) != 0o600 {
			t.Errorf("mode %o", mode(t, p))
		}
	})
	t.Run("keeps the mode", func(t *testing.T) {
		if Windows {
			t.Skip("no modes")
		}
		p := filepath.Join(d, "kept")
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, 0o640)
		if _, err := Save(p, data, SaveOpts{Mode: 0o600, Keep: true}); err != nil || mode(t, p) != 0o640 {
			t.Errorf("%v, mode %o", err, mode(t, p))
		}
		if _, err := Save(p, data, SaveOpts{Mode: 0o600}); err != nil || mode(t, p) != 0o600 {
			t.Errorf("without Keep: %v, mode %o", err, mode(t, p))
		}
	})
	t.Run("a link followed stays a link", func(t *testing.T) {
		real := filepath.Join(d, "dotfiles", "conf")
		if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(real, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := filepath.Join(d, "link")
		symlink(t, filepath.Join("dotfiles", "conf"), l)
		got, err := Save(l, data, SaveOpts{Mode: 0o600, Keep: true, Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Lstat(l); st.Mode()&os.ModeSymlink == 0 {
			t.Error("the link was replaced by a file")
		}
		if b, _ := os.ReadFile(real); string(b) != string(data) {
			t.Errorf("target %q", b)
		}
		if w, _ := filepath.EvalSymlinks(real); got != w {
			t.Errorf("wrote %s, want %s", got, w)
		}
		if _, err := Save(l, data, SaveOpts{Mode: 0o600}); !errors.Is(err, ErrSymlink) {
			t.Errorf("not followed: %v", err)
		}
		dangling := filepath.Join(d, "dangling")
		symlink(t, filepath.Join(d, "nothing"), dangling)
		if _, err := Save(dangling, data, SaveOpts{Mode: 0o600, Follow: true}); !errors.Is(err, ErrDangling) {
			t.Errorf("dangling: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(d, "nothing")); err == nil {
			t.Error("a file was made where a dangling link points")
		}
	})
	t.Run("not a file", func(t *testing.T) {
		if _, err := Save(d, data, SaveOpts{Mode: 0o600, Follow: true}); !errors.Is(err, ErrNotFile) {
			t.Errorf("%v", err)
		}
	})
	t.Run("no temporary file left", func(t *testing.T) {
		es, _ := os.ReadDir(d)
		for _, e := range es {
			if filepath.Ext(e.Name()) != "" && e.Name()[0] == '.' {
				t.Errorf("left: %s", e.Name())
			}
		}
	})
}

func TestLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "write.lock")
	unlock, err := Lock(p, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := Lock(p, 100*time.Millisecond); !errors.Is(err, ErrBusy) || time.Since(start) < 100*time.Millisecond {
		t.Errorf("a second holder: %v after %v", err, time.Since(start))
	}
	unlock()
	if _, err := os.Stat(p); err == nil {
		t.Error("unlock left the file")
	}
	// A holder that ended: its lock is taken over at once.
	c := exec.Command(os.Args[0], "-test.run=^$")
	if runtime.GOOS == "windows" {
		c = exec.Command("cmd", "/c", "exit")
	}
	if err := c.Run(); err != nil {
		t.Skip("cannot start a process:", err)
	}
	if err := os.WriteFile(p, []byte(strconv.Itoa(c.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, err = Lock(p, 0)
	if err != nil {
		t.Fatalf("a lock of an ended process: %v", err)
	}
	unlock()
	// A stale lock (its holder may be alive, but no write takes that long).
	if err := os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(p, old, old)
	if unlock, err = Lock(p, 0); err != nil {
		t.Fatalf("a stale lock: %v", err)
	}
	unlock()
	// Its holder comes back after another took it over: that one's lock stays.
	first, err := Lock(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, old, old)
	second, err := Lock(p, 0)
	if err != nil {
		t.Fatalf("a stale lock: %v", err)
	}
	first()
	if _, err := Lock(p, 0); !errors.Is(err, ErrBusy) {
		t.Errorf("the first holder removed the second's lock: %v", err)
	}
	second()
	if _, err := os.Stat(p); err == nil {
		t.Error("unlock left the file")
	}
	// No folder: an error at once, no wait.
	start = time.Now()
	if _, err := Lock(filepath.Join(p, "no", "lock"), time.Second); err == nil || time.Since(start) > 500*time.Millisecond {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

// Several find the same old file at once: one gets it, as when there is none.
func TestTakeTogether(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "taken")
	old := func(f string) bool { return Line(f, 1) == "old" }
	for _, there := range []string{"", "old\n"} {
		_ = os.Remove(p)
		if there != "" {
			if err := os.WriteFile(p, []byte(there), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		var got atomic.Int32
		for range 8 {
			wg.Go(func() {
				if Take(p, "new\n", old) {
					got.Add(1)
				}
			})
		}
		wg.Wait()
		if got.Load() != 1 || Line(p, 1) != "new" {
			t.Errorf("there was %q: %d of 8 got it, the file says %q", there, got.Load(), Line(p, 1))
		}
	}
	if es, _ := os.ReadDir(d); len(es) != 1 {
		t.Errorf("left behind: %v", es)
	}
	// Where no file can be made each gets it.
	if !Take(filepath.Join(d, "no", "taken"), "", old) {
		t.Error("nothing to claim in: refused")
	}
}
