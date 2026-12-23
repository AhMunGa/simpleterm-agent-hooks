package watch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// area is what a folder that is listened to is of a repository.
type area uint8

const (
	tree   area = iota // the work tree
	own                // the work tree's own git folder
	shared             // the repository's, for a linked worktree
)

type place struct {
	dir  string
	area area
	r    *repo
}

// watcher listens to one work tree and says once that it changed. Then it waits for the app to
// look: however much goes on there, the app's device hears of it once for each of its looks.
type watcher struct {
	ctx  context.Context
	git  string
	root string
	tell *teller

	ears   ears
	repos  []*repo // the one the app shows, then its submodules
	places []place // the innermost first
	why    string  // what keeps it from hearing all of the work tree; "": nothing
	said   string  // the last ready line's hears and why

	armed       bool // the app looked since the last changed line
	first, last time.Time

	// What there is to say.
	sure  bool                       // something the app shows
	maybe map[*repo]map[string]doubt // git has to say whether it is ignored

	// What there is to do before the next line.
	fresh map[*repo][]string // folders that came to be
	regit bool               // folders in a git folder did
	index map[*repo]bool     // what git tracks changed
	check bool               // a folder that is listened to went away
	anew  bool               // the rules changed, or sounds were lost

	next time.Time // not learned anew before
	held time.Time // git is at work: looked at again then

	old    map[string]bool // paths the app was told of, and git was not at work since
	repeat bool            // one of them changed again
	pace   time.Duration   // how long that waits after the last line or look
	rang   time.Time       // when one last did
	told   time.Time       // the last line or look
	hinted bool            // the app knows that something was heard since
	quiet  time.Time       // nothing is asked of git before, after it was asked for nothing
}

// doubt is a path git has to be asked about.
type doubt struct {
	moved bool // it is new or gone, not only altered
	open  bool // the system did not say whether it is a folder
}

// share is how many times as long as its work took the program rests, where the app does not hear
// of it and so sets no pace: a tenth of one processor at most.
const share = 10

// maxAsks bounds the paths git is asked about before a line: with more of them the app looks.
const maxAsks = 5000

func begin(ctx context.Context, root string, t *teller) (*watcher, error) {
	w := &watcher{ctx: ctx, git: findGit(), root: root, tell: t, armed: true}
	if w.git == "" {
		return nil, errNoGit
	}
	if err := w.open(); err != nil {
		w.close()
		return nil, err
	}
	w.forget()
	w.announce()
	return w, nil
}

// findGit is the git the app runs as well: the one on PATH, on Windows also where its installers
// put it.
func findGit() string {
	if p, err := exec.LookPath("git"); err == nil && filepath.IsAbs(p) {
		return p
	}
	if sys.Windows {
		for _, d := range []string{
			os.Getenv("ProgramFiles") + `\Git\cmd`, os.Getenv("LOCALAPPDATA") + `\Programs\Git\cmd`,
			sys.Home() + `\scoop\shims`, os.Getenv("ProgramData") + `\scoop\shims`,
			os.Getenv("ProgramData") + `\chocolatey\bin`, os.Getenv("LOCALAPPDATA") + `\Microsoft\WinGet\Links`,
		} {
			if p := filepath.Join(d, "git.exe"); filepath.IsAbs(p) && sys.IsFile(p) {
				return p
			}
		}
	}
	return ""
}

// open listens to the work tree as it is now, instead of what was listened to before.
func (w *watcher) open() error {
	began := time.Now()
	w.close()
	r, err := openRepo(w.ctx, w.git, w.root)
	if err != nil {
		return err
	}
	w.repos = w.withSubmodules(r, 0)
	if w.ears, err = newEars(); err != nil {
		return err
	}
	w.places, w.why = nil, ""
	for _, r := range w.repos {
		w.places = append(w.places, place{r.top, tree, r}, place{r.gitDir, own, r})
		if r.common != r.gitDir {
			w.places = append(w.places, place{r.common, shared, r})
		}
	}
	slices.SortStableFunc(w.places, func(a, b place) int { return len(b.dir) - len(a.dir) })
	for _, p := range w.places {
		if !trusted(p.dir) {
			w.why = "files"
		}
	}
	if w.ears.deep() {
		err = w.openDeep()
	} else {
		err = w.openEach()
	}
	w.next = time.Now().Add(share * time.Since(began))
	return err
}

