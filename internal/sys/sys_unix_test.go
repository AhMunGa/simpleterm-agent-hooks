//go:build linux || darwin

package sys

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A process that ended and that its parent has not collected takes a signal still, but it runs no
// more: neither Alive nor Named tells of it.
func TestEndedProcess(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep here")
	}
	prog := filepath.Join(t.TempDir(), "st-ended")
	if err := os.Symlink(sleep, prog); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(prog, "60")
	if err := c.Start(); err != nil {
		t.Skip("cannot start a process:", err)
	}
	pid := c.Process.Pid
	name := ""
	for range 100 { // the child is this program until it runs its own
		if p, ok := Table().Get(pid); ok && (p.Comm == "st-ended" || p.Comm == "sleep") {
			name = p.Comm
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !Alive(pid) || !slices.Contains(Table().Named(name), pid) {
		t.Errorf("%d (%q) runs, but is not told of", pid, name)
	}
	_ = c.Process.Kill()
	for range 100 {
		if !Alive(pid) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if Alive(pid) || slices.Contains(Table().Named(name), pid) {
		t.Errorf("%d ended, but is told of as running", pid)
	}
	if _, ok := Table().Get(pid); !ok {
		t.Errorf("%d was collected: this test shows nothing", pid)
	}
	_ = c.Wait()
}
