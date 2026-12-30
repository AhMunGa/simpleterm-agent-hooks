package ways

import (
	"context"
	"errors"
	"fmt"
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
	kernel      = syscall.NewLazyDLL("kernel32.dll")
	createPipe  = kernel.NewProc("CreateNamedPipeW")
	connectPipe = kernel.NewProc("ConnectNamedPipe")
	createEvent = kernel.NewProc("CreateEventW")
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
	l.mu.Lock()
	l.next = n
	l.mu.Unlock()
	return pipeConn{os.NewFile(uintptr(h), l.path)}, err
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
	for what, says := range map[string]string{
		"another process's": fmt.Sprintf("%s %d", name, os.Getppid()), "no process": name, "nothing": "", "a pipe nobody has": fmt.Sprintf("%s-x %d", name, os.Getpid()),
		"a path": fmt.Sprintf(`..\pipe\%s %d`, name, os.Getpid()),
	} {
		names(says)
		if c, err := dialGrok(context.Background(), f); err == nil {
			_ = c.Close()
			t.Error(what + " was opened")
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
