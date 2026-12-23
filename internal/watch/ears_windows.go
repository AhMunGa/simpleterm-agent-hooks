package watch

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	fileListDirectory = 0x0001

	// Names, sizes and writes. Not attributes, which a search index and a virus scanner set.
	heardBits = syscall.FILE_NOTIFY_CHANGE_FILE_NAME | syscall.FILE_NOTIFY_CHANGE_DIR_NAME |
		syscall.FILE_NOTIFY_CHANGE_SIZE | syscall.FILE_NOTIFY_CHANGE_LAST_WRITE

	// FSCTL_REQUEST_OPLOCK, and what its holder may keep: what it read, and its open handles.
	requestOplock = 0x00090240
	cacheRead     = 1
	cacheHandle   = 2

	driveRemovable = 2
	driveFixed     = 3
	driveRAM       = 6
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	getDriveType = kernel32.NewProc("GetDriveTypeW")
	createEvent  = kernel32.NewProc("CreateEventW")
)

// changes is ReadDirectoryChangesW on a few folders, each with all below it.
type changes struct {
	out  chan []sound
	more chan struct{} // there is something in waiting
	done chan struct{}

	mu      sync.Mutex
	waiting []sound
	folders []*folder
}

// maxWaiting bounds what was heard while git was at work and nobody took it.
const maxWaiting = 50_000

func newEars() (ears, error) {
	e := &changes{out: make(chan []sound), more: make(chan struct{}, 1), done: make(chan struct{})}
	go e.hand()
	return e, nil
}

func (e *changes) deep() bool            { return true }
func (e *changes) drop(string)           {}
func (e *changes) crowded() bool         { return false }
func (e *changes) heard() <-chan []sound { return e.out }

func (e *changes) close() {
	close(e.done)
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.folders {
		go f.letGo()
	}
}

// put keeps what was heard until it is taken: who reads a folder must be free to let go of it.
func (e *changes) put(ss []sound) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.waiting = append(e.waiting, ss...); len(e.waiting) > maxWaiting {
		e.waiting = []sound{{}}
	}
	select {
	case e.more <- struct{}{}:
	default:
	}
}

func (e *changes) hand() {
	for {
		select {
		case <-e.more:
		case <-e.done:
			return
		}
		e.mu.Lock()
		ss := e.waiting
		e.waiting = nil
		e.mu.Unlock()
		if len(ss) == 0 {
			continue
		}
		select {
		case e.out <- ss:
		case <-e.done:
			return
		}
	}
}

// folder is one that is listened to. While it is open Windows lets nobody rename a folder it lies in.
// So it also has an oplock: Windows tells its holder of such a wish first, and waits until the folder
// is closed. A person's own work is not held up for the sake of a screen.
type folder struct {
	e   *changes
	dir string

	mu     sync.Mutex
	h      syscall.Handle // its changes are read from this one
	closed bool
	lock   *oplock

	once  sync.Once
	stop  chan struct{} // closed: let go
	ended chan struct{} // closed: h is, and the oplock
}

func openFolder(dir string, flags uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	// The folder may be deleted meanwhile, and everything in it changed.
	return syscall.CreateFile(p, fileListDirectory, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
}

// add: a disk that has no oplocks (FAT) is not listened to, and the app looks at its beat.
func (e *changes) add(dir string) error {
	h, err := openFolder(dir, 0)
	if err != nil {
		return err
	}
	f := &folder{e: e, dir: dir, h: h, stop: make(chan struct{}), ended: make(chan struct{})}
	if f.lock = f.newOplock(); f.lock == nil {
		_ = syscall.CloseHandle(h)
		return errSystem
	}
	e.mu.Lock()
	e.folders = append(e.folders, f)
	e.mu.Unlock()
	// The system gathers changes from the first call on; the one here returns at once or never, so
	// it is made on a goroutine that says when it is about to.
	began := make(chan struct{})
	go f.read(began)
	go f.guard(f.lock)
	<-began
	return nil
}

// letGo ends the listening and returns when the folder is not open here any more.
func (f *folder) letGo() {
	f.once.Do(func() { close(f.stop) })
	for {
		f.mu.Lock()
		if !f.closed {
			_ = syscall.CancelIoEx(f.h, nil)
		}
		f.mu.Unlock()
		select {
		case <-f.ended:
			return
		case <-time.After(time.Millisecond): // a call was about to begin: only one that runs is cancelled
		}
	}
}

func (f *folder) read(began chan struct{}) {
	b := make([]uint32, 16<<10) // 64 KB, the most a network drive takes; aligned
	if trusted(f.dir) {
		b = make([]uint32, 64<<10)
	}
	close(began)
	for going := true; going; {
		var n uint32
		err := syscall.ReadDirectoryChanges(f.h, (*byte)(unsafe.Pointer(&b[0])), uint32(len(b)*4), true, heardBits, &n, nil, 0)
		switch {
		case err != nil: // let go, or deleted
			going = false
			continue
		case n == 0:
			f.e.put([]sound{{}}) // more than the buffer holds
		default:
			f.e.put(parse(unsafe.Slice((*byte)(unsafe.Pointer(&b[0])), n), f.dir))
		}
		select {
		case <-f.stop:
			going = false
		case <-time.After(pause):
		}
	}
	f.once.Do(func() { close(f.stop) })
	f.mu.Lock()
	f.closed = true
	_ = syscall.CloseHandle(f.h)
	f.lock.end() // last: who wants the folder waits for this one
	f.mu.Unlock()
	close(f.ended)
	f.e.put([]sound{{path: f.dir, kind: gone, is: aFolder}})
}

// guard lets go of the folder when somebody wants it. A change in the folder itself ends an oplock
// too, and there is a new one then.
func (f *folder) guard(o *oplock) {
	for {
		if o.wanted() {
			f.letGo()
			return
		}
		o.end()
		// At once, nearly: without it nobody may rename a folder above. 500 a second take a few
		// hundredths of a processor at most.
		select {
		case <-f.stop:
			return
		case <-time.After(2 * time.Millisecond):
		}
		if o = f.newOplock(); o == nil {
			f.letGo()
			return
		}
		f.mu.Lock()
		f.lock = o
		if f.closed {
			o.end()
		}
		f.mu.Unlock()
	}
}

// oplock is a second handle on a folder, with the question to be told when somebody wants it.
type oplock struct {
	once sync.Once
	h    syscall.Handle

	// Windows writes into these until the question is answered.
	ov  syscall.Overlapped
	ask struct {
		version, size uint16
		level, flags  uint32
	}
	answer struct {
		version, size   uint16
		was, now, flags uint32
		access          uint32
		share, _        uint16
	}
}

// newOplock asks for one until it is given, for a second at most: not in the middle of a change.
func (f *folder) newOplock() *oplock {
	const errInvalidFunction = syscall.Errno(1)
	for began := time.Now(); time.Since(began) < time.Second; {
		o, err := askOplock(f.dir)
		if err == nil {
			return o
		}
		if errors.Is(err, errInvalidFunction) || errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			break
		}
		select {
		case <-f.stop:
			return nil
		case <-time.After(pause):
		}
	}
	return nil
}

