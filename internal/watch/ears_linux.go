package watch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	inExclUnlink = 0x04000000

	heardBits = syscall.IN_ATTRIB | syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MODIFY |
		syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF |
		syscall.IN_ONLYDIR | syscall.IN_DONT_FOLLOW | inExclUnlink

	// maxFolders is the most folders this program listens to, all its runs of one user together: the
	// kernel holds about 1 KB for each.
	maxFolders = 20_000
)

// inotify is one instance, with a watch for each folder. Its watches are taken from the user's
// own limit, which their editors need too.
type inotify struct {
	fd   int
	f    *os.File
	age  age
	out  chan []sound
	done chan struct{}

	granted int // how many folders it may listen to before it asks for more
	refused int // how many it had when it got no more

	mu   sync.Mutex
	dirs map[int32]string
	ids  map[string]int32
}

// use is what a user has of inotify.
type use struct {
	others    []run // other runs of this program
	all       int   // folders all programs listen to
	instances int
}

// run is another run of this program.
type run struct {
	age     age
	folders int
	begins  bool // not long ago: it may still be on its way through its folders
}

// limits are what a user may have: folders and instances. Tests set them.
var limits = func() (int, int) {
	read := func(name string, or int) int {
		b, err := os.ReadFile("/proc/sys/fs/inotify/" + name)
		n, err2 := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || err2 != nil {
			return or
		}
		return n
	}
	return read("max_user_watches", 8192), read("max_user_instances", 128)
}

// allowed is how many folders all runs of this program may listen to together.
func allowed(folders int) int { return min(folders/4, maxFolders) }

const (
	// few folders may each run listen to outside of the share: a git folder, a small work tree.
	few = 64
	// many is how many it asks for at once at most, after ever more of them.
	many = 1000
)

func batch(held int) int { return min(max(held, few), many) }

// room is how many folders a run that holds some may listen to more: what the others of its kind leave
// of their share (one for each Git screen of each device), and half of what is free at most. Runs that
// begin together count one another before each batch and leave room for the others' next one, so that
// together they never hold more than the share.
func (u use) room(held int) int {
	folders, instances := limits()
	if u.instances > instances/2 {
		return 0
	}
	share := allowed(folders) - held
	for _, r := range u.others {
		share -= r.folders
		if r.begins {
			share -= batch(r.folders)
		}
	}
	return max(0, min(max(share, few-held), (folders-u.all)/2))
}

// age orders processes by when they began, in hundredths of a second.
type age struct{ ticks, pid int }

// begins is how long a run counts as one that may still be on its way.
const begins = 1000

func ageOf(pid int) age {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	// The name, in brackets, may hold anything. The 22nd field is the 20th after it.
	_, after, _ := strings.Cut(string(b[max(0, bytes.LastIndexByte(b, ')')):]), ") ")
	if f := strings.Fields(after); len(f) > 19 {
		ticks, _ := strconv.Atoi(f[19])
		return age{ticks, pid}
	}
	return age{0, pid}
}

func (a age) before(b age) bool { return a.ticks < b.ticks || a.ticks == b.ticks && a.pid < b.pid }

// inUse reads what the user's processes have open. The kernel tells of its counts nowhere else.
func inUse() use {
	var u use
	self := os.Getpid()
	b, _ := os.ReadFile("/proc/uptime")
	up, _, _ := strings.Cut(string(b), " ")
	seconds, _ := strconv.ParseFloat(up, 64)
	now := int(seconds * 100)
	ps, _ := os.ReadDir("/proc")
	for _, p := range ps {
		pid, err := strconv.Atoi(p.Name())
		if err != nil {
			continue
		}
		dir := "/proc/" + p.Name()
		// Another user's cannot be read, and counts for that user.
		fds, err := os.ReadDir(dir + "/fd")
		if err != nil {
			continue
		}
		folders := 0
		for _, f := range fds {
			if l, err := os.Readlink(dir + "/fd/" + f.Name()); err != nil || !strings.HasSuffix(l, "inotify") {
				continue
			}
			u.instances++
			b, _ := os.ReadFile(dir + "/fdinfo/" + f.Name())
			folders += strings.Count("\n"+string(b), "\ninotify ")
		}
		u.all += folders
		if folders > 0 && pid != self {
			if name, _ := os.ReadFile(dir + "/comm"); strings.TrimSpace(string(name)) == ownName {
				a := ageOf(pid)
				u.others = append(u.others, run{a, folders, now-a.ticks < begins})
			}
		}
	}
	return u
}

// ownName is this program's in the process table, which keeps 15 characters. Tests set it.
var ownName = "simpleterm-hook"

func newEars() (ears, error) {
	room := min(few, inUse().room(0))
	if room == 0 {
		return nil, errLimit
	}
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
			return nil, errLimit
		}
		return nil, errSystem
	}
	e := &inotify{fd: fd, f: os.NewFile(uintptr(fd), "inotify"), granted: room, age: ageOf(os.Getpid()), out: make(chan []sound),
		done: make(chan struct{}), dirs: map[int32]string{}, ids: map[string]int32{}}
	go e.read()
	return e, nil
}

func (e *inotify) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.dirs)
}

func (e *inotify) deep() bool            { return false }
func (e *inotify) heard() <-chan []sound { return e.out }

