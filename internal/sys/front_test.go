//go:build darwin || linux

package sys

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Whose the terminal is, asked of real processes in one: the program in front has it, one behind it and one that was stopped
// (Ctrl+Z: its shell reads the keys then, as it does here what was typed before) have not.
func TestFront(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("no script(1) to make a terminal")
	}
	d := filepath.Join(t.TempDir(), "t")
	args := []string{"-q", "/dev/null", "/bin/sh", "-i"}
	if runtime.GOOS == "linux" {
		args = []string{"-qc", "/bin/sh -i", "/dev/null"}
	}
	c := exec.Command(script, args...)
	c.Env = append(os.Environ(), "ENV=")
	in, _ := c.StdinPipe() // (kept open: script ends with its input)
	defer in.Close()
	if err = c.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err = in.Write([]byte("sleep 60 & echo $! >'" + d + ".behind'\n" +
		"sh -c 'echo $$ >\"$0\"; exec sleep 60' '" + d + ".front'\n" +
		"echo $$ >'" + d + ".shell'; sleep 60\n")); err != nil {
		t.Fatal(err)
	}
	var pids []int
	t.Cleanup(func() {
		for _, p := range pids {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		_ = c.Process.Kill()
		_ = c.Wait()
	})
	pid := func(name string) (p int) {
		for end := time.Now().Add(10 * time.Second); p == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			b, _ := os.ReadFile(d + "." + name)
			p, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if p == 0 {
			t.Fatal(name + " did not start")
		}
		pids = append(pids, p)
		return p
	}
	is := func(what string, p int, want bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); Front(p) != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("%s: %v", what, !want)
				return
			}
		}
	}
	behind, front := pid("behind"), pid("front")
	is("the program in front", front, true)
	is("one behind it", behind, false)
	_ = syscall.Kill(front, syscall.SIGSTOP)
	shell := pid("shell")
	is("one that was stopped", front, false)
	_ = syscall.Kill(front, syscall.SIGKILL)
	is("one that ended", front, false)
	is("the shell, while a command of its own runs", shell, false)
	is("one without a terminal", os.Getppid(), Front(os.Getppid()))
	is("no process", 1<<22+9, false)
}
