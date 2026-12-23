package watch

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	fileListDirectory = 0x0001

	// Names, sizes and writes. Not attributes, which a search index and a virus scanner set.
	heardBits = syscall.FILE_NOTIFY_CHANGE_FILE_NAME | syscall.FILE_NOTIFY_CHANGE_DIR_NAME |
		syscall.FILE_NOTIFY_CHANGE_SIZE | syscall.FILE_NOTIFY_CHANGE_LAST_WRITE

	driveRemovable = 2
	driveFixed     = 3
	driveRAM       = 6
)

var getDriveType = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW")

// changes is ReadDirectoryChangesW on a few folders, each with all below it.
type changes struct {
	out  chan []sound
	done chan struct{}
	mu   sync.Mutex
	open []syscall.Handle
}

func newEars() (ears, error) {
	return &changes{out: make(chan []sound), done: make(chan struct{})}, nil
}

func (e *changes) deep() bool            { return true }
func (e *changes) drop(string)           {}
func (e *changes) crowded() bool         { return false }
func (e *changes) heard() <-chan []sound { return e.out }

func (e *changes) add(dir string) error {
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	// The folder may be deleted meanwhile, and everything in it changed.
	h, err := syscall.CreateFile(p, fileListDirectory, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.open = append(e.open, h)
	e.mu.Unlock()
	// The system gathers changes from the first call on; the one here returns at once or never, so
	// it is made on a goroutine that says when it is about to.
	began := make(chan struct{})
	go e.read(h, dir, began)
	<-began
	return nil
}

func (e *changes) close() {
	close(e.done)
	// A call may be about to begin, and only one that runs can be cancelled.
	go func() {
		for left := 1; left > 0; time.Sleep(pause) {
			e.mu.Lock()
			for _, h := range e.open {
				_ = syscall.CancelIoEx(h, nil)
			}
			left = len(e.open)
			e.mu.Unlock()
		}
	}()
}

// leave closes a folder nobody reads any more.
func (e *changes) leave(h syscall.Handle) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.open = slices.DeleteFunc(e.open, func(o syscall.Handle) bool { return o == h })
	_ = syscall.CloseHandle(h)
}

func (e *changes) read(h syscall.Handle, dir string, began chan struct{}) {
	defer e.leave(h)
	b := make([]uint32, 16<<10) // 64 KB, the most a network drive takes; aligned
	if trusted(dir) {
		b = make([]uint32, 64<<10)
	}
	close(began)
	for {
		var n uint32
		err := syscall.ReadDirectoryChanges(h, (*byte)(unsafe.Pointer(&b[0])), uint32(len(b)*4), true, heardBits, &n, nil, 0)
		var ss []sound
		switch {
		case err != nil:
			// Deleted, most often.
			ss = []sound{{path: dir, kind: gone, is: aFolder}}
		case n == 0:
			ss = []sound{{}} // more than the buffer holds
		default:
			ss = parse(unsafe.Slice((*byte)(unsafe.Pointer(&b[0])), n), dir)
		}
		select {
		case e.out <- ss:
		case <-e.done:
			return
		}
		if err != nil {
			return
		}
		time.Sleep(pause)
	}
}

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
