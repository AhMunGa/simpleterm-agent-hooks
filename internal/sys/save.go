package sys

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// What Save and Target refuse at a path (README.md, "Admin commands").
var (
	ErrSymlink  = errors.New("a symbolic link")
	ErrDangling = errors.New("a symbolic link to nothing")
	ErrNotFile  = errors.New("not a plain file")
	ErrNotOwn   = errors.New("another user's file")
)

// SaveOpts says how Save treats what is at its path.
type SaveOpts struct {
	// Mode is a new file's permission bits, and every file's without Keep (Windows: none; the
	// folder's access list applies, as to every file the program makes).
	Mode os.FileMode
	// Keep: a file that is there keeps its permission bits.
	Keep bool
	// Follow: a symbolic link at the path is followed, so the file it names is replaced and the
	// link stays (a settings file kept with the user's dotfiles). Without it a link is refused.
	Follow bool
}

// Target is the file that a write of path changes and what is there now (nil: nothing). A
// symbolic link counts only with follow, and only when it names a plain file of this user's:
// the write lands there, beside it. Anything else that is not a plain file of this user's is
// refused: a folder, a device, a link to nothing, another user's file.
func Target(path string, follow bool) (string, os.FileInfo, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		if !follow {
			return "", nil, ErrSymlink
		}
		t, err := filepath.EvalSymlinks(path)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, ErrDangling
		}
		if err != nil {
			return "", nil, err
		}
		if st, err = os.Lstat(t); err != nil {
			return "", nil, err
		}
		path = t
	}
	if !st.Mode().IsRegular() {
		return "", nil, ErrNotFile
	}
	if !ownFile(st) {
		return "", nil, ErrNotOwn
	}
	return path, st, nil
}

// Save writes data to path in one step and gives the file it wrote: a new file in the same
// folder as the one it replaces, synced, given its mode and renamed over it, so that a reader
// finds the bytes before or these, never a part. The rename replaces a file that is there: on
// Windows it is MoveFileEx with MOVEFILE_REPLACE_EXISTING (Go's os.Rename), tried again for a
// moment while another process has the file open (Rename). On Windows no mode is set: the new
// file takes the access list of its folder, the user's profile, as everything under
// ~/.simpleterm does (no icacls or other program is run).
func Save(path string, data []byte, o SaveOpts) (string, error) {
	target, st, err := Target(path, o.Follow)
	if err != nil {
		return "", err
	}
	mode := o.Mode
	if st != nil && o.Keep {
		mode = st.Mode().Perm()
	}
	return target, replaceBytes(target, data, mode, true)
}

// Remove deletes a file, tried again for a moment while another process has it open (Windows).
func Remove(path string) error { return retry(func() error { return os.Remove(path) }) }

// ErrBusy: another process holds the lock for longer than the caller waits.
var ErrBusy = errors.New("held by another process")

// lockStale is the age at which a lock counts for nothing: its holder ended without removing it
// or holds it far longer than any writer does (a write takes milliseconds).
const lockStale = 10 * time.Second

// Lock takes lock file path for the writers of one file, waiting up to wait for another holder:
// each of them reads the file, changes it and renames the new one over it while holding the
// lock, so that no change is lost between another's read and rename. A lock whose holder (the
// pid it holds) has ended, or that is older than lockStale, is taken over. A caller that gets
// ErrBusy does not have the lock: it leaves its change out rather than write over another's.
// unlock is never nil.
func Lock(path string, wait time.Duration) (unlock func(), err error) {
	none := func() {}
	// The pid, and a word of this lock's own: unlock removes no other.
	me := strconv.Itoa(os.Getpid()) + " " + strconv.FormatUint(rand.Uint64(), 36) + "\n"
	end := time.Now().Add(wait)
	for takeovers := 0; ; {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.WriteString(me)
			if err = errors.Join(err, f.Close()); err != nil {
				_ = os.Remove(path)
				return none, err
			}
			return func() {
				// A holder that stood still for longer than lockStale (a laptop asleep) may have
				// lost it to another, whose lock stays.
				if s, err := Head(path, 64); s == me || err != nil && !errors.Is(err, os.ErrNotExist) {
					_ = Remove(path)
				}
			}, nil
		}
		held := errors.Is(err, os.ErrExist)
		// (Windows: a lock just removed that a reader still has open refuses a new one for a moment.)
		if !held && (!Windows || !errors.Is(err, os.ErrPermission)) {
			return none, err
		}
		if held && takeovers < 3 && lockGone(path) {
			takeovers++
			removeGone(path, lockGone)
			continue
		}
		if !time.Now().Before(end) {
			if held {
				err = ErrBusy
			}
			return none, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Take is Claim where a file that is there counts for nothing once old says so: that one is
// removed first (removeGone), so that of several callers that find it old at once, one gets it.
// A caller that cannot find out within a fifth of a second gets it too (a full disk, a folder shut
// to the user, a removeGone that ended or stands still halfway): what is claimed so is done twice
// rather than never.
func Take(path, text string, old func(path string) bool) bool {
	for range 100 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(text)
			_ = f.Close()
			return true
		}
		if errors.Is(err, os.ErrExist) {
			if !old(path) {
				return false
			}
			if removeGone(path, old) {
				continue
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}

// removeGone removes a file that counts for nothing (gone), under a second lock (path.break): of
// two processes that found it gone, one removes it, and finds it gone again first, so that the
// file the other has made since is kept. It tells whether this one had the second lock. A
// breaker left by a process that ended counts for nothing after lockStale.
func removeGone(path string, gone func(path string) bool) bool {
	b := path + ".break"
	f, err := os.OpenFile(b, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if st, err := os.Lstat(b); err == nil && time.Since(st.ModTime()) > lockStale {
			_ = Remove(b)
		}
		return false
	}
	_ = f.Close()
	// (One that is not there any more may be made by another process at once: never removed.)
	if _, err := os.Lstat(path); err == nil && gone(path) {
		_ = Remove(path)
	}
	_ = Remove(b)
	return true
}

// lockGone tells whether a lock file holds no lock: its holder ended, or it is stale. A lock
// just made has no pid yet and counts.
func lockGone(path string) bool {
	st, err := os.Lstat(path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	if age := time.Since(st.ModTime()); age > lockStale || age < -time.Minute {
		return true
	}
	s, _ := Head(path, 64)
	s, _, _ = strings.Cut(strings.TrimSpace(s), " ")
	pid, ok := Uint(s)
	return ok && !Alive(int(pid))
}
