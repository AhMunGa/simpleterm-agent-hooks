// Package sys is what differs between operating systems: detached children,
// process groups, the process table, and files replaced in one step.
package sys

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const Windows = runtime.GOOS == "windows"

// Testing lets the test-only overrides in: a program built with -tags hooktest, and Go tests
// that set it. A released program has none of them: they name other addresses for a login
// and for updates, and fix the values that stop a replay.
var Testing = testBuild

// Test tells whether the test-only overrides apply.
func Test() bool { return Testing && os.Getenv("SIMPLETERM_HOOK_TEST") == "1" }

// TestEnv is test-only override SIMPLETERM_HOOK_TEST_<name>, "" outside tests.
func TestEnv(name string) string {
	if !Test() {
		return ""
	}
	return os.Getenv("SIMPLETERM_HOOK_TEST_" + name)
}

// Home is the user's home folder: HOME, on Windows USERPROFILE (Git Bash may
// set another HOME, the app and the other shells do not know it).
func Home() string {
	h, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(h) {
		return ""
	}
	return h
}

// Uint reads a decimal number of at most 12 digits.
func Uint(v string) (int64, bool) {
	if v == "" || len(v) > 12 {
		return 0, false
	}
	var n int64
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0, false
		}
		n = n*10 + int64(v[i]-'0')
	}
	return n, true
}

// Open opens a file for reading, one that another run may be replacing just now too (find). Every
// read of a file under ~/.simpleterm goes through it.
func Open(path string) (f *os.File, err error) {
	err = find(path, func() (err error) {
		f, err = os.Open(path)
		return err
	})
	return f, err
}

// Stat is os.Stat as Open opens.
func Stat(path string) (st os.FileInfo, err error) {
	err = find(path, func() (err error) {
		st, err = os.Stat(path)
		return err
	})
	return st, err
}

// Lstat is os.Lstat as Open opens.
func Lstat(path string) (st os.FileInfo, err error) {
	err = find(path, func() (err error) {
		st, err = os.Lstat(path)
		return err
	})
	return st, err
}

// find looks at a file until it is found. On Windows a rename over a file is not one step for a
// reader: it is refused the file for a moment, and now and then finds none there at all, for 56 ms
// in one of 13,500 replacements on Windows Server 2025. The new file is beside it all that time
// (replacing), which tells such a file from one that is not there: nobody waits for that one.
func find(path string, look func() error) error {
	err := look()
	for i := 0; Windows && err != nil && i < 20; i++ {
		if errors.Is(err, os.ErrNotExist) && !replacing(path) {
			// (Replaced to the end between the two looks.)
			if err = look(); err == nil || errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		time.Sleep(25 * time.Millisecond)
		err = look()
	}
	return err
}

// Read is a whole file.
func Read(path string) (string, error) {
	f, err := Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

// Head is the first n bytes of a file.
func Head(path string, n int64) (string, error) {
	f, err := Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, n))
	return string(b), err
}

// Tail is the last n bytes of a file, and whether more came before them.
func Tail(path string, n int64) (string, bool, error) {
	f, err := Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	off := st.Size() - n
	if off > 0 {
		if _, err = f.Seek(off, io.SeekStart); err != nil {
			return "", false, err
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, n))
	return string(b), off > 0, err
}

// From is the file from offset off on, at most n bytes.
func From(path string, off, n int64) (string, error) {
	f, err := Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err = f.Seek(off, io.SeekStart); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, n))
	return string(b), err
}

// Size is a plain file's size, -1 when there is none.
func Size(path string) int64 {
	st, err := Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return -1
	}
	return st.Size()
}

// Private tells whether a file is this user's and closed to others (on Windows: true; its
// folders under the profile are the user's).
func Private(st os.FileInfo) bool { return ownFile(st) && (Windows || st.Mode().Perm()&0o077 == 0) }

// Own tells whether a file is this user's (on Windows: true, as Private).
func Own(st os.FileInfo) bool { return ownFile(st) }

// IsFile tells whether path is a plain file (links followed).
func IsFile(path string) bool { return path != "" && Size(path) >= 0 }

// IsDir tells whether path is a folder.
func IsDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// Line is line n (from 1) of a small file, without its end.
func Line(path string, n int) string {
	s, err := Head(path, 65536)
	if err != nil {
		return ""
	}
	return LineOf(s, n)
}

// LineOf is line n (from 1) of s.
func LineOf(s string, n int) string {
	for ; n > 1; n-- {
		k := strings.IndexByte(s, '\n')
		if k < 0 {
			return ""
		}
		s = s[k+1:]
	}
	s, _, _ = strings.Cut(s, "\n")
	return strings.TrimSuffix(s, "\r")
}

// Lines calls fn for each line of s.
func Lines(s string, fn func(string)) {
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(nil, len(s)+1)
	for sc.Scan() {
		fn(sc.Text())
	}
}

