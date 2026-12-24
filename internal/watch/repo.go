package watch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// repo is a work tree and its repository: the one the app shows, or a submodule in it. Paths in it
// are relative to top, with slashes; a folder's ends in one, and top itself is "".
type repo struct {
	git    string
	top    string
	gitDir string // the work tree's own
	common string // the repository's: another folder for a linked worktree

	// known is what git answered: whether a path is ignored.
	known   answer
	answers int // how many were kept there since it was empty
	// kept are the files git tracks although a rule ignores them (true), and the folders they are
	// in (false).
	kept map[string]bool
	// inner are the folders with a repository of their own that were met.
	inner map[string]nest
	// raw: git takes the names here as the disk has them. nil: not asked yet (composed).
	raw *bool
}

// nest is what a folder with a repository of its own is to the one around it. That one's index says
// it, and not .gitmodules.
type nest uint8

const (
	entry  nest = iota // one entry, whatever is in it
	opened             // a submodule: its files count, and it is listened to as a repository
	plain              // a folder like any other: files in it are tracked, or it cannot be opened
)

// answer is what git said of a path, with what it said of those below when it is a folder.
type answer struct {
	below   map[string]*answer // by name, a folder's with its slash
	said    bool
	ignored bool
}

// at finds a path; grow: there will be an answer.
func (a *answer) at(path string, grow bool) *answer {
	for path != "" && a != nil {
		n := strings.IndexByte(path, '/') + 1
		if n == 0 {
			n = len(path)
		}
		next := a.below[path[:n]]
		if next == nil && grow {
			if a.below == nil {
				a.below = map[string]*answer{}
			}
			next = &answer{}
			a.below[strings.Clone(path[:n])] = next
		}
		a, path = next, path[n:]
	}
	return a
}

// said is git's answer about path. known: it was asked.
func (r *repo) said(path string) (ignored, known bool) {
	a := r.known.at(path, false)
	return a != nil && a.ignored, a != nil && a.said
}

func (r *repo) keep(path string, ignored bool) {
	a := r.known.at(path, true)
	if !a.said {
		r.answers++
	}
	a.said, a.ignored = true, ignored
}

// forget drops what is known of a folder and of all in it: another one may lie there now, with
// other rules. true: a submodule that is listened to was among them.
func (r *repo) forget(dir string) (heard bool) {
	name := strings.LastIndexByte(dir[:len(dir)-1], '/') + 1
	if in := r.known.at(dir[:name], false); in != nil {
		delete(in.below, dir[name:])
	}
	for d, n := range r.inner {
		if strings.HasPrefix(d, dir) {
			delete(r.inner, d)
			heard = heard || n == opened
		}
	}
	return heard
}

// maxKnown bounds what is remembered of git's answers.
const maxKnown = 50_000

// settings are those the app reads a repository with: a stranger's may name programs to run. No
// file monitor, no hook, no repository that lies among the files of another.
var settings = []string{"-c", "core.fsmonitor=", "-c", "core.hooksPath=/dev/null", "-c", "log.showSignature=false",
	"-c", "safe.bareRepository=explicit"}

// What git cost so far.
var (
	gitTime atomic.Int64 // nanoseconds of the processor
	gitWait atomic.Int64 // nanoseconds until it was done
	gitRuns atomic.Int32 // for the tests that measure (cost_hooktest.go)
)

// effort measures work with git's part in processor time: on a busy server git stands in line for
// most of the time it takes, and a rest as many times as long would be one of many seconds.
type effort struct {
	began time.Time
	git   int64
}

func begun() effort { return effort{time.Now(), gitTime.Load() - gitWait.Load()} }

func (e effort) took() time.Duration {
	return max(0, time.Since(e.began)+time.Duration(gitTime.Load()-gitWait.Load()-e.git))
}

// ask runs git in dir and gives its output and its exit code; -1 when it did not end by itself.
func ask(ctx context.Context, git, dir string, input []byte, args ...string) ([]byte, int) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, git, append(append([]string{"-C", dir}, settings...), args...)...)
	// (A hook of git's has the repository it runs for in its environment.)
	c.Env = sys.EnvWithout(os.Environ(), []string{"LC_ALL", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
		"GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE", "GIT_PREFIX"}, "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	c.Stdin = bytes.NewReader(input)
	c.WaitDelay = time.Second
	sys.Hidden(c)
	began := time.Now()
	out, err := c.Output()
	took := time.Since(began)
	gitWait.Add(int64(took))
	if gitRuns.Add(1); c.ProcessState != nil && !sys.Windows {
		took = c.ProcessState.UserTime() + c.ProcessState.SystemTime()
	}
	// (On Windows git.exe is a small program that starts the real one, whose time nobody tells.)
	gitTime.Add(int64(took))
	var ended *exec.ExitError
	switch {
	case err == nil:
		return out, 0
	case errors.As(err, &ended) && ended.Exited():
		return out, ended.ExitCode()
	}
	return nil, -1
}

