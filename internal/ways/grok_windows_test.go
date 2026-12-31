package ways

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const grokTemp = ""

var (
	createPipe  = kernel.NewProc("CreateNamedPipeW")
	connectPipe = kernel.NewProc("ConnectNamedPipe")
)

// pipeListener hands out the ends of a named pipe, one waiting at a time, as Grok's daemon does.
type pipeListener struct {
	path string
	mu   sync.Mutex
	next syscall.Handle
	over bool
}

func (l *pipeListener) make() (syscall.Handle, error) {
	p, _ := syscall.UTF16PtrFromString(l.path)
	h, _, err := createPipe.Call(uintptr(unsafe.Pointer(p)), 3|syscall.FILE_FLAG_OVERLAPPED, 0, 255, 65536, 65536, 0, 0)
	if syscall.Handle(h) == syscall.InvalidHandle {
		return 0, err
	}
	return syscall.Handle(h), nil
}

func listenPipe(name string) (*pipeListener, error) {
	l := &pipeListener{path: `\\.\pipe\` + name}
	h, err := l.make()
	l.next = h
	return l, err
}

func (l *pipeListener) Accept() (net.Conn, error) {
	e, _, _ := createEvent.Call(0, 1, 0, 0)
	defer syscall.CloseHandle(syscall.Handle(e))
	o := syscall.Overlapped{HEvent: syscall.Handle(e)}
	l.mu.Lock()
	h := l.next
	l.mu.Unlock()
	if r, _, err := connectPipe.Call(uintptr(h), uintptr(unsafe.Pointer(&o))); r == 0 && err != syscall.ERROR_IO_PENDING && err != syscall.Errno(535) {
		return nil, err
	} else if err == syscall.ERROR_IO_PENDING {
		for {
			if s, _ := syscall.WaitForSingleObject(syscall.Handle(e), 50); s == syscall.WAIT_OBJECT_0 {
				break
			}
			l.mu.Lock()
			over := l.over
			l.mu.Unlock()
			if over {
				_ = syscall.CancelIoEx(h, &o)
				_, _ = syscall.WaitForSingleObject(syscall.Handle(e), 1000)
				_ = syscall.CloseHandle(h)
				return nil, net.ErrClosed
			}
		}
	}
	n, err := l.make()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.next = n
	l.mu.Unlock()
	return newPipeConn(h, l.path)
}

func (l *pipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over = true
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.path) }

func pipeName(path string) string {
	return "simpleterm-test-" + strings.NewReplacer("\\", "-", "/", "-", ":", "").Replace(path)
}

func listenGrok(path string) (net.Listener, error) {
	l, err := listenPipe(pipeName(path))
	if err != nil {
		return nil, err
	}
	return l, os.WriteFile(path, fmt.Appendf(nil, "%s %d\n", pipeName(path), os.Getpid()), 0o600)
}

// The file names the pipe and whose it is: another program that took the name is told nothing.
func TestGrokPipe(t *testing.T) {
	s := newGrokStand(t, "one:host:1")
	home := filepath.Dir(filepath.Dir(s.sock))
	if got := GrokSockets(home, []int{8, 7}); !slices.Equal(got, []string{s.sock}) {
		t.Errorf("%v", got)
	}
	if gs := FindGrok(context.Background(), []string{s.sock}, "00000000-0000-4000-8000-000000000000"); len(gs) != 0 {
		t.Error("a daemon without the session was taken")
	}
	name, f := pipeName(s.sock), filepath.Join(home, "agent-host", "daemon-9.sock")
	names := func(says string) {
		t.Helper()
		if err := os.WriteFile(f, []byte(says), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for what, c := range map[string]struct {
		says string
		want error // nil: any
	}{
		"another process's": {fmt.Sprintf("%s %d", name, os.Getppid()), errOther}, "no process": {name, errNoPipe}, "nothing": {"", errNoPipe},
		"a pipe nobody has": {fmt.Sprintf("%s-x %d", name, os.Getpid()), nil}, "a path": {fmt.Sprintf(`..\pipe\%s %d`, name, os.Getpid()), errNoPipe},
		"the folder": {fmt.Sprintf(". %d", os.Getpid()), errNoPipe}, "the folder above": {fmt.Sprintf(".. %d", os.Getpid()), errNoPipe},
		"dots": {fmt.Sprintf("... %d", os.Getpid()), errNoPipe}, "no name": {fmt.Sprintf(" %d", os.Getpid()), errNoPipe},
		"the idle process's": {name + " 0", errNoPipe}, "the system's": {name + " 4", errNoPipe}, "less than none": {name + " -1", errNoPipe},
		"a number too large": {name + " 4294967296", errNoPipe}, "a number and more": {fmt.Sprintf("%s %d x", name, os.Getpid()), errNoPipe},
	} {
		names(c.says)
		if got, err := dialGrok(context.Background(), f); err == nil {
			_ = got.Close()
			t.Error(what + " was opened")
		} else if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// One that listens and never answers holds up nobody.
	mute, err := listenPipe(name + "-mute")
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(mute.next)
	names(fmt.Sprintf("%s-mute %d", name, os.Getpid()))
	t0 := time.Now()
	if gs := FindGrok(context.Background(), []string{f, s.sock}, grokSession); len(gs) != 1 || time.Since(t0) > openFor+time.Second {
		t.Errorf("beside a mute one: %d in %v", len(gs), time.Since(t0))
	}
	// Its only end is taken: the call waits for one no longer than it may.
	ctx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	if c, err := dialGrok(ctx, f); err == nil {
		_ = c.Close()
		t.Error("a pipe whose ends are all taken was opened")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

// A pipe that another user's process serves is not opened, though the file names both as they are: the system has some that anybody
// may open.
func TestGrokPipeOfAnotherUser(t *testing.T) {
	f, asked := filepath.Join(t.TempDir(), "daemon-9.sock"), 0
	for _, name := range []string{"lsass", "ntsvcs", "wkssvc", "srvsvc", "eventlog", "atsvc"} {
		p, _ := syscall.UTF16PtrFromString(`\\.\pipe\` + name)
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, sqosPresent|identification, 0)
		if err != nil {
			continue
		}
		var by uint32
		r, _, _ := pipeServer.Call(uintptr(h), uintptr(unsafe.Pointer(&by)))
		_ = syscall.CloseHandle(h)
		if r == 0 || by <= 4 {
			continue
		}
		if err := os.WriteFile(f, fmt.Appendf(nil, "%s %d\n", name, by), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := dialGrok(context.Background(), f)
		if err == nil {
			_ = c.Close()
		}
		if asked++; !errors.Is(err, errNotOurs) {
			t.Errorf("%s of process %d: %v", name, by, err)
		}
	}
	if asked == 0 {
		t.Fatal("no pipe of the system's could be asked")
	}
}

// Only what is in Grok's own folder names a pipe: the folder for temporary files can be everybody's. And only a plain file does.
func TestGrokSocketsOnWindows(t *testing.T) {
	s := newGrokStand(t, "one:host:1")
	home, temp := filepath.Dir(filepath.Dir(s.sock)), t.TempDir()
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	if got := os.TempDir(); got != temp {
		t.Fatal(got)
	}
	planted := filepath.Join(temp, fmt.Sprintf("grok-%d", os.Getuid()), "daemon-7.sock")
	b, err := os.ReadFile(s.sock)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{os.Mkdir(filepath.Dir(planted), 0o700), os.WriteFile(planted, b, 0o600), os.Mkdir(filepath.Join(home, "agent-host", "daemon-6.sock"), 0o700)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := GrokSockets(home, []int{6, 7}); !slices.Equal(got, []string{s.sock}) {
		t.Errorf("%v", got)
	}
	if g, err := OpenGrok(context.Background(), filepath.Join(home, "agent-host", "daemon-6.sock"), grokSession); err == nil {
		g.Close()
		t.Error("a folder was opened")
	}
}

// Both ways of a pipe at once, a time limit that ends one read and no other, and each way that it ends.
func TestPipeConn(t *testing.T) {
	name := pipeName(t.TempDir())
	l, err := listenPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.CloseHandle(l.next) }()
	ends := func() (here, there net.Conn) {
		t.Helper()
		f := filepath.Join(t.TempDir(), "daemon-1.sock")
		if err := os.WriteFile(f, fmt.Appendf(nil, "%s %d", name, os.Getpid()), 0o600); err != nil {
			t.Fatal(err)
		}
		got := make(chan net.Conn, 1)
		go func() {
			c, _ := l.Accept()
			got <- c
		}()
		here, err := dialGrok(context.Background(), f)
		if there = <-got; err != nil || there == nil {
			t.Fatal(err, there)
		}
		return here, there
	}
	here, there := ends()
	big := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	var wg sync.WaitGroup
	for _, c := range []net.Conn{here, there} {
		wg.Go(func() {
			if n, err := c.Write(big); n != len(big) || err != nil {
				t.Error("wrote", n, err)
			}
		})
		wg.Go(func() {
			got := make([]byte, len(big))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, big) {
				t.Error("read", err)
			}
		})
	}
	wg.Wait()
	b := make([]byte, 8)
	_ = here.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if n, err := here.Read(b); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("past its time:", n, err)
	}
	// Past its time nothing is read or written, though it could be at once, and what is there stays.
	if _, err := there.Write([]byte("there")); err != nil {
		t.Fatal(err)
	}
	_ = here.SetDeadline(time.Now().Add(-time.Second))
	for range 20 {
		if n, err := here.Read(b); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("read past its time:", n, err)
		}
		if n, err := here.Write(b); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("written past its time:", n, err)
		}
	}
	_ = here.SetDeadline(time.Time{})
	if n, err := here.Read(b); string(b[:n]) != "there" || err != nil {
		t.Errorf("%q %v", b[:n], err)
	}
	// One that comes while a read waits ends that; without one it waits on.
	_ = here.SetReadDeadline(time.Time{})
	time.AfterFunc(30*time.Millisecond, func() { _ = here.SetDeadline(time.Now()) })
	if _, err := here.Read(b); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("a time set meanwhile:", err)
	}
	_ = here.SetDeadline(time.Time{})
	time.AfterFunc(30*time.Millisecond, func() { _, _ = there.Write([]byte("hi")) })
	if n, err := here.Read(b); string(b[:n]) != "hi" || err != nil {
		t.Errorf("%q %v", b[:n], err)
	}
	time.AfterFunc(30*time.Millisecond, func() { _ = there.Close() })
	if n, err := here.Read(b); n != 0 || err != io.EOF {
		t.Error("the other end closed:", n, err)
	}
	if _, err := here.Write(big); err == nil {
		t.Error("wrote to nobody")
	}
	_ = here.Close()
	here, there = ends()
	defer there.Close()
	time.AfterFunc(30*time.Millisecond, func() { _ = here.Close() })
	if _, err := here.Read(b); !errors.Is(err, net.ErrClosed) {
		t.Error("closed while it reads:", err)
	}
	for what, err := range map[string]error{"close": here.Close(), "deadline": here.SetDeadline(time.Now())} {
		if !errors.Is(err, net.ErrClosed) {
			t.Error(what, "after it was closed:", err)
		}
	}
	if _, err := here.Write(b); !errors.Is(err, net.ErrClosed) {
		t.Error("written after it was closed:", err)
	}
}
