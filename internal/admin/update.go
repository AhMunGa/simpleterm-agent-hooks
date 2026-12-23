package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
)

// The program's place on the host (SimpleTerm if/hook-binary#install):
// ~/.simpleterm/bin/simpleterm-hook-<version>, and simpleterm-hook, what the hooks call: a
// relative link to it, on Windows a copy. The file in use is never written, so a hook that
// waits for an answer keeps running, and the registered commands never change.

const (
	releases = "https://github.com/AhMunGa/simpleterm-agent-hooks/releases"
	prefix   = "simpleterm-hook-"
	maxBin   = 64 << 20
)

var (
	ext       = map[bool]string{true: ".exe"}[sys.Windows]
	pointer   = "simpleterm-hook" + ext
	previous  = "simpleterm-hook.prev" + ext
	reVersion = regexp.MustCompile("^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$")
	reSum     = regexp.MustCompile("^([0-9a-f]{64}) [ *](.+)$")
)

func platform() string   { return runtime.GOOS + "-" + runtime.GOARCH }
func installDir() string { return filepath.Join(sys.Home(), ".simpleterm", "bin") }

func versioned(v string) string { return prefix + v + ext }

// says is the version a program names itself.
func says(file string) string {
	v, _ := saysIn(file, 10*time.Second)
	return v
}

func saysIn(file string, limit time.Duration) (string, error) {
	out, err := sys.Output(limit, file, "version")
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(strings.TrimSpace(out), "simpleterm-hook ")
	if !ok || !reVersion.MatchString(v) {
		return "", errors.New("it does not say its version")
	}
	return v, nil
}

// scanned is how long an installation on Windows waits for a file it has just written, which a
// virus scanner reads first: meanwhile its first start is held or refused, and so is a rename.
const scanned = 30 * time.Second

// patient does fn again on Windows until it worked or scanned is over.
func patient(fn func() error) error {
	err := fn()
	for end := time.Now().Add(scanned); sys.Windows && err != nil && !errors.Is(err, os.ErrNotExist) && time.Now().Before(end); {
		time.Sleep(250 * time.Millisecond)
		err = fn()
	}
	return err
}

// runs tells why a program just written does not run as version v, nil when it does. A variable:
// a test puts a program there that does not answer.
var runs = func(file, v string) error {
	limit := 10 * time.Second
	if sys.Windows {
		limit = scanned
	}
	return patient(func() error {
		got, err := saysIn(file, limit)
		if err == nil && got != v {
			err = errors.New("it says " + got)
		}
		return err
	})
}

// current is the version the hooks run, "" without one, and the pointer's target.
func current(dir string) (v, target string) {
	p := filepath.Join(dir, pointer)
	if !sys.IsFile(p) {
		return "", ""
	}
	if t, err := os.Readlink(p); err == nil {
		target = filepath.Base(t)
	}
	return says(p), target
}

// newer compares two versions; a pre-release comes before its release.
func newer(a, b string) bool {
	split := func(v string) (n [3]int, pre string) {
		v, pre, _ = strings.Cut(v, "-")
		for k, p := range strings.SplitN(v, ".", 3) {
			n[k], _ = strconv.Atoi(p)
		}
		return n, pre
	}
	x, px := split(a)
	y, py := split(b)
	for k := range x {
		if x[k] != y[k] {
			return x[k] > y[k]
		}
	}
	return px != py && (px == "" || (py != "" && px > py))
}

// installed are the versions that have a file, the newest first.
func installed(dir string) (out []string) {
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		v, ok := strings.CutPrefix(strings.TrimSuffix(e.Name(), ext), prefix)
		if ok && reVersion.MatchString(v) && strings.HasSuffix(e.Name(), ext) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return newer(out[i], out[j]) })
	return out
}