// withSubmodules is r and the submodules in it that are there. A submodule of theirs is no news to
// r beyond a few levels.
func (w *watcher) withSubmodules(r *repo, level int) []*repo {
	repos := []*repo{r}
	for _, d := range r.submodules(w.ctx) {
		dir := filepath.Join(r.top, filepath.FromSlash(d))
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		r.inner[d] = true
		if sub, err := openRepo(w.ctx, w.git, dir); err == nil && level < 4 {
			repos = append(repos, w.withSubmodules(sub, level+1)...)
		}
	}
	return repos
}

// openDeep listens to the outermost folders, with all below them.
func (w *watcher) openDeep() error {
	var heard []string
	for _, p := range slices.Backward(w.places) {
		in := func(d string) bool { _, ok := under(p.dir, d); return ok }
		if p.area == tree && w.why != "" || slices.ContainsFunc(heard, in) {
			continue
		}
		if err := w.ears.add(p.dir); err != nil {
			return err
		}
		heard = append(heard, p.dir)
	}
	return nil
}

// openEach listens to each folder: those of git first, there are few of them.
func (w *watcher) openEach() error {
	if err := w.hearGit(); err != nil {
		return err
	}
	for _, r := range w.repos {
		if _, err := w.walk(r, []string{""}); err != nil {
			return err
		}
	}
	if w.why == "" && w.ears.crowded() {
		w.leaveTrees("limit")
	}
	return nil
}

// hearGit listens to the folders in the git folders that hold what the app shows. One that is
// listened to already stays so.
func (w *watcher) hearGit() error {
	add := func(dir string) error {
		if err := w.ears.add(dir); errors.Is(err, errLimit) {
			return err
		}
		return nil
	}
	for _, p := range w.places {
		if p.area == tree {
			continue
		}
		dirs := []string{p.dir}
		for _, d := range []string{"info", "logs/refs", "reftable", "worktrees"} {
			dirs = append(dirs, filepath.Join(p.dir, filepath.FromSlash(d)))
		}
		trees, _ := subfolders(filepath.Join(p.dir, "worktrees"))
		for _, d := range trees {
			dirs = append(dirs, filepath.Join(p.dir, "worktrees", d))
		}
		for _, d := range dirs {
			if err := add(d); err != nil {
				return err
			}
		}
		for refs := []string{filepath.Join(p.dir, "refs")}; len(refs) > 0; {
			d := refs[0]
			refs = refs[1:]
			if err := add(d); err != nil {
				return err
			}
			in, _ := subfolders(d)
			for _, n := range in {
				refs = append(refs, filepath.Join(d, n))
			}
		}
	}
	return nil
}

// walk listens to folders of r and to all below them git looks into. news: there was one. Over
// the limit it lets go of the whole work tree: what is left of the user's limit is not ours.
func (w *watcher) walk(r *repo, dirs []string) (news bool, err error) {
	for len(dirs) > 0 && w.why == "" && w.ctx.Err() == nil {
		// Without an answer of git's, they are listened to.
		_ = r.learnIgnored(w.ctx, dirs)
		var below []string
		for _, d := range dirs {
			if r.skips(d) {
				continue
			}
			path := filepath.Join(r.top, filepath.FromSlash(d))
			if d != "" && foreign(path, r.top) {
				w.leaveTrees("files")
				return true, nil
			}
			// First, so that no folder is made between the two unheard.
			if err := w.ears.add(path); errors.Is(err, errLimit) {
				w.leaveTrees("limit")
				return true, nil
			} else if err != nil {
				continue
			}
			names, nested := subfolders(path)
			if nested && d != "" {
				r.inner[d] = true
				w.ears.drop(path)
				news = true
				continue
			}
			news = true
			for _, n := range names {
				below = append(below, d+n+"/")
			}
		}
		dirs = below
	}
	return news, nil
}

