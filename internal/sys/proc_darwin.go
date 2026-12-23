package sys

import (
	"bytes"
	"encoding/binary"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Table is this system's process table: sysctl, as ps reads it, without starting
// a ps for each look (a tab's identity takes a dozen).
func Table() Procs { return kernProcs{} }

// Booted is when this system started, zero where that is not known.
func Booted() time.Time {
	b := sysctl(ctlKern, kernBootTime)
	if len(b) < 8 {
		return time.Time{}
	}
	return time.Unix(int64(binary.LittleEndian.Uint64(b)), 0)
}

type kernProcs struct{}

const (
	ctlKern       = 1
	kernProc      = 14
	kernBootTime  = 21
	kernProcPid   = 1
	kernProcUID   = 5
	kernProcArgs2 = 49
	kinfoSize     = 648 // struct kinfo_proc, 64-bit
	offStat       = 36
	offPid        = 40
	offComm       = 243
	offPpid       = 560
	offTdev       = 572
	statZombie    = 5 // SZOMB
)

func sysctl(mib ...int32) []byte {
	for range 4 {
		var n uintptr
		_, _, e := syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
			0, uintptr(unsafe.Pointer(&n)), 0, 0)
		if e != 0 || n == 0 {
			return nil
		}
		n += n/8 + 4096 // processes start meanwhile
		b := make([]byte, n)
		_, _, e = syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
			uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
		if e == syscall.ENOMEM {
			continue
		}
		if e != 0 {
			return nil
		}
		return b[:n]
	}
	return nil
}

func le32(b []byte, off int) int { return int(int32(binary.LittleEndian.Uint32(b[off:]))) }

func kinfo(b []byte) Proc {
	comm := b[offComm : offComm+17]
	if k := bytes.IndexByte(comm, 0); k >= 0 {
		comm = comm[:k]
	}
	return Proc{le32(b, offPid), le32(b, offPpid), string(comm)}
}

func one(pid int) []byte {
	b := sysctl(ctlKern, kernProc, kernProcPid, int32(pid))
	if len(b) < kinfoSize || le32(b, offPid) != pid {
		return nil
	}
	return b
}

// ended: pid is over and only waits to be collected.
func ended(pid int) bool {
	b := one(pid)
	return b != nil && b[offStat] == statZombie
}

func (kernProcs) Get(pid int) (Proc, bool) {
	b := one(pid)
	if b == nil {
		return Proc{}, false
	}
	return kinfo(b), true
}

func (kernProcs) TTY(pid int) string {
	b := one(pid)
	if b == nil || le32(b, offTdev) == -1 {
		return ""
	}
	return "tty" + strconv.Itoa(le32(b, offTdev))
}

// argBuf is the buffer of procArgs, KERN_ARGMAX bytes (1 MiB): made once a run, not for every
// process a walk up from the hook reads.
var argBuf struct {
	sync.Mutex
	b []byte
}

// procArgs is argc, the executable's path, the arguments and the environment
// (none for another user's process and for macOS's own programs).
func procArgs(pid int) (args, env []string, ok bool) {
	argBuf.Lock()
	defer argBuf.Unlock()
	if argBuf.b == nil {
		size := sysctl(ctlKern, 8) // KERN_ARGMAX
		if len(size) < 4 || le32(size, 0) <= 0 {
			return nil, nil, false
		}
		argBuf.b = make([]byte, le32(size, 0))
	}
	mib := [...]int32{ctlKern, kernProcArgs2, int32(pid)}
	b := argBuf.b
	n := uintptr(len(b))
	_, _, e := syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), 3,
		uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
	if e != 0 || n < 4 {
		return nil, nil, false
	}
	b = b[:n]
	argc := le32(b, 0)
	b = b[4:]
	k := bytes.IndexByte(b, 0)
	if k < 0 || argc < 0 {
		return nil, nil, false
	}
	b = bytes.TrimLeft(b[k:], "\x00")
	for len(b) > 0 {
		k := bytes.IndexByte(b, 0)
		if k < 0 {
			k = len(b)
		}
		s := string(b[:k])
		b = b[min(k+1, len(b)):]
		if len(args) < argc {
			args = append(args, s)
		} else if s == "" {
			break
		} else {
			env = append(env, s)
		}
	}
	return args, env, true
}

func (kernProcs) Args(pid int) string {
	a, _, _ := procArgs(pid)
	return strings.Join(a, " ")
}

func (kernProcs) Env(pid int, name string) (string, bool) {
	_, env, ok := procArgs(pid)
	if !ok {
		return "", false
	}
	return oneEnv(env, name)
}

func (kernProcs) Named(name string) []int {
	b := sysctl(ctlKern, kernProc, kernProcUID, int32(os.Getuid()))
	var out []int
	for ; len(b) >= kinfoSize; b = b[kinfoSize:] {
		if p := kinfo(b); p.Comm == name && b[offStat] != statZombie {
			out = append(out, p.Pid)
		}
	}
	return out
}
