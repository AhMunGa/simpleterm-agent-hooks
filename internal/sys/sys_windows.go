package sys

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	createNoWindow       = 0x08000000
	createNewGroup       = 0x00000200
	createBreakaway      = 0x01000000
	processQueryLimited  = 0x1000
	processDupHandle     = 0x0040
	processCreateProcess = 0x0080
	tokenIntegrity       = 25
	jobProcesses         = 3
	stillActive          = 259
	infoCommandLine      = 60
)

// replacing tells whether the file that is to take path's place is beside it (replaceBytes): made in
// the last seconds, or its writer ended and left it.
func replacing(path string) bool {
	p, err := syscall.UTF16PtrFromString(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp*"))
	if err != nil {
		return false
	}
	var d syscall.Win32finddata
	h, err := syscall.FindFirstFile(p, &d)
	if err != nil {
		return false
	}
	defer syscall.FindClose(h)
	for ; err == nil; err = syscall.FindNextFile(h, &d) {
		if age := time.Since(time.Unix(0, d.LastWriteTime.Nanoseconds())); age < 5*time.Second && age > -5*time.Second {
			return true
		}
	}
	return false
}

// Hidden keeps a console window from opening.
func Hidden(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// Detach makes c outlive this process, its console and, where that is allowed,
// the job object the agent put the hook in.
func Detach(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow | createNewGroup | createBreakaway}
}

// StartAway starts what mk makes, detached, so that it outlives this process and the agent's hook. A job that allows no
// breakaway refuses that start. The child then goes under a process above this one that is not in the job (outOfJob): Grok
// Build closes a hook's job as the hook ends, which ends all that is in it [measured 2.0.31], and Copilot CLI makes the same
// job [1.0.129]. Without such a process it stays in the job (Codex keeps the helpers of a hook that ended in time).
func StartAway(mk func() *exec.Cmd) error {
	c := mk()
	Detach(c)
	err := c.Start()
	if err != nil {
		if h := outOfJob(); h != 0 {
			defer syscall.CloseHandle(h)
			c = mk()
			OwnGroup(c)
			c.SysProcAttr.ParentProcess = h
			err = c.Start()
		}
	}
	if err != nil {
		c = mk()
		OwnGroup(c)
		err = c.Start()
	}
	if err != nil {
		return err
	}
	return c.Process.Release()
}

// outOfJob is a process above this one to start a child under, so that the child is not in this one's job: the nearest that is
// in no job at all (the shell that started the agent, say), else the nearest that is not in this one's, which may be in one
// that ends with the agent (Grok Build's service is). 0: there is none. The child gets that process's rights, so it is one of
// the same user with the same rights.
func outOfJob() (best syscall.Handle) {
	var job struct {
		all, there uint32
		ids        [1024]uintptr
	}
	if r, _, _ := jobInfo.Call(0, jobProcesses, uintptr(unsafe.Pointer(&job)), unsafe.Sizeof(job), 0); r == 0 {
		return 0
	}
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0
	}
	mine, born := rightsOf(self), startOf(self)
	if mine == "" {
		return 0
	}
	for _, p := range above(Table(), os.Getpid()) {
		h, err := syscall.OpenProcess(processCreateProcess|processDupHandle|processQueryLimited, false, uint32(p))
		if err != nil {
			break
		}
		// (A process id comes round: what started after its child is not its parent.)
		at, in := startOf(h), int32(1)
		if at == 0 || at > born || rightsOf(h) != mine {
			_ = syscall.CloseHandle(h)
			break
		}
		if r, _, _ := inJob.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&in))); r != 0 && in == 0 {
			if best != 0 {
				_ = syscall.CloseHandle(best)
			}
			return h
		}
		if best == 0 && !slices.Contains(job.ids[:min(int(job.there), len(job.ids))], uintptr(p)) {
			best = h
		} else {
			_ = syscall.CloseHandle(h)
		}
		born = at
	}
	return best
}

// above are the processes above pid, the nearest first, up to the system's own. A process id comes round, so a parent's can be
// that of a process below: a walk that comes back to one it was at ends there.
func above(t Procs, pid int) (out []int) {
	for p := pid; ; {
		q, ok := t.Get(p)
		if !ok || q.Ppid <= 4 || q.Ppid == pid || slices.Contains(out, q.Ppid) {
			return out
		}
		p = q.Ppid
		out = append(out, p)
	}
}

// startOf is when a process started, 0 where that is not told.
func startOf(h syscall.Handle) int64 {
	var at, end, kernel, user syscall.Filetime
	if syscall.GetProcessTimes(h, &at, &end, &kernel, &user) != nil {
		return 0
	}
	return at.Nanoseconds()
}

// rightsOf is a process's user and its integrity level (elevated, as usual, or shut in by a sandbox); "" where that is not told.
func rightsOf(h syscall.Handle) string {
	user, level := tokenOf(h)
	if user == "" || level == "" {
		return ""
	}
	return user + " " + level
}

// SameUser tells whether process pid runs as this one's user; false where that is not told.
func SameUser(pid int) bool {
	if pid <= 4 {
		return false
	}
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	mine, _ := tokenOf(self)
	its, _ := tokenOf(h)
	return mine != "" && its == mine
}

