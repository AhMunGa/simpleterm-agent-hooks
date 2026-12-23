package watch

import (
	"os"
	"time"
)

// ears are how a system tells of changes in folders: inotify, FSEvents, ReadDirectoryChangesW.
type ears interface {
	// deep tells whether one folder is heard with all below it. If not, each is added.
	deep() bool
	// add listens to a folder. errLimit: the system gives no more; any other error: it is not
	// there, or cannot be read.
	add(dir string) error
	// drop lets go of a folder and of all below it that were added.
	drop(dir string)
	// crowded tells whether this run has to step back, as all runs of this program together hold more
	// than they may.
	crowded() bool
	// heard gives what changed, in the order it came.
	heard() <-chan []sound
	close()
}

// kind is what happened to a file or a folder.
type kind uint8

const (
	altered kind = iota // its content or mode
	made                // it is new there, or was moved there
	gone                // it was deleted, or moved away
)

// is tells whether a path is a folder.
type is uint8

const (
	unknown is = iota // the system did not say
	aFile
	aFolder
)

// pause is how long sounds gather in the system before they are read again: a storm of them then
// wakes the program 40 times a second and not for each. inotify drops those that say the same
// twice in a row.
const pause = 25 * time.Millisecond

// sound is one change. Without a path some were lost: anything may have changed.
type sound struct {
	path string
	kind kind
	is   is
	lost bool // some of those in this folder were
}

// folder tells whether the sound is of a folder, and looks where the system did not say.
func (s *sound) folder() bool {
	if s.is == unknown {
		s.is = aFile
		if s.kind != gone {
			if st, err := os.Lstat(s.path); err == nil && st.IsDir() {
				s.is = aFolder
			}
		}
	}
	return s.is == aFolder
}
