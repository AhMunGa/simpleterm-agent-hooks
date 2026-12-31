package sys

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// TestAwayStandIn is no test: it is what TestStartAway starts, by SIMPLETERM_AWAY: "hook" is a hook in a job of its own, which
// starts the others, "away" and "plain" are its children.
func TestAwayStandIn(t *testing.T) {
	dir, what := os.Getenv("SIMPLETERM_AWAY_DIR"), os.Getenv("SIMPLETERM_AWAY")
	there := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}
	child := func(name string) *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^TestAwayStandIn$")
		c.Env = append(os.Environ(), "SIMPLETERM_AWAY="+name)
		return c
	}
	put := func(name string) { _ = os.WriteFile(filepath.Join(dir, name), nil, 0o600) }
	wait := func(is func() bool) bool {
		for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				return false
			}
		}
		return true
	}
	switch what {
	case "":
		t.Skip("run by TestStartAway")
	case "hook":
		wait(there("in-job"))
		p := child("plain")
		OwnGroup(p)
		if err := p.Start(); err != nil {
			put("plain: " + err.Error())
		}
		if err := StartAway(func() *exec.Cmd { return child("away") }); err != nil {
			put("away: " + err.Error())
		}
		wait(there("plain.up"))
		wait(there("away.up"))
	default:
		put(what + ".up")
		if wait(there("job-over")) {
			put(what + ".outlived")
		}
	}
}

// The rights of a process are its user's and its level's, and this one has its own.
func TestRightsOf(t *testing.T) {
	self, _ := syscall.GetCurrentProcess()
	if got := rightsOf(self); !strings.HasPrefix(got, "S-1-5-") || !strings.Contains(got, " S-1-16-") {
		t.Errorf("%q", got)
	}
	if at := startOf(self); at <= 0 || at > time.Now().UnixNano() {
		t.Error("started", at)
	}
	if rightsOf(0) != "" || startOf(0) != 0 {
		t.Error("no process has rights")
	}
}

// This process's user is its own and its parent's, and none that is the system's, gone or not told.
func TestSameUser(t *testing.T) {
	w := &winProcs{}
	w.load()
	system := 0
	for pid, p := range w.all {
		if strings.EqualFold(p.Comm, "services.exe") {
			system = pid
		}
	}
	if system == 0 {
		t.Fatal("no process of the system's")
	}
	for pid, want := range map[int]bool{os.Getpid(): true, os.Getppid(): true, system: false, 4: false, 0: false, -1: false, 1 << 30: false} {
		if got := SameUser(pid); got != want {
			t.Errorf("process %d: %v", pid, got)
		}
	}
}

type fakeProcs struct {
	Procs
	up map[int]int
}

func (f fakeProcs) Get(pid int) (Proc, bool) {
	p, ok := f.up[pid]
	return Proc{Pid: pid, Ppid: p}, ok
}

// A process id that came round makes no walk without an end.
func TestAbove(t *testing.T) {
	for name, c := range map[string]struct {
		up   map[int]int
		want []int
	}{
		"up to the system's":     {map[int]int{100: 90, 90: 80, 80: 4}, []int{90, 80}},
		"up to one that is gone": {map[int]int{100: 90, 90: 80}, []int{90, 80}},
		"its own parent":         {map[int]int{100: 100}, nil},
		"back to the start":      {map[int]int{100: 90, 90: 80, 80: 100}, []int{90, 80}},
		"a ring above":           {map[int]int{100: 90, 90: 80, 80: 70, 70: 90}, []int{90, 80, 70}},
		"nothing is told":        {nil, nil},
	} {
		if got := above(fakeProcs{up: c.up}, 100); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// An agent that ends a hook's job with the hook does not end what the hook leaves behind.
func TestStartAway(t *testing.T) {
	dir := t.TempDir()
	is := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	until := func(name string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !is(name); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				es, _ := os.ReadDir(dir)
				t.Fatal(name, "did not come:", es)
			}
		}
	}
	job, _, err := kernel.NewProc("CreateJobObjectW").Call(0, 0)
	if job == 0 {
		t.Fatal(err)
	}
	var limits [144]byte // JOBOBJECT_EXTENDED_LIMIT_INFORMATION, KILL_ON_JOB_CLOSE alone, as Grok Build and Copilot CLI set it
	*(*uint32)(unsafe.Pointer(&limits[16])) = 0x2000
	if r, _, err := kernel.NewProc("SetInformationJobObject").Call(job, 9, uintptr(unsafe.Pointer(&limits[0])), 144); r == 0 {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestAwayStandIn$")
	c.Env = append(os.Environ(), "SIMPLETERM_AWAY=hook", "SIMPLETERM_AWAY_DIR="+dir)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	h, err := syscall.OpenProcess(0x1F0FFF, false, uint32(c.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if r, _, err := kernel.NewProc("AssignProcessToJobObject").Call(job, uintptr(h)); r == 0 {
		t.Fatal(err)
	}
	_ = syscall.CloseHandle(h)
	put := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("in-job")
	until("plain.up")
	until("away.up")
	_ = c.Wait()
	_ = syscall.CloseHandle(syscall.Handle(job))
	time.Sleep(300 * time.Millisecond)
	put("job-over")
	until("away.outlived")
	time.Sleep(300 * time.Millisecond)
	if is("plain.outlived") {
		t.Error("the job ended nothing: the test shows nothing")
	}
}
