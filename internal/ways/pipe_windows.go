package ways

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// pipeConn is an end of a named pipe as a connection, whose two ways know nothing of each other: HTTP/2 reads and writes at once.
// (An os.File counts one position for both, unguarded, though a pipe has none.)
type pipeConn struct {
	h           syscall.Handle
	name        string
	read, write pipeWay
	over        syscall.Handle // signalled once it is closed
	once        sync.Once
}

// pipeWay is one way of it: a call at a time, which waits until it is done, the pipe is closed or its time is over.
type pipeWay struct {
	one    sync.Mutex
	closed bool           // guarded by one
	done   syscall.Handle // of the call under way

	mu    sync.Mutex
	until time.Time
	moved syscall.Handle // signalled when until changes
}

var (
	kernel       = syscall.NewLazyDLL("kernel32.dll")
	createEvent  = kernel.NewProc("CreateEventW")
	setEvent     = kernel.NewProc("SetEvent")
	waitForAny   = kernel.NewProc("WaitForMultipleObjects")
	overlappedIs = kernel.NewProc("GetOverlappedResult")
)

const (
	pipeEnded  = syscall.Errno(232) // ERROR_NO_DATA
	pipeNobody = syscall.Errno(233) // ERROR_PIPE_NOT_CONNECTED
)

// newPipeConn takes over h, an end that was opened for overlapped calls.
func newPipeConn(h syscall.Handle, name string) (*pipeConn, error) {
	c := &pipeConn{h: h, name: name}
	// (Those that a call resets itself, or that stay, are reset by hand; the one that says "look again" by itself.)
	for _, e := range []struct {
		to   *syscall.Handle
		hand uintptr
	}{{&c.over, 1}, {&c.read.done, 1}, {&c.write.done, 1}, {&c.read.moved, 0}, {&c.write.moved, 0}} {
		r, _, err := createEvent.Call(0, e.hand, 0, 0)
		if r == 0 {
			c.free()
			return nil, err
		}
		*e.to = syscall.Handle(r)
	}
	return c, nil
}

func (c *pipeConn) free() {
	for _, h := range []syscall.Handle{c.h, c.over, c.read.done, c.write.done, c.read.moved, c.write.moved} {
		if h != 0 {
			_ = syscall.CloseHandle(h)
		}
	}
}

// Close ends the calls under way, and lets go of the pipe once they are over.
func (c *pipeConn) Close() error {
	err := net.ErrClosed
	c.once.Do(func() {
		_, _, _ = setEvent.Call(uintptr(c.over))
		for _, w := range []*pipeWay{&c.read, &c.write} {
			w.one.Lock()
			w.mu.Lock()
			w.closed = true
			w.mu.Unlock()
			w.one.Unlock()
		}
		c.free()
		err = nil
	})
	return err
}

// call starts one overlapped call on b and waits for its end.
func (c *pipeConn) call(w *pipeWay, b []byte, start func(syscall.Handle, []byte, *uint32, *syscall.Overlapped) error) (int, error) {
	w.one.Lock()
	defer w.one.Unlock()
	if w.closed {
		return 0, net.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	if _, over := w.left(); over { // (whatever is there to be read)
		return 0, os.ErrDeadlineExceeded
	}
	o := &syscall.Overlapped{HEvent: w.done}
	var pin runtime.Pinner // (Windows has both until the call is over)
	pin.Pin(o)
	pin.Pin(&b[0])
	defer pin.Unpin()
	var n uint32
	if err := start(c.h, b, &n, o); err != nil && err != syscall.ERROR_IO_PENDING {
		return 0, err
	}
	why := c.wait(w)
	if why != nil {
		_ = syscall.CancelIoEx(c.h, o)
	}
	if r, _, err := overlappedIs.Call(uintptr(c.h), uintptr(unsafe.Pointer(o)), uintptr(unsafe.Pointer(&n)), 1); r == 0 && why == nil {
		return int(n), err
	} else if r != 0 {
		return int(n), nil // (done before it could be cancelled)
	}
	return int(n), why
}

// left is how many milliseconds a call may still take, and whether its time is over.
func (w *pipeWay) left() (ms uint32, over bool) {
	w.mu.Lock()
	until := w.until
	w.mu.Unlock()
	if until.IsZero() {
		return syscall.INFINITE, false
	}
	left := time.Until(until)
	return uint32(min(max(left, 0)/time.Millisecond+1, 1<<30)), left <= 0
}

// wait is until the call under way is done (nil), or must be ended.
func (c *pipeConn) wait(w *pipeWay) error {
	on := [...]syscall.Handle{w.done, c.over, w.moved}
	for {
		ms, over := w.left()
		if over {
			return os.ErrDeadlineExceeded
		}
		switch r, _, err := waitForAny.Call(uintptr(len(on)), uintptr(unsafe.Pointer(&on[0])), 0, uintptr(ms)); uint32(r) {
		case 0:
			return nil
		case 1:
			return net.ErrClosed
		case 2, syscall.WAIT_TIMEOUT:
		default:
			return err
		}
	}
}

func (c *pipeConn) Read(b []byte) (int, error) {
	n, err := c.call(&c.read, b, syscall.ReadFile)
	if errors.Is(err, syscall.ERROR_BROKEN_PIPE) || errors.Is(err, pipeEnded) || errors.Is(err, pipeNobody) {
		err = io.EOF
	}
	return n, err
}

func (c *pipeConn) Write(b []byte) (all int, err error) {
	for all < len(b) && err == nil {
		var n int
		n, err = c.call(&c.write, b[all:], syscall.WriteFile)
		all += n
	}
	return all, err
}

func (c *pipeConn) limit(t time.Time, ways ...*pipeWay) error {
	for _, w := range ways {
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return net.ErrClosed
		}
		w.until = t
		_, _, _ = setEvent.Call(uintptr(w.moved))
		w.mu.Unlock()
	}
	return nil
}

func (c *pipeConn) SetDeadline(t time.Time) error      { return c.limit(t, &c.read, &c.write) }
func (c *pipeConn) SetReadDeadline(t time.Time) error  { return c.limit(t, &c.read) }
func (c *pipeConn) SetWriteDeadline(t time.Time) error { return c.limit(t, &c.write) }

type pipeAddr string

func (pipeAddr) Network() string  { return "pipe" }
func (a pipeAddr) String() string { return string(a) }

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr(c.name) }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr(c.name) }
