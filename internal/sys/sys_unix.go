//go:build !windows

package sys

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// replacing: a rename here is one step for every reader.
func replacing(string) bool { return false }

// Hidden keeps a console window from opening (Windows).
func Hidden(*exec.Cmd) {}

// Detach makes c outlive this process, its session and its terminal.
func Detach(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// StartAway starts what mk makes, detached, so that it outlives this process.
func StartAway(mk func() *exec.Cmd) error {
	c := mk()
	Detach(c)
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}

// OwnGroup makes c the leader of a process group of its own.
func OwnGroup(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// Group is the process group of a started command.
type Group struct{ pid int }

// GroupOf is the group of c, started with OwnGroup.
func GroupOf(c *exec.Cmd) *Group { return &Group{c.Process.Pid} }

// Alive tells whether a process of the group is left.
func (g *Group) Alive() bool { return syscall.Kill(-g.pid, 0) == nil }

// Kill ends every process of the group: TERM, then KILL to what is left 2 s later.
func (g *Group) Kill() {
	if syscall.Kill(-g.pid, syscall.SIGTERM) != nil {
		return
	}
	for i := 0; i < 20 && g.Alive(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if g.Alive() {
		_ = syscall.Kill(-g.pid, syscall.SIGKILL)
	}
}

// Close lets go of the group.
func (g *Group) Close() {}

// Alive tells whether process pid runs. One that ended and waits to be collected does not, though
// it still takes a signal.
func Alive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return (err == nil || errors.Is(err, syscall.EPERM)) && !ended(pid)
}

// OnEnd calls fn once when the agent ends this process (TERM, INT, HUP).
func OnEnd(fn func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			fn()
		case <-done:
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}

// IgnoreHup keeps this process when its terminal closes.
func IgnoreHup() { signal.Ignore(syscall.SIGHUP) }

// KeepOnPipe has a write to a pipe that nobody reads any more fail, instead of ending this program, until the function it
// gives is called. (Not ignored: programs that this one starts would ignore it too.)
func KeepOnPipe() (stop func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGPIPE)
	return func() { signal.Stop(c) }
}

// OnStop calls fn once when this process is asked to stop: TERM, INT (Ctrl+C) or HUP (its
// terminal or SSH connection closed). A signal it was started with ignored stays ignored, which
// Notify would take back: HUP under nohup, INT for a background job of a script.
func OnStop(fn func()) (stop func()) {
	var sigs []os.Signal
	for _, s := range []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			sigs = append(sigs, s)
		}
	}
	ch := make(chan os.Signal, 1)
	if len(sigs) > 0 {
		signal.Notify(ch, sigs...)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			fn()
		case <-done:
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}

// NoTTYStops lets a process in the background read and write its terminal without being
// stopped for it: a read fails at once instead.
func NoTTYStops() { signal.Ignore(syscall.SIGTTIN, syscall.SIGTTOU) }

// Terminal opens the controlling terminal for writing.
func Terminal() (*os.File, error) {
	return os.OpenFile("/dev/tty", os.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
}

func ownFile(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(s.Uid) == os.Getuid()
}

// NoSpace tells whether err says that the disk, or the user's share of it, is full.
func NoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// ReadOnly tells whether err says that the file system takes no writes.
func ReadOnly(err error) bool { return errors.Is(err, syscall.EROFS) }

// Umask keeps every new file the user's only.
func Umask() { syscall.Umask(0o077) }