// EachLine calls fn for every line of a file that can be large, with at most its first MiB.
func EachLine(path string, fn func([]byte)) {
	f, err := Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for rest := false; ; {
		l, err := r.ReadSlice('\n')
		if len(l) > 0 && !rest {
			fn(bytes.TrimSuffix(l, []byte("\n")))
		}
		if rest = errors.Is(err, bufio.ErrBufferFull); err != nil && !rest {
			return
		}
	}
}

// Age is how long ago a file changed; false when there is none.
func Age(path string) (time.Duration, bool) {
	st, err := Stat(path)
	if err != nil {
		return 0, false
	}
	return time.Since(st.ModTime()), true
}

// Newer tells whether a changed after b (false when either is missing).
func Newer(a, b string) bool {
	sa, e1 := Stat(a)
	sb, e2 := Stat(b)
	return e1 == nil && e2 == nil && sa.ModTime().After(sb.ModTime())
}

// Write writes a file of the user's only in one step: another run that reads it meanwhile finds
// the text before or this one, never an empty file. It may be lost when the machine stops (Replace
// waits for the disk).
func Write(path, text string) error { return replace(path, text, 0o600, false) }

// Restart starts a file over in place, for one that other runs add lines to (Append): a line that
// is being added goes into the same file.
func Restart(path, text string) error {
	return retry(func() error { return os.WriteFile(path, []byte(text), 0o600) })
}

// Append adds text to a file of the user's only.
func Append(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

// Claim creates a file that must not exist yet: one caller gets it.
func Claim(path, text string) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_, _ = f.WriteString(text)
	return f.Close() == nil
}

// Replace writes a file in one step: a new file next to it, renamed over it.
func Replace(path, text string, mode os.FileMode) error { return replace(path, text, mode, true) }

func replace(path, text string, mode os.FileMode, flush bool) error {
	return replaceBytes(path, []byte(text), mode, flush)
}

func replaceBytes(path string, data []byte, mode os.FileMode, flush bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil && flush {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil && !Windows {
		err = os.Chmod(tmp, mode)
	}
	if err == nil {
		err = Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// Rename moves a file over another one.
func Rename(from, to string) error { return retry(func() error { return os.Rename(from, to) }) }

// retry goes on for a moment where another process has the file open: Windows
// refuses to write or replace it meanwhile (a hook that reads it, a virus scan).
func retry(fn func() error) error {
	err := fn()
	for i := 0; Windows && err != nil && !errors.Is(err, os.ErrNotExist) && i < 20; i++ {
		time.Sleep(25 * time.Millisecond)
		err = fn()
	}
	return err
}

// MkPrivate makes folders of the user's only.
func MkPrivate(dirs ...string) error {
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if !Windows {
			_ = os.Chmod(d, 0o700)
		}
	}
	return nil
}

// LookPath finds an agent's executable by the absolute folders of PATH; on
// Windows a real .exe only (a .cmd would go through cmd.exe).
func LookPath(name string) string {
	if Windows {
		name += ".exe"
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && (Windows || st.Mode()&0o111 != 0) {
			return p
		}
	}
	return ""
}

// EnvWithout is the environment without the named variables, and with add.
func EnvWithout(env []string, drop []string, add ...string) []string {
	out := make([]string, 0, len(env)+len(add))
next:
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		for _, d := range drop {
			if k == d || (Windows && strings.EqualFold(k, d)) {
				continue next
			}
		}
		out = append(out, kv)
	}
	return append(out, add...)
}

// Proc is what is read of another process of the same user.
type Proc struct {
	Pid, Ppid int
	Comm      string
}

// Procs reads the process table. Every read of another process goes through it:
// its parent, command name, arguments and terminal, and from its environment the
// one variable that is asked for (SimpleTerm
// if/hook-tab-identity#other-process).
type Procs interface {
	// Get is the parent and command name of a process.
	Get(pid int) (Proc, bool)
	// Args is its arguments joined by blanks.
	Args(pid int) string
	// TTY is its terminal, "" without one.
	TTY(pid int) string
	// Env is the value of one variable of its environment. read is false when
	// the environment could not be read or the variable is there with two values.
	Env(pid int, name string) (v string, read bool)
	// Named lists the user's own processes with a command name.
	Named(name string) []int
}

// Base is the last part of a command name.
func Base(comm string) string {
	if k := strings.LastIndexAny(comm, "/\\"); k >= 0 {
		comm = comm[k+1:]
	}
	if Windows && len(comm) > 4 && strings.EqualFold(comm[len(comm)-4:], ".exe") {
		comm = comm[:len(comm)-4]
	}
	return comm
}

// oneEnv is the value of name among KEY=VALUE entries.
func oneEnv(entries []string, name string) (string, bool) {
	seen, found, v := false, false, ""
	for _, e := range entries {
		k, val, ok := strings.Cut(e, "=")
		if !ok || !isVar(k) {
			continue
		}
		seen = true
		if k != name {
			continue
		}
		if found && val != v {
			return "", false
		}
		found, v = true, val
	}
	return v, seen
}

func isVar(k string) bool {
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return k != ""
}

// NoProcs reads nothing.
type NoProcs struct{}

func (NoProcs) Get(int) (Proc, bool)           { return Proc{}, false }
func (NoProcs) Args(int) string                { return "" }
func (NoProcs) TTY(int) string                 { return "" }
func (NoProcs) Env(int, string) (string, bool) { return "", false }
func (NoProcs) Named(string) []int             { return nil }

// ProcFS reads Linux's /proc (Dir, another folder in tests).
type ProcFS struct{ Dir string }

func (p ProcFS) file(pid int, name string) string {
	return filepath.Join(p.Dir, strconv.Itoa(pid), name)
}

func (p ProcFS) Get(pid int) (Proc, bool) {
	q, _, ok := p.stat(pid)
	return q, ok
}

// stat reads "pid (comm) state ppid ...", where comm may hold blanks and brackets. ended: the
// process is over and only waits to be collected, which in a container without an init
// nobody does.
func (p ProcFS) stat(pid int) (q Proc, ended, ok bool) {
	s, err := Head(p.file(pid, "stat"), 1024)
	a, b := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if err != nil || a < 0 || b < a {
		return Proc{}, false, false
	}
	f := strings.Fields(s[b+1:])
	if len(f) < 2 {
		return Proc{}, false, false
	}
	pp, ok := Uint(f[1])
	return Proc{pid, int(pp), s[a+1 : b]}, f[0] == "Z", ok
}

func (p ProcFS) Args(pid int) string {
	b, err := os.ReadFile(p.file(pid, "cmdline"))
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(bytes.ReplaceAll(b, []byte{0}, []byte{' '})), " ")
}