// oplocks counts them, for the tests.
var oplocks atomic.Int64

func askOplock(dir string) (*oplock, error) {
	oplocks.Add(1)
	h, err := openFolder(dir, syscall.FILE_FLAG_OVERLAPPED)
	if err != nil {
		return nil, err
	}
	event, _, err := createEvent.Call(0, 1, 0, 0)
	if event == 0 {
		_ = syscall.CloseHandle(h)
		return nil, err
	}
	o := &oplock{h: h}
	o.ov.HEvent = syscall.Handle(event)
	o.ask.version, o.ask.size = 1, uint16(unsafe.Sizeof(o.ask))
	o.ask.level, o.ask.flags = cacheRead|cacheHandle, 1
	o.answer.version, o.answer.size = 1, uint16(unsafe.Sizeof(o.answer))
	var n uint32
	err = syscall.DeviceIoControl(h, requestOplock, (*byte)(unsafe.Pointer(&o.ask)), uint32(unsafe.Sizeof(o.ask)),
		(*byte)(unsafe.Pointer(&o.answer)), uint32(unsafe.Sizeof(o.answer)), &n, &o.ov)
	if errors.Is(err, syscall.ERROR_IO_PENDING) {
		return o, nil
	}
	o.end()
	_ = syscall.CloseHandle(o.ov.HEvent)
	if err == nil {
		err = errors.New("the oplock ended at once")
	}
	return nil, err
}

// wanted waits for the end of the oplock. true: somebody renames or deletes the folder or one above
// it, and waits for its end.
func (o *oplock) wanted() bool {
	_, _ = syscall.WaitForSingleObject(o.ov.HEvent, syscall.INFINITE)
	_ = syscall.CloseHandle(o.ov.HEvent)
	return o.ov.Internal == 0 && o.answer.now == cacheRead
}

func (o *oplock) end() { o.once.Do(func() { _ = syscall.CloseHandle(o.h) }) }

func parse(b []byte, dir string) []sound {
	var ss []sound
	for {
		i := (*syscall.FileNotifyInformation)(unsafe.Pointer(&b[0]))
		name := syscall.UTF16ToString(unsafe.Slice(&i.FileName, i.FileNameLength/2))
		s := sound{path: filepath.Join(dir, name)}
		switch i.Action {
		case syscall.FILE_ACTION_ADDED, syscall.FILE_ACTION_RENAMED_NEW_NAME:
			s.kind = made
		case syscall.FILE_ACTION_REMOVED, syscall.FILE_ACTION_RENAMED_OLD_NAME:
			s.kind = gone
		}
		ss = append(ss, s)
		if i.NextEntryOffset == 0 {
			return ss
		}
		b = b[i.NextEntryOffset:]
	}
}

// trusted tells whether every change in dir is told: on a disk of this computer.
func trusted(dir string) bool {
	v := filepath.VolumeName(dir)
	if len(v) != 2 || v[1] != ':' {
		return false // another computer's, or WSL's
	}
	p, err := syscall.UTF16PtrFromString(v + `\`)
	if err != nil {
		return false
	}
	t, _, _ := getDriveType.Call(uintptr(unsafe.Pointer(p)))
	return t == driveFixed || t == driveRemovable || t == driveRAM
}

// foreign: a folder is heard with all below it.
func foreign(string, string) bool { return false }

func samePath(a, b string) bool {
	return a == b || strings.EqualFold(strings.ReplaceAll(a, "/", `\`), strings.ReplaceAll(b, "/", `\`))
}

func composed(path string) string { return path }
