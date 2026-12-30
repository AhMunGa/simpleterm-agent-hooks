package sqlite

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// writer is a program that keeps a database open and writes it, as an agent does: Python's sqlite3, a statement a
// line, each answered once it is committed.
type writer struct {
	t    *testing.T
	in   io.WriteCloser
	out  *bufio.Reader
	done func()
	path string
}

const program = `
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("pragma page_size=" + sys.argv[2])
c.execute("pragma journal_mode=" + sys.argv[3])
for line in sys.stdin:
    try:
        rows = c.execute(line).fetchall()
        print("ok", rows, flush=True)
    except Exception as e:
        print("no", e, flush=True)
`

func write(t *testing.T, size int, mode string) *writer {
	t.Helper()
	py := "python3"
	if runtime.GOOS == "windows" {
		py = "python"
	}
	if _, err := exec.LookPath(py); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("no Python")
	}
	w := &writer{t: t, path: filepath.Join(t.TempDir(), "store.db")}
	c := exec.Command(py, "-I", "-c", program, w.path, fmt.Sprint(size), mode)
	w.in, _ = c.StdinPipe()
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	w.out = bufio.NewReader(out)
	w.done = func() { _ = w.in.Close(); _ = c.Wait(); w.done = func() {} }
	t.Cleanup(func() { w.done() })
	return w
}

func (w *writer) do(sql string, args ...any) string {
	w.t.Helper()
	if _, err := fmt.Fprintf(w.in, strings.ReplaceAll(sql, "\n", " ")+"\n", args...); err != nil {
		w.t.Fatal(err)
	}
	s, err := w.out.ReadString('\n')
	if err != nil || !strings.HasPrefix(s, "ok") {
		w.t.Fatalf("%s: %q %v", sql, s, err)
	}
	return s
}

// The two tables of Antigravity CLI 1.6.5 that are read, as it makes them.
const (
	steps = "CREATE TABLE `steps` (`idx` integer,`step_type` integer NOT NULL DEFAULT 0,`status` integer NOT NULL DEFAULT 0," +
		"`has_subtrajectory` numeric NOT NULL DEFAULT false,`metadata` blob,`step_payload` blob,`step_format` integer NOT NULL DEFAULT 0,PRIMARY KEY (`idx`))"
	summaries = "CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`preview` text NOT NULL DEFAULT \"a, (b\"," +
		"`status` text NOT NULL DEFAULT \"\",`raw_summary` blob,`has_waiting_steps` numeric NOT NULL DEFAULT false,PRIMARY KEY (`conversation_id`))"
)

func status(t *testing.T, path string, idx int64) (v int64, err error) {
	t.Helper()
	err = Read(path, func(d *DB) error {
		r, err := d.Row("steps", idx, "status")
		if err == nil {
			v = r[0].Int
		}
		return err
	})
	return v, err
}

