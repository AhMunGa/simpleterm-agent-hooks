package sys

import (
	"errors"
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
// pid it holds) has ended, or that is older than lockStale, is taken over. unlock is never nil.
func Lock(path string, wait time.Duration) (unlock func(), err error) {
	none := func() {}
	me := strconv.Itoa(os.Getpid()) + "\n"
	end := time.Now().Add(wait)
	for takeovers := 0; ; {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.WriteString(me)
			if err = errors.Join(err, f.Close()); err != nil {
				_ = os.Remove(path)
				return none, err
			}
			return func() { _ = Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return none, err
		}
		if takeovers < 3 && lockGone(path) {
			takeovers++
			breakLock(path)
			continue
		}
		if !time.Now().Before(end) {
			return none, ErrBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// breakLock removes a lock that holds no lock, under a second lock (path.break): of two
// processes that found it gone, one removes it, and finds it gone again first, so that a lock
// the other has taken since is kept. A breaker left by a process that ended counts for nothing
// after lockStale.
func breakLock(path string) {
	b := path + ".break"
	f, err := os.OpenFile(b, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if st, err := os.Lstat(b); err == nil && time.Since(st.ModTime()) > lockStale {
			_ = Remove(b)
		}
		return
	}
	_ = f.Close()
	// (A lock that is not there any more may be taken by another process at once: never removed.)
	if _, err := os.Lstat(path); err == nil && lockGone(path) {
		_ = Remove(path)
	}
	_ = Remove(b)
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
	s, _ := Head(path, 32)
	pid, ok := Uint(strings.TrimSpace(s))
	return ok && !Alive(int(pid))
}