// point makes the command run the file name (in dir). Until the last step the command runs
// what it ran. A program there that has no versioned file is kept as simpleterm-hook.prev.
func point(dir, name string) error {
	p := filepath.Join(dir, pointer)
	tmp := filepath.Join(dir, "."+pointer+"."+strconv.Itoa(os.Getpid()))
	defer os.Remove(tmp)
	_ = os.Remove(tmp)
	var err error
	if sys.Windows {
		err = copyFile(filepath.Join(dir, name), tmp)
	} else {
		err = os.Symlink(name, tmp)
	}
	if err != nil {
		return err
	}
	st, err := os.Lstat(p)
	there := err == nil
	if there && st.Mode().IsRegular() && (!sys.Windows || !sys.IsFile(filepath.Join(dir, versioned(says(p))))) {
		if err := keep(dir, p); err != nil {
			return err
		}
	}
	if !sys.Windows {
		return os.Rename(tmp, p)
	}
	old := filepath.Join(dir, "simpleterm-hook.old-"+strconv.FormatInt(time.Now().UnixNano()/100, 10)+".exe")
	if there {
		// A program that runs can be moved, not replaced.
		if err := move(p, old); err != nil {
			return err
		}
	}
	if err := move(tmp, p); err != nil {
		if there {
			_ = sys.Rename(old, p)
		}
		return err
	}
	gone, _ := filepath.Glob(filepath.Join(dir, "simpleterm-hook.old-*.exe"))
	for _, f := range gone {
		_ = os.Remove(f) // refused while something runs from it
	}
	return nil
}

// move renames a program (patient).
func move(from, to string) error { return patient(func() error { return os.Rename(from, to) }) }

// keep makes a copy of the program p as simpleterm-hook.prev.
func keep(dir, p string) error {
	f := filepath.Join(dir, previous)
	tmp := filepath.Join(dir, "."+previous+"."+strconv.Itoa(os.Getpid())+ext)
	defer os.Remove(tmp)
	if err := copyFile(p, tmp); err != nil {
		return err
	}
	return move(tmp, f)
}

func copyFile(from, to string) error {
	r, err := os.Open(from)
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return errors.Join(err, w.Close())
}

// put installs the program in file (in dir, checked by the caller) as version v and lets the
// hooks run it once it answers, also through the command; else the old one stays.
func put(dir, file, v string) error {
	if err := runs(file, v); err != nil {
		return fmt.Errorf("the program does not run here: %w", err)
	}
	was, target := current(dir)
	if err := move(file, filepath.Join(dir, versioned(v))); err != nil {
		return err
	}
	if err := point(dir, versioned(v)); err != nil {
		return err
	}
	if why := runs(filepath.Join(dir, pointer), v); why != nil {
		switch prev := filepath.Join(dir, previous); {
		case target != "":
			_ = point(dir, target)
		case was != "" && sys.IsFile(filepath.Join(dir, versioned(was))):
			_ = point(dir, versioned(was))
		case was != "" && sys.IsFile(prev):
			// On Windows a copy goes back through point; elsewhere the file itself.
			if f := filepath.Join(dir, versioned(was)); sys.Rename(prev, f) == nil {
				_ = point(dir, versioned(was))
			}
		}
		return fmt.Errorf("the new program does not answer (%w); the old one stays", why)
	}
	// The one in use and the one before it stay.
	for _, o := range installed(dir) {
		if o != v && o != was {
			_ = os.Remove(filepath.Join(dir, versioned(o)))
		}
	}
	return nil
}

// Install puts this very program in its place.
func Install() error {
	dir := installDir()
	if err := sys.MkPrivate(filepath.Dir(dir), dir); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if was, _ := current(dir); was != "" && newer(was, version.Version) {
		return errors.New("version " + was + " is installed, which is newer")
	}
	up := filepath.Join(dir, "."+versioned(version.Version)+".up"+ext)
	defer os.Remove(up)
	if err := patient(func() error { return copyFile(self, up) }); err != nil {
		return err
	}
	if err := put(dir, up, version.Version); err != nil {
		return err
	}
	fmt.Println("installed " + version.Version + " in " + dir)
	return nil
}

