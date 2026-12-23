package fsevents

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

//go:cgo_import_dynamic st_dlopen dlopen "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic st_dlsym dlsym "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic st_read read "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic st_write write "/usr/lib/libSystem.B.dylib"

//go:linkname cCall syscall.syscall6
func cCall(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// Addresses of what the assembly holds.
var dlopenAddr, dlsymAddr, createAddr, heardAddr uintptr

// createFn is FSEventStreamCreate, for the code at createAddr.
var createFn uintptr

const (
	coreServices = "/System/Library/Frameworks/CoreServices.framework/CoreServices"
	rtldLazy     = 1
	rtldDefault  = ^uintptr(1)
	utf8Encoding = 0x08000100
	sinceNow     = ^uintptr(0)

	noDefer    = 0x02 // the first change at once, those after it together
	watchRoot  = 0x04
	fileEvents = 0x10
)

// Flags of an event. They may say all that happened to a file in the last moments.
const (
	MustScan    = 0x01 // some events below the path were lost
	RootChanged = 0x20 // the folder itself went, or came back
	Created     = 0x100
	Removed     = 0x200
	InodeMeta   = 0x400
	Renamed     = 0x800
	Modified    = 0x1000
	ChangeOwner = 0x4000
	IsFolder    = 0x20000
)

// Event is one change.
type Event struct {
	Path  string
	Flags uint32
}

// Stream is one folder, heard with all below it.
type Stream struct {
	ref uintptr
	// ours is Go's end of the socket. The other one stays open as long as the program: a last
	// callback may be on its way when the stream ends.
	ours *os.File
}

var errMissing = errors.New("fsevents: a function is missing")

// functions are those of CoreServices and what it loads.
var functions map[string]uintptr

func load() error {
	if functions != nil {
		return nil
	}
	if lib, _, _ := cCall(dlopenAddr, cString(coreServices), rtldLazy, 0, 0, 0, 0); lib == 0 {
		return errMissing
	}
	fn := map[string]uintptr{}
	for _, n := range []string{"FSEventStreamCreate", "FSEventStreamSetDispatchQueue", "FSEventStreamStart",
		"FSEventStreamStop", "FSEventStreamInvalidate", "FSEventStreamRelease", "dispatch_queue_create",
		"CFStringCreateWithCString", "CFArrayCreateMutable", "CFArrayAppendValue"} {
		p, _, _ := cCall(dlsymAddr, rtldDefault, cString(n), 0, 0, 0, 0)
		if p == 0 {
			return errMissing
		}
		fn[n] = p
	}
	createFn, functions = fn["FSEventStreamCreate"], fn
	return nil
}

func call(name string, a ...uintptr) uintptr {
	var v [6]uintptr
	copy(v[:], a)
	r, _, _ := cCall(functions[name], v[0], v[1], v[2], v[3], v[4], v[5])
	return r
}

// cString is s for C.
func cString(s string) uintptr {
	b, err := syscall.BytePtrFromString(s)
	if err != nil {
		return 0
	}
	held = append(held, b)
	return uintptr(unsafe.Pointer(b))
}

// held keeps the few strings C was given from being collected.
var held []*byte

// Open hears dir. hear gets the changes in the order they came, on one goroutine; while it runs, the
// system gathers the next ones. Open and Close are for one goroutine.
func Open(dir string, hear func([]Event)) (*Stream, error) {
	if err := load(); err != nil {
		return nil, err
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Stream, error) {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
		return nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	if err := syscall.SetsockoptInt(fds[1], syscall.SOL_SOCKET, syscall.SO_NOSIGPIPE, 1); err != nil {
		return fail(err)
	}
	path, paths := call("CFStringCreateWithCString", 0, cString(dir), utf8Encoding), call("CFArrayCreateMutable")
	if path == 0 || paths == 0 {
		return fail(errMissing)
	}
	call("CFArrayAppendValue", paths, path)
	// FSEventStreamContext: a version, info, and three functions it does not need.
	about := &[5]uintptr{1: uintptr(fds[1])}
	ref, _, _ := cCall(createAddr, 0, heardAddr, uintptr(unsafe.Pointer(about)), paths, sinceNow, noDefer|watchRoot|fileEvents)
	if ref == 0 {
		return fail(errMissing)
	}
	call("FSEventStreamSetDispatchQueue", ref, call("dispatch_queue_create", cString("simpleterm.watch")))
	if byte(call("FSEventStreamStart", ref)) == 0 {
		return fail(errMissing)
	}
	_ = syscall.SetNonblock(fds[0], true)
	s := &Stream{ref: ref, ours: os.NewFile(uintptr(fds[0]), "fsevents")}
	go s.read(hear)
	return s, nil
}

// Close ends the stream. hear may run once more.
func (s *Stream) Close() {
	// First: a callback that waits for Go goes on then, and the stream waits for it.
	_ = s.ours.Close()
	call("FSEventStreamStop", s.ref)
	call("FSEventStreamInvalidate", s.ref)
	call("FSEventStreamRelease", s.ref)
}

// batch is what the callback writes: its number of events, their paths and their flags.
type batch struct {
	n     uintptr
	paths **byte
	flags *uint32
}

func (s *Stream) read(hear func([]Event)) {
	for {
		var b batch
		if n, err := s.ours.Read((*[unsafe.Sizeof(b)]byte)(unsafe.Pointer(&b))[:]); err != nil || n != int(unsafe.Sizeof(b)) {
			return
		}
		es := make([]Event, b.n)
		paths, flags := unsafe.Slice(b.paths, b.n), unsafe.Slice(b.flags, b.n)
		for i, p := range paths {
			es[i] = Event{goString(p), flags[i]}
		}
		// The callback goes on, and the memory above is no more.
		if _, err := s.ours.Write([]byte{1}); err != nil {
			return
		}
		hear(es)
	}
}

func goString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return strings.Clone(unsafe.String(p, n))
}