// openRepo finds the repository of the work tree whose top folder dir is.
func openRepo(ctx context.Context, git, dir string) (*repo, error) {
	out, code := ask(ctx, git, dir, nil, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	l := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n"), "\n")
	if code != 0 || len(l) != 3 || l[0] == "" {
		return nil, errNoRepository
	}
	r := &repo{git: git, top: filepath.FromSlash(l[0]), gitDir: real(filepath.FromSlash(l[1])), common: filepath.FromSlash(l[2])}
	if !filepath.IsAbs(r.common) {
		r.common = filepath.Join(dir, r.common)
	}
	r.common = real(r.common)
	a, err1 := os.Stat(dir)
	b, err2 := os.Stat(r.top)
	if err1 != nil || err2 != nil || !os.SameFile(a, b) {
		return nil, errNoRepository
	}
	if _, in := under(r.top, r.gitDir); in {
		return nil, errNoRepository
	}
	return r, r.learn(ctx)
}

// rawNames tells whether git takes the names here as the disk has them (composed).
func (r *repo) rawNames(ctx context.Context) bool {
	if r.raw == nil {
		out, _ := ask(ctx, r.git, r.top, nil, "config", "--bool", "--get", "core.precomposeunicode")
		raw := strings.TrimSpace(string(out)) != "true"
		r.raw = &raw
	}
	return *r.raw
}

// real is a path without links; the path itself where that cannot be told.
func real(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

// learn forgets what git answered and reads the exceptions again.
func (r *repo) learn(ctx context.Context) error {
	r.known, r.answers, r.inner = answer{}, 0, map[string]nest{}
	kept, ok := r.exceptions(ctx)
	if !ok {
		return errNoRepository
	}
	r.kept = kept
	return nil
}

// exceptions are the values of kept.
func (r *repo) exceptions(ctx context.Context) (map[string]bool, bool) {
	out, code := ask(ctx, r.git, r.top, nil, "ls-files", "-z", "--cached", "--ignored", "--exclude-standard")
	if code != 0 {
		return nil, false
	}
	kept := map[string]bool{}
	for _, f := range words(out) {
		kept[f] = true
		// With f itself when it is a folder: a repository that is tracked as one.
		for _, d := range above(f + "/x") {
			kept[d] = false
		}
	}
	return kept, true
}

// named are the folders .gitmodules names as submodules.
func (r *repo) named(ctx context.Context) []string {
	if st, err := os.Lstat(filepath.Join(r.top, ".gitmodules")); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	out, _ := ask(ctx, r.git, r.top, nil, "config", "-z", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	var dirs []string
	for _, e := range words(out) {
		_, p, ok := strings.Cut(e, "\n")
		if ok && p != "" && filepath.IsLocal(filepath.FromSlash(p)) && filepath.Clean(p) != "." {
			dirs = append(dirs, strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")+"/")
		}
	}
	return dirs
}

// isRepository tells whether dir has a repository of its own, as git sees that: with one that is
// not whole, what is in dir are files like any other.
func isRepository(dir string) bool {
	at := filepath.Join(dir, ".git")
	st, err := os.Stat(at)
	if err != nil {
		return false
	}
	if !st.IsDir() {
		if !st.Mode().IsRegular() || st.Size() > maxLine {
			return false
		}
		b, _ := os.ReadFile(at)
		to, ok := strings.CutPrefix(string(b), "gitdir: ")
		if !ok {
			return false
		}
		at = filepath.FromSlash(strings.TrimRight(to, "\r\n"))
		if !filepath.IsAbs(at) {
			at = filepath.Join(dir, at)
		}
	}
	has := func(name string) bool {
		_, err := os.Lstat(filepath.Join(at, name))
		return err == nil
	}
	return has("HEAD") && (has("commondir") || has("objects") && has("refs"))
}

// maxSpecs is how many folders git is asked about by name: with more it lists the whole index.
const maxSpecs = 100

// nests tells what folders with a repository of their own are to r. Without an answer they are
// folders like any other, and too much is told of them rather than too little.
func (r *repo) nests(ctx context.Context, dirs []string) map[string]nest {
	is := map[string]nest{}
	if len(dirs) == 0 {
		return is
	}
	args := []string{"--literal-pathspecs", "ls-files", "-z", "--stage", "--"}
	for _, d := range dirs {
		if len(dirs) <= maxSpecs {
			args = append(args, strings.TrimSuffix(d, "/"))
		}
	}
	out, code := ask(ctx, r.git, r.top, nil, args...)
	for _, d := range dirs {
		if is[d] = entry; code != 0 {
			is[d] = plain
		}
	}
	for _, e := range words(out) {
		about, path, _ := strings.Cut(e, "\t")
		if strings.HasPrefix(about, "160000 ") {
			if _, asked := is[path+"/"]; asked {
				is[path+"/"] = opened
			}
		}
		for _, d := range above(path) {
			if _, asked := is[d]; asked {
				is[d] = plain
			}
		}
	}
	return is
}

// learnIgnored asks git about paths it was not asked about. false: it did not answer.
func (r *repo) learnIgnored(ctx context.Context, paths []string) bool {
	if r.answers+len(paths) > maxKnown {
		r.known, r.answers = answer{}, 0
	}
	var in bytes.Buffer
	var asked []string
	for _, p := range paths {
		if _, known := r.said(p); known || p == "" {
			continue
		}
		asked = append(asked, p)
		if p[0] == ':' {
			// To git that begins a pattern with a meaning of its own.
			in.WriteString("./")
		}
		in.WriteString(p)
		in.WriteByte(0)
	}
	if len(asked) == 0 {
		return true
	}
	// Without the index, which git would go through for each path; kept has what it would say.
	out, code := ask(ctx, r.git, r.top, in.Bytes(), "check-ignore", "-z", "--stdin", "--no-index")
	if code != 0 && code != 1 {
		return false
	}
	for _, p := range asked {
		r.keep(p, false)
	}
	for _, p := range words(out) {
		r.keep(strings.TrimPrefix(p, "./"), true)
	}
	return true
}

// skips tells whether nothing in a folder is news to r, by what is known of it.
func (r *repo) skips(dir string) bool {
	if _, kept := r.kept[dir]; kept {
		return false
	}
	if n, nested := r.inner[dir]; nested && n != plain {
		return true
	}
	ignored, _ := r.said(dir)
	return ignored
}

type verdict uint8

const (
	no    verdict = iota // the app does not show it
	yes                  // it may
	askIt                // git has to say
)

// verdict tells whether a change of path matters.
func (r *repo) verdict(path string) verdict {
	if _, kept := r.kept[path]; kept {
		return yes
	}
	v := yes
	for _, d := range above(path) {
		if r.skips(d) {
			return no
		}
		if _, known := r.said(d); !known {
			v = askIt
		}
	}
	ignored, known := r.said(path)
	switch {
	case known && ignored:
		return no
	case !known || v == askIt:
		return askIt
	}
	return yes
}

// above are the folders path is in, the outermost first, without top.
func above(path string) []string {
	var dirs []string
	for i := 0; i < len(path)-1; i++ {
		if path[i] == '/' {
			dirs = append(dirs, path[:i+1])
		}
	}
	return dirs
}

func words(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

// under is path relative to dir, with slashes, when it is dir ("") or in it.
func under(path, dir string) (string, bool) {
	if len(path) < len(dir) || !samePath(path[:len(dir)], dir) {
		return "", false
	}
	rest := path[len(dir):]
	switch {
	case rest == "":
		return "", true
	case os.IsPathSeparator(rest[0]):
		return filepath.ToSlash(rest[1:]), true
	case os.IsPathSeparator(dir[len(dir)-1]):
		return filepath.ToSlash(rest), true
	}
	return "", false
}

// inGitDir tells whether the app shows something of the file at rel in a git folder. own: it is the
// work tree's own folder, not only the repository's.
func inGitDir(rel string, own bool) bool {
	first, rest, deeper := strings.Cut(rel, "/")
	base := rel[strings.LastIndexByte(rel, '/')+1:]
	if strings.HasSuffix(base, ".lock") {
		return false
	}
	switch first {
	case "", "objects", "lfs", "hooks", "modules", "branches", "description", "gc.pid", "gc.log",
		// They say again what refs do, or nothing the app shows.
		"FETCH_HEAD", "ORIG_HEAD", "COMMIT_EDITMSG":
		return false
	case "logs":
		// A stash that is not the last one is in no ref.
		return rest == "refs/stash"
	case "info":
		return rest == "exclude"
	case "rebase-merge", "rebase-apply", "sequencer":
		// That there is one is shown, not how far it is: HEAD and the index tell that.
		return own && !deeper
	case "refs", "packed-refs", "reftable", "config", "config.worktree", "shallow", "HEAD":
		return true
	case "worktrees":
		// Another worktree: that it is there, and its branch.
		_, file, in := strings.Cut(rest, "/")
		return !in && rest != "" || file == "HEAD" || file == "locked" || file == "gitdir"
	}
	if strings.HasPrefix(first, "fsmonitor--daemon") || strings.HasPrefix(first, ".watchman-cookie-") {
		return false
	}
	return own
}