func TestRowsOfALiveStore(t *testing.T) {
	for _, size := range []int{512, 4096, 32768, 65536} {
		for _, mode := range []string{"wal", "delete"} {
			t.Run(fmt.Sprint(size, mode), func(t *testing.T) {
				w := write(t, size, mode)
				w.do(steps)
				w.do(summaries)
				w.do("begin")
				for k := range 600 {
					w.do("insert into steps values (%d, 3, %d, 0, zeroblob(%d), zeroblob(%d), 1)", k, k%10, k%300, (k%7)*9000)
				}
				for k := range 400 {
					w.do("insert into conversation_summaries values ('%08x-id', 't', '%s', 'S%d', zeroblob(3000), %d)", k*7919, strings.Repeat("가", k*5), k, k%2)
				}
				w.do("commit")
				for _, k := range []int64{0, 1, 299, 598, 599} {
					if v, err := status(t, w.path, k); err != nil || v != k%10 {
						t.Errorf("step %d: %d %v", k, v, err)
					}
				}
				if _, err := status(t, w.path, 600); !errors.Is(err, ErrNone) {
					t.Errorf("a step that is not there: %v", err)
				}
				for _, k := range []int{0, 1, 77, 398, 399} {
					err := Read(w.path, func(d *DB) error {
						r, err := d.RowOf("conversation_summaries", fmt.Sprintf("%08x-id", k*7919), "has_waiting_steps", "status")
						if err == nil && (r[0].Int != int64(k%2) || r[1].Text != fmt.Sprintf("S%d", k)) {
							t.Errorf("summary %d: %+v", k, r)
						}
						return err
					})
					if err != nil {
						t.Errorf("summary %d: %v", k, err)
					}
				}
				if err := Read(w.path, func(d *DB) error {
					_, err := d.RowOf("conversation_summaries", "zz", "status")
					return err
				}); !errors.Is(err, ErrNone) {
					t.Errorf("a conversation that is not there: %v", err)
				}
				// Each commit is seen at once, across checkpoints and a log that begins anew.
				for k := range 40 {
					w.do("update steps set status = %d where idx = 599", 100+k)
					if k%7 == 3 && mode == "wal" {
						w.do("pragma wal_checkpoint(%s)", []string{"passive", "truncate", "restart"}[k%3])
					}
					if v, err := status(t, w.path, 599); err != nil || v != int64(100+k) {
						t.Fatalf("after commit %d: %d %v", k, v, err)
					}
				}
				// What is not committed is not there.
				if mode == "wal" {
					w.do("begin immediate")
					w.do("update steps set status = 9 where idx = 599")
					if v, err := status(t, w.path, 599); err != nil || v != 139 {
						t.Errorf("before its commit: %d %v", v, err)
					}
					w.do("rollback")
				}
				w.done()
				if v, err := status(t, w.path, 599); err != nil || v != 139 {
					t.Errorf("after its program ended: %d %v", v, err)
				}
			})
		}
	}
}

// A writer that never rests: each read is one moment of it, two steps that change together never read apart.
func TestOneMoment(t *testing.T) {
	w := write(t, 4096, "wal")
	w.do(steps)
	w.do("insert into steps values (1, 0, 0, 0, null, zeroblob(20000), 0)")
	w.do("insert into steps values (900, 0, 0, 0, null, zeroblob(20000), 0)")
	w.do("pragma wal_autocheckpoint=5")
	stop, over := make(chan bool), make(chan bool)
	go func() {
		defer close(over)
		for k := 1; ; k++ {
			select {
			case <-stop:
				return
			default:
				w.do("update steps set status = %d", k)
			}
		}
	}()
	good := 0
	for range 2000 {
		var a, b int64
		err := Read(w.path, func(d *DB) error {
			x, err := d.Row("steps", 1, "status")
			if err != nil {
				return err
			}
			y, err := d.Row("steps", 900, "status")
			if err == nil {
				a, b = x[0].Int, y[0].Int
			}
			return err
		})
		if err != nil {
			continue
		}
		if good++; a != b {
			t.Fatalf("two moments: %d and %d", a, b)
		}
	}
	close(stop)
	<-over
	if good < 1000 {
		t.Errorf("only %d of 2000 reads told anything", good)
	}
}

func TestColumns(t *testing.T) {
	for sql, want := range map[string][]string{
		steps:     {"idx", "step_type", "status", "has_subtrajectory", "metadata", "step_payload", "step_format"},
		summaries: {"conversation_id", "title", "preview", "status", "raw_summary", "has_waiting_steps"},
		"CREATE TABLE a(b INTEGER PRIMARY KEY, [c d] text, \"e,f\" numeric(3, 4) default (1+2), CONSTRAINT x UNIQUE(b), CHECK(b > 0))": {"b", "c d", "e,f"},
		"CREATE TABLE a(b)": {"b"},
	} {
		if got := columns(sql); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q", sql, got)
		}
	}
}

// Bytes that are no database, or a cut one, give an error and nothing else.
func TestNoDatabase(t *testing.T) {
	w := write(t, 512, "delete")
	w.do(steps)
	for k := range 50 {
		w.do("insert into steps values (%d, 1, 2, 0, null, zeroblob(2000), 0)", k)
	}
	w.done()
	whole, err := os.ReadFile(w.path)
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	for n := 0; n < len(whole); n += 97 {
		if err := os.WriteFile(bad, whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = status(t, bad, 49)
		// The same bytes with some of them another value.
		b := append([]byte{}, whole...)
		for k := n; k < min(n+7, len(b)); k++ {
			b[k] ^= 0xff
		}
		if err := os.WriteFile(bad, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = status(t, bad, 49)
	}
	if _, err := status(t, filepath.Join(t.TempDir(), "none.db"), 1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
}