// leaveTrees lets go of the work trees and keeps the git folders.
func (w *watcher) leaveTrees(why string) {
	w.why = why
	for _, p := range w.places {
		if p.area == tree {
			w.ears.drop(p.dir)
		}
	}
	// Those that lay in a work tree went with it.
	_ = w.hearGit()
}

// subfolders are the names of the folders in dir, but for .git; repository: there is a .git.
func subfolders(dir string) (names []string, repository bool) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	es, _ := f.ReadDir(-1)
	for _, e := range es {
		switch {
		case e.Name() == ".git":
			repository = true
		case e.IsDir():
			names = append(names, e.Name())
		}
	}
	return names, repository
}

// atEnd is for the tests that measure.
var atEnd = func(*watcher) {}

func (w *watcher) close() {
	if w.ears != nil {
		w.ears.close()
		w.ears = nil
	}
}

// announce tells how far it hears, when that is not what was said last.
func (w *watcher) announce() {
	l := line{Type: "ready", Hears: "all", Why: w.why}
	if w.why != "" {
		l.Hears = "some"
	}
	if s := l.Hears + l.Why; s != w.said {
		w.said = s
		w.tell.say(l)
	}
}

// run is the watch, until the app or the work tree goes.
func (w *watcher) run(asks <-chan []byte) int {
	end := func(why string, code int) int {
		w.tell.say(line{Type: "end", Why: why})
		return code
	}
	silent, due := time.NewTimer(lease), time.NewTimer(0)
	defer silent.Stop()
	defer due.Stop()
	for w.tell.err == nil {
		due.Reset(time.Until(w.due()))
		select {
		case _, open := <-asks:
			if !open {
				return exitOK
			}
			silent.Reset(lease)
			w.looks(time.Now())
		case ss := <-w.ears.heard():
			for i := range ss {
				w.hear(&ss[i])
			}
		case <-due.C:
			if err := w.act(time.Now()); err != nil {
				if w.ctx.Err() != nil {
					return exitOK
				}
				return end(reason(err), exitFailed)
			}
		case <-silent.C:
			return end("lease", exitOK)
		}
	}
	return exitFailed
}

// looks: the app says that it looks at the repository now, and so sees what was before. It is told
// that there was something: a look that finds a change this program says nothing of shows the app
// that changes are not heard here.
func (w *watcher) looks(now time.Time) {
	w.armed, w.hinted, w.told = true, false, now
	// The look may see what comes right before it, or may not.
	young := now.Sub(w.last) <= covered
	if w.repeat || !young && (w.sure || w.asks()) {
		w.hint()
	}
	if !young {
		w.sure, w.maybe, w.repeat = false, nil, false
	}
}

// hint: something was heard that is not told of now. The last look may have seen it.
func (w *watcher) hint() {
	if !w.hinted {
		w.hinted = true
		w.tell.say(line{Type: "seen"})
	}
}

// ring: a path the app was told of changed again.
func (w *watcher) ring() {
	now := time.Now()
	if w.pace == 0 || now.Sub(w.rang) > w.pace+calm {
		w.pace = again
	}
	w.rang, w.repeat = now, true
	if w.armed {
		w.hint()
	}
	w.touch()
}

// calm is how long nothing changes again before that counts as over.
const calm = 5 * time.Second

// hear takes in one change.
func (w *watcher) hear(s *sound) {
	if s.path == "" {
		w.anew = true
		w.stir()
		return
	}
	for i := range w.places {
		p := &w.places[i]
		if rel, in := under(s.path, p.dir); in {
			if s.lost {
				if p.area == tree && rel != "" && slices.ContainsFunc(append(above(rel), rel+"/"), p.r.skips) {
					return
				}
				break
			}
			if p.area == tree {
				w.hearTree(p.r, rel, s)
			} else {
				w.hearGitDir(p, rel, s)
			}
			return
		}
	}
	// Changes were lost, or this is a name of the folder the program does not know.
	w.anew = w.anew || s.lost
	w.stir()
}

// stir: there is something to say.
func (w *watcher) stir() {
	w.sure = true
	w.touch()
}

func (w *watcher) touch() {
	w.last = time.Now()
	if w.first.IsZero() {
		w.first = w.last
	}
}