// Rollback lets the hooks run the version before the one in use.
func Rollback() error {
	dir := installDir()
	was, _ := current(dir)
	for _, v := range installed(dir) {
		if v == was || says(filepath.Join(dir, versioned(v))) != v {
			continue
		}
		if err := point(dir, versioned(v)); err != nil {
			return err
		}
		fmt.Println("now " + v + " (was " + was + ")")
		return nil
	}
	if f := filepath.Join(dir, previous); sys.IsFile(f) {
		if v := says(f); v != "" {
			if err := sys.Rename(f, filepath.Join(dir, versioned(v))); err != nil {
				return err
			}
			if err := point(dir, versioned(v)); err != nil {
				return err
			}
			fmt.Println("now " + v + " (was " + was + ")")
			return nil
		}
	}
	return errors.New("there is no earlier version here")
}

func get(ctx context.Context, c *http.Client, url string, w io.Writer, limit int64) error {
	q, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	q.Header.Set("User-Agent", "simpleterm-hook")
	r, err := c.Do(q)
	if err != nil {
		return errors.New("no connection to the release page")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return errors.New("the release page answered HTTP " + strconv.Itoa(r.StatusCode))
	}
	n, err := io.Copy(w, io.LimitReader(r.Body, limit+1))
	if err == nil && n > limit {
		err = errors.New("the file is too large")
	}
	return err
}

func releasePage() string {
	if u := sys.TestEnv("RELEASES"); u != "" {
		return u
	}
	return releases
}

// latest is the version of the newest release: where /releases/latest leads.
func latest(ctx context.Context) (string, error) {
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	q, err := http.NewRequestWithContext(ctx, "HEAD", releasePage()+"/latest", nil)
	if err != nil {
		return "", err
	}
	q.Header.Set("User-Agent", "simpleterm-hook")
	r, err := c.Do(q)
	if err != nil {
		return "", errors.New("no connection to the release page")
	}
	r.Body.Close()
	_, tag, ok := strings.Cut(r.Header.Get("Location"), "/releases/tag/v")
	if !ok || !reVersion.MatchString(tag) {
		return "", errors.New("no release found")
	}
	return tag, nil
}

// Update installs the newest release when it is newer. A file runs only after its SHA-256
// matched the release's SHA256SUMS. checkOnly only tells.
func Update(checkOnly bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	v, err := latest(ctx)
	if err != nil {
		return err
	}
	dir := installDir()
	was, _ := current(dir)
	if was != "" && !newer(v, was) {
		fmt.Println(was + " is the newest version")
		return nil
	}
	if checkOnly {
		if was == "" {
			was = "none"
		}
		fmt.Println("version " + v + " is available (installed: " + was + ")")
		return nil
	}
	c := &http.Client{CheckRedirect: func(q *http.Request, via []*http.Request) error {
		if len(via) > 5 || (q.URL.Scheme != "https" && sys.TestEnv("RELEASES") == "") {
			return errors.New("refused redirect")
		}
		return nil
	}}
	base, name := releasePage()+"/download/v"+v+"/", prefix+platform()+ext
	var sums strings.Builder
	if err := get(ctx, c, base+"SHA256SUMS", &sums, 65536); err != nil {
		return err
	}
	want := ""
	sys.Lines(sums.String(), func(l string) {
		if m := reSum.FindStringSubmatch(strings.TrimSuffix(l, "\r")); m != nil && m[2] == name {
			want = m[1]
		}
	})
	if want == "" {
		return errors.New("the release has no program for " + platform())
	}
	if err := sys.MkPrivate(filepath.Dir(dir), dir); err != nil {
		return err
	}
	up := filepath.Join(dir, "."+versioned(v)+"."+strconv.Itoa(os.Getpid())+".up"+ext)
	defer os.Remove(up)
	f, err := os.OpenFile(up, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	h := sha256.New()
	err = get(ctx, c, base+name, io.MultiWriter(f, h), maxBin)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return errors.New("the file's SHA-256 does not match the release: not installed")
	}
	if err := put(dir, up, v); err != nil {
		return err
	}
	fmt.Println("now " + v)
	// What the new program has for the agents is its own to put there.
	if out, err := sys.Output(3*time.Minute, filepath.Join(dir, pointer), "setup", "--if-on"); err != nil {
		fmt.Print(out)
	}
	return nil
}
