package ways

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Grok's daemon listens on a named pipe here, which the user alone can open. The file where its socket is elsewhere names it,
// "grok-agent-host-<32 hex digits> <process id of the daemon>" [measured 2.0.31]. Names of pipes and process ids are every
// user's: what a daemon that ended has left can be another user's by now, so whoever serves the pipe is looked at.

var (
	errNoPipe  = errors.New("names no pipe")
	errOther   = errors.New("another program's pipe")
	errNotOurs = errors.New("another user's pipe")
)

const (
	pipeBusy       = syscall.Errno(231)
	sqosPresent    = 0x00100000
	identification = 0x00010000
)

var pipeServer = kernel.NewProc("GetNamedPipeServerProcessId")

func dialGrok(ctx context.Context, file string) (net.Conn, error) {
	b, err := readPrivate(file)
	if err != nil {
		return nil, err
	}
	name, id, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	pid, err := strconv.ParseUint(id, 10, 32)
	// (Up to 4 it is the system's own. A name of dots alone is a path: "..".)
	if err != nil || pid <= 4 || strings.Trim(name, ".") == "" || strings.ContainsAny(name, "\\/") {
		return nil, errNoPipe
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
			if err = servedBy(h, uint32(pid)); err != nil {
				_ = syscall.CloseHandle(h)
				return nil, err
			}
			return newPipeConn(h, path)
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

// servedBy is nil where process pid serves pipe h and runs as this user: whoever took the name after the daemon ended is not it.
func servedBy(h syscall.Handle, pid uint32) error {
	var by uint32
	if r, _, _ := pipeServer.Call(uintptr(h), uintptr(unsafe.Pointer(&by))); r == 0 || by != pid {
		return errOther
	} else if !sys.SameUser(int(pid)) {
		return errNotOurs
	}
	return nil
}
