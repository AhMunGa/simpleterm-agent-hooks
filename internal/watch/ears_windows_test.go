package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Windows refuses to rename a folder while one below it is open: a watch must not be what stands in
// the way of somebody's own work.
func TestLetsGoOfFoldersThatAreWanted(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(outer, repo string) error
	}{
		{"two above are renamed", func(outer, _ string) error { return os.Rename(outer, outer+"2") }},
		{"the one above is renamed", func(outer, _ string) error {
			return os.Rename(filepath.Join(outer, "mid"), filepath.Join(outer, "mid2"))
		}},
		{"the repository is renamed", func(_, repo string) error { return os.Rename(repo, repo+"2") }},
		{"one above is deleted", func(outer, _ string) error { return os.RemoveAll(outer) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBox(t)
			outer := filepath.Join(filepath.Dir(b.dir), "outer")
			repo := filepath.Join(outer, "mid", "repo")
			b.must(os.MkdirAll(filepath.Dir(repo), 0o755))
			b.must(os.Rename(b.dir, repo))
			b.dir = repo
			// Two devices look at it.
			a, a2 := watchBox(t, repo), watchBox(t, repo)
			a.expect("ready")
			a2.expect("ready")
			// Changes in the folder itself end an oplock; there is a new one after each.
			for _, n := range []string{"one", "two", "three"} {
				a.step(b, "a file in it", func() { b.write(n, n) })
			}
			a.settle()
			began := time.Now()
			b.must(c.do(outer, repo))
			t.Logf("after %v", time.Since(began).Round(time.Millisecond))
			for _, w := range []*app{a, a2} {
				for l := (line{}); l.Type != "end"; w.looks() {
					var ok bool
					if l, ok = w.next(patient); !ok {
						t.Fatal("the watch does not say that the folder is gone")
					}
					if l.Type == "end" && l.Why != "gone" {
						t.Errorf("%+v", l)
					}
				}
			}
		})
	}
}

// Somebody wanted it and could not have it, for another reason: the watch goes on.
func TestListensAgainAfterAVainWish(t *testing.T) {
	b := newBox(t)
	outer := filepath.Join(filepath.Dir(b.dir), "outer")
	repo := filepath.Join(outer, "repo")
	b.must(os.MkdirAll(outer, 0o755))
	b.must(os.Rename(b.dir, repo))
	b.dir = repo
	a := watchBox(t, repo)
	a.expect("ready")
	a.settle()
	// As a shell that stands in the folder has it open.
	p, _ := syscall.UTF16PtrFromString(repo)
	h, err := syscall.CreateFile(p, 0x100020, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	b.must(err)
	defer syscall.CloseHandle(h)
	// What changes while it lets go and listens anew is not lost.
	for _, n := range []string{"one", "two", "three"} {
		a.step(b, "a change at the same moment", func() {
			if os.Rename(outer, outer+"2") == nil {
				t.Error("the shell did not stand in the way")
			}
			b.write("src/"+n, n)
		})
	}
	a.step(b, "edit after that", func() { b.write("a.txt", "still heard") })
	a.step(b, "once more", func() { b.write("src/deep/b.txt", "still heard") })
}

// What goes on in the folder itself ends an oplock each time, and nothing else: it is listened to all
// the while.
func TestListensThroughStorms(t *testing.T) {
	b := newBox(t)
	outer := filepath.Join(filepath.Dir(b.dir), "outer")
	repo := filepath.Join(outer, "repo")
	b.must(os.MkdirAll(outer, 0o755))
	b.must(os.Rename(b.dir, repo))
	b.dir = repo
	b.git("switch", "-qc", "many")
	for i := range 2000 {
		b.write(fmt.Sprintf("m%d/f%d", i%50, i), "x")
	}
	b.git("add", "-A")
	b.git("commit", "-qm", "many")
	b.git("switch", "-q", "main")
	a := watchBox(t, repo)
	a.expect("ready")
	count := func(name string, do func()) {
		a.settle()
		was, began := oplocks.Load(), time.Now()
		a.step(b, name, do)
		t.Logf("%-36s %4d oplocks in %v", name, oplocks.Load()-was, time.Since(began).Round(time.Millisecond))
	}
	count("nothing for 10 s", func() { time.Sleep(10 * time.Second) })
	count("20 saves as an editor does them", func() {
		for i := range 20 {
			b.must(os.WriteFile(b.path("a.txt.tmp"), []byte(fmt.Sprint(i)), 0o644))
			b.must(os.Rename(b.path("a.txt.tmp"), b.path("a.txt")))
			time.Sleep(50 * time.Millisecond)
		}
	})
	b.git("checkout", "-q", ".")
	count("a switch over 2000 files", func() { b.git("switch", "-q", "many") })
	count("and back", func() { b.git("switch", "-q", "main") })
	count("10000 files that are ignored", func() {
		for i := range 10000 {
			b.write(fmt.Sprintf("build/p%d/f%d", i%500, i), "x")
		}
	})
	count("300 new files in the folder itself", func() {
		for i := range 300 {
			b.write(fmt.Sprintf("new%d", i), "x")
			time.Sleep(5 * time.Millisecond)
		}
	})
	// In the middle of it somebody renames the folder above. Windows refuses where one of the files is
	// open at that moment, so more than once.
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(b.path(fmt.Sprintf("new%d", i%300)), []byte(fmt.Sprint(i)), 0o644)
				time.Sleep(3 * time.Millisecond)
			}
		}
	}()
	rename := func(what, from, to string) {
		time.Sleep(500 * time.Millisecond)
		tries, began := 1, time.Now()
		for ; os.Rename(from, to) != nil; tries++ {
			if time.Since(began) > patient {
				t.Fatalf("%s: not renamed after %d tries", what, tries)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Logf("%s: renamed at try %d, after %v", what, tries, time.Since(began).Round(time.Millisecond))
	}
	rename("in the storm, with a watch", outer, outer+"2")
	close(stop)
	<-stopped
}

// A disk without oplocks is not listened to.
func TestWithoutOplocks(t *testing.T) {
	d := os.Getenv("WATCH_NO_OPLOCKS")
	if d == "" {
		t.Skip("WATCH_NO_OPLOCKS names no folder")
	}
	e, err := newEars()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	t.Logf("%s: %v, trusted: %v", d, e.add(d), trusted(d))
}

func TestLeavesNothingBehind(t *testing.T) {
	d := real(t.TempDir())
	before := runtime.NumGoroutine()
	for range 50 {
		e, err := newEars()
		if err != nil {
			t.Fatal(err)
		}
		if err := e.add(d); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		e.close()
	}
	for ended := time.Now(); runtime.NumGoroutine() > before+2; time.Sleep(10 * time.Millisecond) {
		if time.Since(ended) > patient {
			t.Fatalf("%d goroutines, %d were", runtime.NumGoroutine(), before)
		}
	}
	if err := os.Rename(d, d+"2"); err != nil {
		t.Error(err)
	}
	_ = os.Rename(d+"2", d)
}
