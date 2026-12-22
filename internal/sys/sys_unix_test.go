//go:build linux || darwin

package sys

import (
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

// A process that ended and that its parent has not collected takes a signal still, but it runs no
// more: neither Alive nor Named tells of it. The process is this test itself, which waits: a sleep of
// the system's may be one program with many names (Ubuntu 26.04).
func TestEndedProcess(t *testing.T) {
	if os.Getenv("SIMPLETERM_TEST_WAITS") != "" {
		time.Sleep(time.Minute)
		return
	}
	c := exec.Command(os.Args[0], "-test.run=^TestEndedProcess$")
	c.Env = append(os.Environ(), "SIMPLETERM_TEST_WAITS=1")
	if err := c.Start(); err != nil {
		t.Skip("cannot start a process:", err)
	}
	pid := c.Process.Pid
	p, ok := Table().Get(pid)
	if !ok || !Alive(pid) || !slices.Contains(Table().Named(p.Comm), pid) {
		t.Errorf("%d (%q) runs, but is not told of", pid, p.Comm)
	}
	_ = c.Process.Kill()
	for range 100 {
		if !Alive(pid) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if Alive(pid) || slices.Contains(Table().Named(p.Comm), pid) {
		t.Errorf("%d ended, but is told of as running", pid)
	}
	if _, ok := Table().Get(pid); !ok {
		t.Errorf("%d was collected: this test shows nothing", pid)
	}
	_ = c.Wait()
}