func (w *watcher) hearGitDir(p *place, rel string, s *sound) {
	if rel == "" {
		if s.kind == gone {
			w.check = true
			w.stir()
		}
		return
	}
	if strings.HasPrefix(rel, "objects/") {
		return
	}
	if p.area == own && (rel == "index" || rel == "index.lock" && s.kind == gone) {
		w.held = time.Time{}
	}
	switch s.kind {
	case made:
		if !w.ears.deep() && s.folder() {
			w.regit = true
			w.touch()
		}
	case gone:
		if s.is != aFile {
			w.ears.drop(s.path)
		}
	}
	if !inGitDir(rel, p.area == own) {
		return
	}
	if s.kind == altered && !w.sure && s.folder() {
		// Something in it did, and that is heard itself.
		return
	}
	// What is in the list may be another now.
	w.old = nil
	switch {
	case rel == "info/exclude":
		w.anew = true
	case rel == "index" && p.area == own:
		if w.index == nil {
			w.index = map[*repo]bool{}
		}
		w.index[p.r] = true
	}
	w.stir()
}

func (w *watcher) hearTree(r *repo, rel string, s *sound) {
	deep := w.ears.deep()
	if rel == "" {
		if s.kind == gone {
			w.check = true
			w.stir()
		}
		return
	}
	for _, d := range above(rel) {
		if r.skips(d) || d == ".git/" || strings.HasSuffix(d, "/.git/") {
			return
		}
	}
	base := rel[strings.LastIndexByte(rel, '/')+1:]
	switch {
	case base == ".git":
		if s.kind != altered {
			// Another repository begins or ends here.
			w.anew = true
			w.stir()
		}
		return
	case base == ".gitignore" || rel == ".gitmodules":
		w.anew = true
		w.stir()
		return
	case w.sure && deep:
		// It is said anyway.
		w.touch()
		return
	}
	d := doubt{moved: s.kind != altered}
	if s.is == unknown {
		_, folder := r.known[rel+"/"]
		if _, known := r.known[rel]; !folder && !known {
			d.open = true
		} else if folder {
			s.is = aFolder
			if s.kind == gone {
				delete(r.known, rel+"/")
			}
		}
	}
	if s.is == aFolder {
		if s.kind == altered {
			return
		}
		rel += "/"
	}
	if s.kind == gone && s.is != aFile {
		w.ears.drop(s.path)
	}
	v := r.verdict(rel)
	if v == no {
		return
	}
	if s.is == aFolder && s.kind == made && !deep {
		// Whether it is news, the walk through it says.
		if w.fresh == nil {
			w.fresh = map[*repo][]string{}
		}
		if w.fresh[r] = append(w.fresh[r], rel); len(w.fresh[r]) > maxAsks {
			w.anew, w.fresh = true, nil
		}
		w.touch()
		return
	}
	if v == yes && !w.sure && w.old[s.path] {
		w.ring()
		return
	}
	if v == yes && len(w.old) < maxAsks {
		if w.old == nil {
			w.old = map[string]bool{}
		}
		w.old[s.path] = true
	}
	if v == yes || w.sure {
		w.stir()
		return
	}
	if w.maybe == nil {
		w.maybe = map[*repo]map[string]doubt{}
	}
	if w.maybe[r] == nil {
		w.maybe[r] = map[string]doubt{}
	}
	d.moved = d.moved || w.maybe[r][rel].moved
	if w.maybe[r][rel] = d; len(w.maybe[r]) > maxAsks {
		w.sure, w.maybe = true, nil
	}
	w.touch()
}

// due is when there is something to do.
func (w *watcher) due() time.Time {
	at := time.Now().Add(time.Hour)
	if w.armed && (w.sure || w.maybe != nil || w.fresh != nil || w.regit || w.index != nil || w.check) {
		at = w.settled()
		for _, not := range []time.Time{w.quiet, w.held} {
			if at.Before(not) {
				at = not
			}
		}
	}
	if w.armed && w.repeat {
		next := w.told.Add(w.pace)
		if s := w.settled(); s.After(next) {
			next = s
		}
		if w.held.After(next) {
			next = w.held
		}
		if next.Before(at) {
			at = next
		}
	}
	if w.anew {
		learn := w.next
		if s := w.settled(); s.After(learn) {
			learn = s
		}
		if learn.Before(at) {
			at = learn
		}
	}
	return at
}

