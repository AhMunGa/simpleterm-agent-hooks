package fsevents

import (
	"errors"
	"os"
	"runtime"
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
	ref, queue, path, paths uintptr // C's

	ours   *os.File // Go's end of the socket
	theirs int      // the callback's

	// What C is given the address of. It does not move here.
	name  *byte
	about [5]uintptr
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
		"dispatch_sync_f", "dispatch_release", "free", "CFStringCreateWithCString", "CFArrayCreateMutable",
		"CFArrayAppendValue", "CFRelease"} {
		p, _, _ := cCall(dlsymAddr, rtldDefault, cString(n), 0, 0, 0, 0)
		if p == 0 {
			return errMissing
		}
		fn[n] = p
	}
	createFn, functions, label = fn["FSEventStreamCreate"], fn, cString("simpleterm.watch")
	return nil
}

func call(name string, a ...uintptr) uintptr {
	var v [6]uintptr
	copy(v[:], a)
	r, _, _ := cCall(functions[name], v[0], v[1], v[2], v[3], v[4], v[5])
	return r
}

// cString is s for C, for good.
func cString(s string) uintptr {
	b, err := syscall.BytePtrFromString(s)
	if err != nil {
		return 0
	}
	held = append(held, b)
	return uintptr(unsafe.Pointer(b))
}

// held keeps the few strings load gave C from being collected.
var held []*byte

// label is the name of the queues.
var label uintptr

// Open hears dir, whose name has to be as the disk has it. hear gets the changes in the order they
// came, on one goroutine; while it runs, the system gathers the next ones. Open and Close are for one
// goroutine.
func Open(dir string, hear func([]Event)) (*Stream, error) {
	if err := load(); err != nil {
		return nil, err
	}
	name, err := syscall.BytePtrFromString(dir)
	if err != nil {
		return nil, err
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	_ = syscall.SetNonblock(fds[0], true)
	s := &Stream{ours: os.NewFile(uintptr(fds[0]), "fsevents"), theirs: fds[1], name: name}
	if err := syscall.SetsockoptInt(s.theirs, syscall.SOL_SOCKET, syscall.SO_NOSIGPIPE, 1); err != nil {
		s.Close()
		return nil, err
	}
	s.path = call("CFStringCreateWithCString", 0, uintptr(unsafe.Pointer(s.name)), utf8Encoding)
	s.paths = call("CFArrayCreateMutable")
	s.queue = call("dispatch_queue_create", label)
	if s.path == 0 || s.paths == 0 || s.queue == 0 {
		s.Close()
		return nil, errMissing
	}
	call("CFArrayAppendValue", s.paths, s.path)
	// FSEventStreamContext: a version, info, and three functions it does not need.
	s.about[1] = uintptr(s.theirs)
	s.ref, _, _ = cCall(createAddr, 0, heardAddr, uintptr(unsafe.Pointer(&s.about)), s.paths, sinceNow, noDefer|watchRoot|fileEvents)
	if s.ref == 0 {
		s.Close()
		return nil, errMissing
	}
	call("FSEventStreamSetDispatchQueue", s.ref, s.queue)
	began := byte(call("FSEventStreamStart", s.ref)) != 0
	runtime.KeepAlive(s)
	if !began {
		s.Close()
		return nil, errMissing
	}
	go s.read(hear)
	return s, nil
}

// Close ends the stream. hear may run once more.
func (s *Stream) Close() {
	// First: a callback that waits for Go goes on then, and the stream waits for it. A batch that is
	// being copied is copied to its end before the socket closes (next).
	_ = s.ours.Close()
	if s.ref != 0 {
		call("FSEventStreamStop", s.ref)
		call("FSEventStreamInvalidate", s.ref)
		// No callback comes after those on the queue now. This one does nothing.
		call("dispatch_sync_f", s.queue, 0, functions["free"])
		call("FSEventStreamRelease", s.ref)
	}
	for _, o := range []uintptr{s.paths, s.path} {
		if o != 0 {
			call("CFRelease", o)
		}
	}
	if s.queue != 0 {
		call("dispatch_release", s.queue)
	}
	_ = syscall.Close(s.theirs)
}

// batch is what the callback writes: its number of events, their paths and their flags.
type batch struct {
	n     uintptr
	paths **byte
	flags *uint32
}

func (s *Stream) read(hear func([]Event)) {
	c, err := s.ours.SyscallConn()
	if err != nil {
		return
	}
	for {
		es, ok := next(c)
		if !ok {
			return
		}
		hear(es)
	}
}

// next takes one batch. The callback goes on, and its memory is no more, when it is given its byte
// or the socket closes. A Close waits for the function that Read of a RawConn runs, so both the copy
// and the byte are in there.
func next(c syscall.RawConn) (es []Event, ok bool) {
	err := c.Read(func(fd uintptr) bool {
		var b batch
		n, err := 0, syscall.EINTR
		for err == syscall.EINTR {
			n, err = read(fd, (*[unsafe.Sizeof(b)]byte)(unsafe.Pointer(&b))[:])
		}
		if err == syscall.EAGAIN {
			return false // when there is something, again
		}
		if err != 0 || n != int(unsafe.Sizeof(b)) {
			return true
		}
		es = make([]Event, b.n)
		paths, flags := unsafe.Slice(b.paths, b.n), unsafe.Slice(b.flags, b.n)
		for i, p := range paths {
			es[i] = Event{goString(p), flags[i]}
		}
		_, werr := syscall.Write(int(fd), []byte{1})
		ok = werr == nil
		return true
	})
	return es, ok && err == nil
}

func read(fd uintptr, b []byte) (int, syscall.Errno) {
	n, err := syscall.Read(int(fd), b)
	e, _ := err.(syscall.Errno)
	return n, e
}

func goString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return strings.Clone(unsafe.String(p, n))
}
