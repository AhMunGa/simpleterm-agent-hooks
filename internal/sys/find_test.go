package sys

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Every look at a file that another run replaces all the time finds one of its texts, whole.
func TestReplacedFileIsAlwaysFound(t *testing.T) {
	for name, put := range map[string]func(path, text string) error{
		"Write":   Write,
		"Replace": func(path, text string) error { return Replace(path, text, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			if err := put(p, "one\n"); err != nil {
				t.Fatal(err)
			}
			stop, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
						if err := put(p, "one\n"); err != nil {
							t.Error("write:", err)
							return
						}
					}
				}
			}()
			defer func() { close(stop); <-done }()
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
				if s := Line(p, 1); s != "one" {
					t.Fatalf("Line: %q", s)
				}
				if s, err := Read(p); s != "one\n" || err != nil {
					t.Fatalf("Read: %q %v", s, err)
				}
				if s, _, err := Tail(p, 10); s != "one\n" || err != nil {
					t.Fatalf("Tail: %q %v", s, err)
				}
				if _, ok := Age(p); !ok || Size(p) != 4 {
					t.Fatal("a look at its size or time finds none")
				}
			}
		})
	}
}

// A file that Windows leaves missing while it is replaced is waited for; one that is not there,
// or whose writer ended halfway, is not.
func TestFindTellsReplacedFromMissing(t *testing.T) {
	if !Windows {
		t.Skip("a rename is one step here")
	}
	d := t.TempDir()
	p := filepath.Join(d, "f")
	start := time.Now()
	for range 100 {
		if _, err := Read(p); err == nil {
			t.Fatal("found")
		}
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("100 looks at a missing file took %v", took)
	}
	tmp := filepath.Join(d, ".f.tmp1")
	if err := os.WriteFile(tmp, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = os.Rename(tmp, p)
	}()
	if s, err := Read(p); s != "new\n" {
		t.Errorf("%q %v", s, err)
	}
	old := time.Now().Add(-time.Minute)
	left := filepath.Join(d, ".g.tmp1")
	if err := os.WriteFile(left, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(left, old, old); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	_, _ = Read(filepath.Join(d, "g"))
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Errorf("a new file left a minute ago was waited for: %v", took)
	}
}