// settled is when what was heard is taken as one.
func (w *watcher) settled() time.Time {
	a, b := w.last.Add(quiet), w.first.Add(most)
	if a.Before(b) {
		return a
	}
	return b
}

// act does what is due and tells the app of it.
func (w *watcher) act(now time.Time) error {
	if w.check && w.armed {
		w.check = false
		for _, dir := range []string{w.repos[0].top, w.repos[0].gitDir, w.repos[0].common} {
			if _, err := os.Lstat(dir); err != nil {
				w.tell.say(line{Type: "changed"})
				return errGone
			}
		}
		// A submodule's, or it is there again.
		w.anew = true
	}
	if w.anew && !now.Before(w.next) {
		w.anew = false
		if err := w.open(); err != nil {
			return err
		}
		w.maybe, w.fresh, w.index, w.regit, w.old = nil, nil, nil, false, nil
		w.stir()
	}
	if !w.armed {
		return nil
	}
	if w.regit {
		w.regit = false
		if err := w.hearGit(); err != nil {
			return err
		}
		w.sure = true
	}
	for r := range w.index {
		if kept, ok := r.exceptions(w.ctx); ok && !sameKept(kept, r.kept) {
			w.anew = true
		}
	}
	for r, dirs := range w.fresh {
		news, err := w.walk(r, dirs)
		if err != nil {
			return err
		}
		w.sure = w.sure || news
	}
	if !w.sure {
		w.sure = w.asks()
	}
	if !w.sure && w.repeat && !now.Before(w.told.Add(w.pace)) {
		w.sure, w.pace = true, min(2*w.pace, againMost)
	}
	w.announce()
	if w.sure && w.gitWorks(now) {
		w.hint()
		w.held, w.maybe, w.fresh, w.index = now.Add(time.Second), nil, nil, nil
		return nil
	}
	if w.sure {
		w.armed, w.hinted, w.repeat, w.told = false, false, false, now
		w.tell.say(line{Type: "changed"})
	} else {
		// Names nobody has seen before, all ignored, may go on for ever.
		w.quiet = time.Now().Add(share * time.Since(now))
	}
	w.forget()
	return nil
}

// gitWorks tells whether a git command is changing the work tree. In the middle of a switch over
// thousands of files each of them is a change, and a list of them all goes to a phone. The end of
// its lock is heard. One that crashed leaves it behind.
func (w *watcher) gitWorks(now time.Time) bool {
	st, err := os.Lstat(filepath.Join(w.repos[0].gitDir, "index.lock"))
	return err == nil && now.Sub(st.ModTime()).Abs() < patience
}

// forget: all that was heard is said or done.
func (w *watcher) forget() {
	w.sure, w.maybe, w.fresh, w.index = false, nil, nil, nil
	w.first = time.Time{}
}

// asks tells whether git looks at one of the paths it has to be asked about.
func (w *watcher) asks() bool {
	for r, doubts := range w.maybe {
		var all, paths []string
		for p, d := range doubts {
			if d.open {
				if st, err := os.Lstat(filepath.Join(r.top, filepath.FromSlash(p))); err == nil && st.IsDir() {
					p += "/"
				}
			}
			for _, d := range above(p) {
				if _, known := r.known[d]; known {
					continue
				}
				all = append(all, d)
				if _, err := os.Lstat(filepath.Join(r.top, filepath.FromSlash(d), ".git")); err == nil {
					r.inner[d] = true
				}
			}
			all = append(all, p)
			// Something in an altered folder is, and that is heard itself.
			if d.moved || !strings.HasSuffix(p, "/") {
				paths = append(paths, p)
			}
		}
		slices.Sort(all)
		if !r.learnIgnored(w.ctx, slices.Compact(all)) {
			return true
		}
		for _, p := range paths {
			if r.verdict(p) != no {
				return true
			}
		}
	}
	return false
}

func sameKept(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if u, ok := b[k]; !ok || u != v {
			return false
		}
	}
	return true
}
