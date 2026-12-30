package ways

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Grok's daemon listens on a named pipe here, which the user alone can open. The file where its socket is elsewhere names it,
// "grok-agent-host-<32 hex digits> <process id of the daemon>" [measured 2.0.31].

const (
	pipeBusy       = syscall.Errno(231)
	sqosPresent    = 0x00100000
	identification = 0x00010000
)

var pipeServer = syscall.NewLazyDLL("kernel32.dll").NewProc("GetNamedPipeServerProcessId")

func dialGrok(ctx context.Context, file string) (net.Conn, error) {
	b, err := readPrivate(file)
	if err != nil {
		return nil, err
	}
	name, id, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	pid, err := strconv.ParseUint(id, 10, 32)
	if err != nil || name == "" || strings.ContainsAny(name, "\\/") {
		return nil, errors.New("names no pipe")
	}
	path := `\\.\pipe\` + name
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	for {
		// (The server learns who calls and can do nothing in the user's name.)
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING,
			syscall.FILE_FLAG_OVERLAPPED|sqosPresent|identification, 0)
		if err == nil {
			// Whoever took the name after the daemon ended is not the daemon.
			var by uint32
			if r, _, _ := pipeServer.Call(uintptr(h), uintptr(unsafe.Pointer(&by))); r == 0 || uint64(by) != pid {
				_ = syscall.CloseHandle(h)
				return nil, errors.New("another program's pipe")
			}
			return pipeConn{os.NewFile(uintptr(h), path)}, nil
		}
		if err != pipeBusy {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// pipeConn is an end of a pipe as a connection.
type pipeConn struct{ *os.File }

type pipeAddr string

func (pipeAddr) Network() string  { return "pipe" }
func (a pipeAddr) String() string { return string(a) }

func (c pipeConn) LocalAddr() net.Addr  { return pipeAddr(c.Name()) }
func (c pipeConn) RemoteAddr() net.Addr { return pipeAddr(c.Name()) }
