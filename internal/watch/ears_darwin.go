package watch

import (
	"os"
	"strings"
	"syscall"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fsevents"
)

// streams are FSEvents on a few folders, each with all below it.
type streams struct {
	out  chan []sound
	done chan struct{}
	open []*fsevents.Stream
}

func newEars() (ears, error) {
	return &streams{out: make(chan []sound), done: make(chan struct{})}, nil
}

func (e *streams) deep() bool            { return true }
func (e *streams) drop(string)           {}
func (e *streams) crowded() bool         { return false }
func (e *streams) heard() <-chan []sound { return e.out }

func (e *streams) add(dir string) error {
	s, err := fsevents.Open(dir, func(es []fsevents.Event) {
		var ss []sound
		for _, v := range es {
			if s, ok := soundOf(v.Path, v.Flags, dir); ok {
				ss = append(ss, s)
			}
		}
		if len(ss) > 0 {
			select {
			case e.out <- ss:
			case <-e.done:
			}
		}
	})
	if err != nil {
		return errSystem
	}
	e.open = append(e.open, s)
	return nil
}

func (e *streams) close() {
	close(e.done)
	for _, s := range e.open {
		s.Close()
	}
}

// soundOf reads one event. Its flags may say all that happened to the file in the last moments, so
// what it is now is looked up.
func soundOf(path string, flags uint32, root string) (sound, bool) {
	switch {
	case flags&fsevents.MustScan != 0:
		// Too much at once there.
		return sound{path: strings.TrimSuffix(path, "/"), is: aFolder, lost: true}, true
	case flags&fsevents.RootChanged != 0:
		return sound{path: root, kind: gone, is: aFolder}, true
	case flags&(fsevents.Created|fsevents.Removed|fsevents.InodeMeta|fsevents.Renamed|fsevents.Modified|fsevents.ChangeOwner) == 0:
		return sound{}, false // an extended attribute, or the Finder's
	}
	s := sound{path: strings.TrimSuffix(path, "/"), is: aFile}
	if flags&fsevents.IsFolder != 0 {
		s.is = aFolder
	}
	if flags&(fsevents.Created|fsevents.Removed|fsevents.Renamed) != 0 {
		s.kind = made
		if _, err := os.Lstat(s.path); err != nil {
			s.kind = gone
		}
	}
	return s, true
}

// mountLocal is statfs's MNT_LOCAL.
const mountLocal = 0x1000

// trusted tells whether every change in dir is told: FSEvents hears what this Mac writes, not what
// another machine writes to a disk they share.
func trusted(dir string) bool {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return false
	}
	var name []byte
	for _, c := range st.Fstypename {
		if c == 0 {
			break
		}
		name = append(name, byte(c))
	}
	return st.Flags&mountLocal != 0 && (string(name) == "apfs" || string(name) == "hfs")
}

// foreign: a folder is heard with all below it.
func foreign(string, string) bool { return false }

// samePath: a disk of a Mac takes both cases for one name, as a rule.
func samePath(a, b string) bool { return a == b || strings.EqualFold(a, b) }