func (p ProcFS) TTY(pid int) string {
	t, err := os.Readlink(p.file(pid, "fd/0"))
	if err == nil && (strings.HasPrefix(t, "/dev/pts/") || strings.HasPrefix(t, "/dev/tty")) {
		return t
	}
	return ""
}

func (p ProcFS) Env(pid int, name string) (string, bool) {
	b, err := os.ReadFile(p.file(pid, "environ"))
	if err != nil {
		return "", false
	}
	return oneEnv(strings.Split(string(b), "\x00"), name)
}

func (p ProcFS) Named(name string) []int {
	es, err := os.ReadDir(p.Dir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range es {
		pid, ok := Uint(e.Name())
		if !ok {
			continue
		}
		if st, err := os.Stat(filepath.Join(p.Dir, e.Name())); err != nil || !ownFile(st) {
			continue
		}
		if q, ended, ok := p.stat(int(pid)); ok && !ended && q.Comm == name {
			out = append(out, int(pid))
		}
	}
	return out
}

// PS reads the process table with ps (Cmd): the BSDs, and the tests' stand-in.
type PS struct{ Cmd string }

func (p PS) run(args ...string) (string, bool) {
	out, err := Output(2*time.Second, p.Cmd, args...)
	return strings.TrimRight(out, "\n"), err == nil
}

func (p PS) Get(pid int) (Proc, bool) {
	s, ok := p.run("-o", "ppid=", "-o", "comm=", "-p", strconv.Itoa(pid))
	if !ok {
		return Proc{}, false
	}
	a, c, _ := strings.Cut(strings.TrimLeft(s, " "), " ")
	pp, ok := Uint(a)
	return Proc{pid, int(pp), strings.TrimSpace(c)}, ok
}

func (p PS) Args(pid int) string {
	s, _ := p.run("-ww", "-o", "args=", "-p", strconv.Itoa(pid))
	return s
}

func (p PS) TTY(pid int) string {
	s, _ := p.run("-o", "tty=", "-p", strconv.Itoa(pid))
	if s = strings.TrimSpace(s); s == "?" || s == "??" || s == "-" {
		return ""
	}
	return s
}

// Env: ps -E prints the command line and then the environment. The command line
// is taken off the front, so that no word of an argument is read as a variable.
func (p PS) Env(pid int, name string) (string, bool) {
	a, ok := p.run("-ww", "-o", "command=", "-p", strconv.Itoa(pid))
	if !ok || a == "" {
		return "", false
	}
	s, _ := p.run("-E", "-ww", "-o", "command=", "-p", strconv.Itoa(pid))
	r, ok := strings.CutPrefix(s, a)
	if !ok {
		return "", false
	}
	return oneEnv(strings.Fields(r), name)
}

func (p PS) Named(name string) []int {
	s, ok := p.run("-U", strconv.Itoa(os.Getuid()), "-o", "pid=", "-o", "comm=")
	if !ok {
		return nil
	}
	var out []int
	Lines(s, func(l string) {
		a, c, _ := strings.Cut(strings.TrimSpace(l), " ")
		if pid, ok := Uint(a); ok && Base(strings.TrimSpace(c)) == name {
			out = append(out, int(pid))
		}
	})
	return out
}