// yield is how long a run that finds no room waits for each that began after it: that one gives way
// first, and leaves its room to the others.
const yield = 100 * time.Millisecond

// grant asks for a batch of folders more, before they are taken.
func (e *inotify) grant(held int) error {
	for began := time.Now(); ; time.Sleep(pause) {
		u := inUse()
		if want := batch(held); u.room(held) >= want {
			e.granted = held + want
			return nil
		}
		younger := 0
		for _, r := range u.others {
			if e.age.before(r.age) {
				younger++
			}
		}
		if time.Since(began) >= time.Duration(younger)*yield {
			return errLimit
		}
	}
}

func (e *inotify) roomier() bool {
	held := e.count()
	return inUse().room(held) >= e.refused-held+batch(e.refused)
}

func (e *inotify) add(dir string) error {
	e.mu.Lock()
	_, has := e.ids[dir]
	held := len(e.dirs)
	e.mu.Unlock()
	if has {
		return nil
	}
	if held >= e.granted {
		if err := e.grant(held); err != nil {
			e.refused = held
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	wd, err := syscall.InotifyAddWatch(e.fd, dir, heardBits)
	if errors.Is(err, syscall.ENOSPC) {
		e.refused = held
		return errLimit
	}
	if err != nil {
		return err
	}
	id := int32(wd)
	// The same folder by another name, when it was moved and not heard of yet.
	if old, has := e.dirs[id]; has {
		delete(e.ids, old)
	}
	e.dirs[id], e.ids[dir] = dir, id
	return nil
}

func (e *inotify) drop(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for d, id := range e.ids {
		if _, in := under(d, dir); in {
			_, _ = syscall.InotifyRmWatch(e.fd, uint32(id))
			delete(e.ids, d)
			delete(e.dirs, id)
		}
	}
	// What it let go of is another's.
	if held := len(e.dirs); held+many < e.granted {
		e.granted = max(held, few)
	}
}

func (e *inotify) close() {
	close(e.done)
	_ = e.f.Close()
}

func (e *inotify) read() {
	b := make([]byte, 64<<10)
	for {
		n, err := e.f.Read(b)
		if err != nil || n <= 0 {
			return
		}
		if ss := e.parse(b[:n]); len(ss) > 0 {
			select {
			case e.out <- ss:
			case <-e.done:
				return
			}
		}
		time.Sleep(pause)
	}
}

func (e *inotify) parse(b []byte) []sound {
	e.mu.Lock()
	defer e.mu.Unlock()
	var ss []sound
	for len(b) >= syscall.SizeofInotifyEvent {
		id := int32(binary.NativeEndian.Uint32(b))
		mask := binary.NativeEndian.Uint32(b[4:])
		end := syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(b[12:]))
		if end > len(b) {
			break
		}
		name := strings.TrimRight(string(b[syscall.SizeofInotifyEvent:end]), "\x00")
		b = b[end:]
		if mask&syscall.IN_Q_OVERFLOW != 0 {
			ss = append(ss, sound{})
			continue
		}
		dir, has := e.dirs[id]
		if !has {
			continue
		}
		s := sound{path: dir, is: aFile}
		if mask&syscall.IN_ISDIR != 0 {
			s.is = aFolder
		}
		switch {
		case mask&syscall.IN_IGNORED != 0:
			delete(e.dirs, id)
			if e.ids[dir] == id {
				delete(e.ids, dir)
			}
			continue
		case mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF|syscall.IN_UNMOUNT) != 0:
			s.kind, s.is = gone, aFolder
		case mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0:
			s.kind = made
		case mask&(syscall.IN_DELETE|syscall.IN_MOVED_FROM) != 0:
			s.kind = gone
		}
		if name != "" {
			s.path = dir + "/" + name
		}
		ss = append(ss, s)
	}
	return ss
}

// localFiles are the file systems whose every change goes through this kernel. On another one
// (NFS, SMB, FUSE and sshfs, 9p as WSL's /mnt has, a container's shared folder) a change from the
// other side is never told, so what is not known counts as such.
var localFiles = map[uint32]bool{
	0xEF53:     true, // ext2, ext3, ext4
	0x58465342: true, // XFS
	0x9123683E: true, // Btrfs
	0x2FC12FC1: true, // ZFS
	0xF2F52010: true, // F2FS
	0xCA451A4E: true, // bcachefs
	0x01021994: true, // tmpfs
	0x858458F6: true, // ramfs
	0x794C7630: true, // overlayfs
	0x52654973: true, // ReiserFS
	0x3153464A: true, // JFS
	0x3434:     true, // NILFS2
	0xF15F:     true, // eCryptfs
	0x4D44:     true, // FAT
	0x2011BAB0: true, // exFAT
	0x7366746E: true, // NTFS (ntfs3)
}

// trusted tells whether every change in dir is told.
func trusted(dir string) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(dir, &st) == nil && localFiles[uint32(st.Type)]
}

// foreign tells whether dir is on another file system than top, one whose changes are not told.
func foreign(dir, top string) bool {
	var a, b syscall.Stat_t
	return syscall.Lstat(dir, &a) == nil && syscall.Lstat(top, &b) == nil && a.Dev != b.Dev && !trusted(dir)
}

func samePath(a, b string) bool { return a == b }

func composed(path string) string { return path }