// tokenOf is a process's user and its integrity level, each as its SID, "" where it is not told.
func tokenOf(h syscall.Handle) (user, level string) {
	var t syscall.Token
	if syscall.OpenProcessToken(h, syscall.TOKEN_QUERY, &t) != nil {
		return "", ""
	}
	defer t.Close()
	if u, err := t.GetTokenUser(); err == nil {
		user, _ = u.User.Sid.String()
	}
	var b [16]uint64 // TOKEN_MANDATORY_LABEL and the SID it points to
	var n uint32
	if syscall.GetTokenInformation(t, tokenIntegrity, (*byte)(unsafe.Pointer(&b[0])), uint32(unsafe.Sizeof(b)), &n) == nil {
		level, _ = (*syscall.SIDAndAttributes)(unsafe.Pointer(&b[0])).Sid.String()
	}
	return user, level
}

// OwnGroup makes c the leader of a process group of its own.
func OwnGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow | createNewGroup}
}

// Group is a started command and what it started.
type Group struct{ pid int }

// GroupOf is the group of c.
func GroupOf(c *exec.Cmd) *Group { return &Group{c.Process.Pid} }

// Alive tells whether the command runs.
func (g *Group) Alive() bool { return Alive(g.pid) }

// Kill ends the command and every process under it.
func (g *Group) Kill() {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = "C:\\Windows"
	}
	_, _ = Output(5*time.Second, root+"\\System32\\taskkill.exe", "/T", "/F", "/PID", strconv.Itoa(g.pid))
	if p, err := os.FindProcess(g.pid); err == nil && Alive(g.pid) {
		_ = p.Kill()
	}
}

// Close lets go of the group.
func (g *Group) Close() {}

// Alive tells whether process pid runs.
func Alive(pid int) bool {
	if pid <= 4 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return err == syscall.ERROR_ACCESS_DENIED
	}
	defer syscall.CloseHandle(h)
	var code uint32
	return syscall.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// OnEnd calls fn once on Ctrl+C. Windows ends a process without a word
// otherwise.
func OnEnd(fn func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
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

// IgnoreHup does nothing here.
func IgnoreHup() {}

// KeepOnPipe: such a write fails here anyway.
func KeepOnPipe() (stop func()) { return func() {} }

// OnStop calls fn once when this process is asked to stop: Ctrl+C or Ctrl+Break, and the
// console closing, the user logging off or the system shutting down (which Go reports as
// SIGTERM; Windows ends the process a few seconds later).
func OnStop(fn func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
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

// NoTTYStops does nothing here: Windows stops no process for using its console.
func NoTTYStops() {}

// IsTerminal tells whether f is a console.
func IsTerminal(f *os.File) bool {
	var m uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &m) == nil
}

// Terminal opens the console for writing.
func Terminal() (*os.File, error) { return os.OpenFile("CONOUT$", os.O_RDWR, 0) }

func ownFile(os.FileInfo) bool { return true }

// Umask does nothing: the profile's access list applies.
func Umask() {}

// Table is this system's process table. No other process's environment is read.
func Table() Procs { return &winProcs{} }

type winProcs struct{ all map[int]Proc }

func (w *winProcs) load() {
	if w.all != nil {
		return
	}
	w.all = map[int]Proc{}
	h, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(h)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(h, &e); err == nil; err = syscall.Process32Next(h, &e) {
		p := Proc{int(e.ProcessID), int(e.ParentProcessID), syscall.UTF16ToString(e.ExeFile[:])}
		w.all[p.Pid] = p
	}
}

func (w *winProcs) Get(pid int) (Proc, bool) {
	w.load()
	p, ok := w.all[pid]
	return p, ok
}

var (
	jobInfo = kernel.NewProc("QueryInformationJobObject")
	inJob   = kernel.NewProc("IsProcessInJob")
)

var ntQuery = syscall.NewLazyDLL("ntdll.dll").NewProc("NtQueryInformationProcess")

var tickCount = syscall.NewLazyDLL("kernel32.dll").NewProc("GetTickCount64")

// Booted is when this system started, zero where that is not known.
func Booted() time.Time {
	if tickCount.Find() != nil {
		return time.Time{}
	}
	ms, _, _ := tickCount.Call()
	return time.Now().Add(-time.Duration(ms) * time.Millisecond)
}

// Args is the command line (Windows 8.1 and later give it to a limited query).
func (w *winProcs) Args(pid int) string {
	h, err := syscall.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(h)
	b := make([]uint64, 8200) // a UNICODE_STRING and its text, 64 KiB at most
	var n uint32
	if r, _, _ := ntQuery.Call(uintptr(h), infoCommandLine, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)*8), uintptr(unsafe.Pointer(&n))); r != 0 {
		return ""
	}
	chars := int(*(*uint16)(unsafe.Pointer(&b[0]))) / 2
	head := 2 // UNICODE_STRING: two lengths, then a pointer, in uint16 units
	if unsafe.Sizeof(uintptr(0)) == 8 {
		head = 8
	} else {
		head = 4
	}
	text := unsafe.Slice((*uint16)(unsafe.Pointer(&b[0])), len(b)*4)
	if head+chars > len(text) {
		return ""
	}
	return strings.ReplaceAll(syscall.UTF16ToString(text[head:head+chars]), "\"", "")
}

func (w *winProcs) TTY(int) string                 { return "" }
func (w *winProcs) Env(int, string) (string, bool) { return "", false }
func (w *winProcs) Named(string) []int             { return nil }

// NoSpace tells whether err says that the disk is full: ERROR_HANDLE_DISK_FULL, ERROR_DISK_FULL,
// ERROR_DISK_QUOTA_EXCEEDED.
func NoSpace(err error) bool {
	return errors.Is(err, syscall.Errno(39)) || errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(1295))
}

// ReadOnly tells whether err says that the disk takes no writes: ERROR_WRITE_PROTECT.
func ReadOnly(err error) bool { return errors.Is(err, syscall.Errno(19)) }
