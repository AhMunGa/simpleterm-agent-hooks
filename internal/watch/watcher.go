package watch

import (
	"context"
	"errors"
	"maps"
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
	repos  []*repo         // the one the app shows, then its submodules
	places []place         // the innermost first
	why    string          // what keeps it from hearing all of the work tree; "": nothing
	nested map[nested]bool // submodules met that .gitmodules may not name
	said   string          // the last ready line's hears and why

	armed       bool      // the app looked since the last changed line
	first, last time.Time // of what was heard since the last line or look; first may be none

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

	short bool      // there was no room for all of the work tree
	tried time.Time // to find some

	old    map[string]*echo // paths the app was told of, and git was not at work since
	repeat map[string]*echo // those that changed again
	told   time.Time        // the last line or look
	hinted bool             // the app knows that something was heard since
	quiet  time.Time        // nothing is asked of git before, after it was asked for nothing
}

// nested is a folder with a repository of its own in the one whose work tree is top. What it is, is
// that one's to say: another around both knows nothing of it.
type nested struct{ top, dir string }

// echo is a path that was told of and may change again and again.
type echo struct {
	rang time.Time     // when it last did
	gap  time.Duration // between two of those changes, of late
	pace time.Duration // how long one waits after the last line or look
}

const (
	// calm is how long nothing changes again before that counts as over.
	calm = 5 * time.Second
	// seldom is how far apart changes are that are each told of soon.
	seldom = 4 * time.Second
)

func (e *echo) ring(now time.Time) {
	since := now.Sub(e.rang)
	if e.pace == 0 || since > e.pace+calm {
		e.pace = again
	}
	e.gap = max(min(since, calm), e.gap*3/4)
	e.rang = now
}

// due is when it is told of again: when its turn has come, or it was left alone. A file that is
// written every other second is not left alone each time in between.
func (e *echo) due(told time.Time) time.Time {
	turn, rested := told.Add(e.pace), e.rang.Add(max(still, e.gap*3/2))
	if turn.Before(rested) {
		return turn
	}
	return rested
}

// tell: it is told of now. What goes on waits twice as long the next time.
func (e *echo) tell(told, now time.Time) {
	switch {
	case e.gap >= seldom:
		e.pace = again
	case !now.Before(told.Add(e.pace)):
		e.pace = min(2*e.pace, againMost)
	}
}

// doubt is a path git has to be asked about.
type doubt struct {
	moved bool // it is new or gone, not only altered
	open  bool // the system did not say whether it is a folder
	nest  bool // the .git in it changed, and what it is to the repository around it was never found out
}

// share is how many times as long as its work took (effort) the program rests, where the app does not
// hear of it and so sets no pace: a tenth of one processor at most.
const share = 10

// retry is how often a run that found no room for its work tree looks for some, when the app looks.
var retry = time.Minute

// maxAsks bounds the paths git is asked about before a line: with more of them the app looks.
const maxAsks = 5000

func begin(ctx context.Context, root string, t *teller) (*watcher, error) {
	w := &watcher{ctx: ctx, git: findGit(), root: root, tell: t, armed: true, nested: map[nested]bool{}}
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
	work := begun()
	w.close()
	r, err := openRepo(w.ctx, w.git, w.root)
	if err != nil {
		return err
	}
	w.places, w.why, w.short, w.tried = nil, "", false, time.Now()
	if err := w.addSubmodules(r); err != nil {
		w.why = reason(err)
	}
	if w.ears, err = newEars(); err != nil {
		return err
	}
	for _, r := range w.repos {
		w.places = append(w.places, place{composed(r.top), tree, r}, place{composed(r.gitDir), own, r})
		if r.common != r.gitDir {
			w.places = append(w.places, place{composed(r.common), shared, r})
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
	w.next = time.Now().Add(share * work.took())
	return err
}

// maxRepos is how many repositories are listened to: the one the app shows and its submodules.
var maxRepos = 100

// addSubmodules makes repos of top and the submodules in it that are there, with those in them.
// No link is followed to one, and none is opened twice. errLimit: there are more.
func (w *watcher) addSubmodules(top *repo) error {
	w.repos = []*repo{top}
	var tops []os.FileInfo
	if st, err := os.Stat(top.top); err == nil {
		tops = append(tops, st)
	}
	for i := 0; i < len(w.repos); i++ {
		r := w.repos[i]
		met := map[string]bool{}
		for _, d := range r.named(w.ctx) {
			met[d] = true
		}
		for n := range w.nested {
			if n.top == r.top {
				met[n.dir] = true
			}
		}
		at := real(r.top)
		for d := range met {
			dir := filepath.Join(r.top, filepath.FromSlash(d))
			if !isRepository(dir) {
				delete(met, d)
			} else if is, in := under(real(dir), at); !in || !samePath(is+"/", d) {
				delete(met, d) // by a link
			}
		}
		is := r.nests(w.ctx, slices.Sorted(maps.Keys(met)))
		for _, d := range slices.Sorted(maps.Keys(is)) {
			dir := filepath.Join(r.top, filepath.FromSlash(d))
			if is[d] != opened {
				// What else it is, is found out where it is come by: its top folder is listened to then.
				delete(w.nested, nested{r.top, d})
				continue
			}
			r.inner[d] = plain
			st, err := os.Stat(dir)
			if err != nil || slices.ContainsFunc(tops, func(t os.FileInfo) bool { return os.SameFile(t, st) }) {
				continue
			}
			if len(tops) >= maxRepos {
				return errLimit
			}
			tops = append(tops, st)
			if sub, err := openRepo(w.ctx, w.git, dir); err == nil {
				r.inner[d] = opened
				w.repos = append(w.repos, sub)
			}
		}
	}
	return nil
}

// sort finds out what folders of r with a repository of their own are to it. A submodule nobody
// knew of is opened when the rest is learned anew.
func (w *watcher) sort(r *repo, dirs []string) {
	for d, n := range r.nests(w.ctx, dirs) {
		if n == opened {
			if key := (nested{r.top, d}); w.nested[key] {
				n = plain // it could not be
			} else {
				w.nested[key], w.anew = true, true
				n = entry
			}
		}
		r.inner[d] = n
	}
}

// sortAgain: what git tracks changed, and with it maybe what those folders are.
func (w *watcher) sortAgain(r *repo) {
	for d, n := range r.nests(w.ctx, slices.Sorted(maps.Keys(r.inner))) {
		was, key := r.inner[d], nested{r.top, d}
		if n == was || n == opened && was == plain && w.nested[key] {
			continue
		}
		if n == opened {
			w.nested[key] = true
		}
		w.anew = true
	}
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
		in := func(d string, names []string) {
			for _, n := range names {
				below = append(below, d+n+"/")
			}
		}
		nests := map[string][]string{} // the folders in those with a repository of their own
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
				w.short = true
				w.leaveTrees("limit")
				return true, nil
			} else if err != nil {
				continue
			}
			names, git := subfolders(path)
			news = true
			if _, sorted := r.inner[d]; git && d != "" && !sorted && isRepository(path) {
				nests[d] = names
				continue
			}
			in(d, names)
		}
		// One entry of r's, or a submodule: its top folder alone stays listened to, where its
		// repository may end.
		w.sort(r, slices.Sorted(maps.Keys(nests)))
		for d, names := range nests {
			if r.inner[d] == plain {
				in(d, names)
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
func (w *watcher) run(said <-chan word) int {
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
		case l, open := <-said:
			if !open {
				return exitOK
			}
			silent.Reset(lease)
			w.looks(l.at)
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

// looks: the app said at that time that it looks at the repository, and so sees what was before. It
// is told that there was something: a look that finds a change this program says nothing of shows the
// app that changes are not heard here.
func (w *watcher) looks(at time.Time) {
	w.armed, w.hinted, w.told = true, false, at
	// The look may see what comes right before it, or may not.
	young := func(heard time.Time) bool { return at.Sub(heard) <= covered }
	if len(w.repeat) > 0 || !young(w.last) && (w.sure || w.asks()) {
		w.hint()
	}
	maps.DeleteFunc(w.repeat, func(_ string, e *echo) bool { return !young(e.rang) })
	// Those that had the room may be gone.
	if w.short && time.Since(w.tried) >= retry {
		if w.tried = time.Now(); w.ears.roomier() {
			w.anew = true
		}
	}
	// What comes now is waited for as after any other line.
	if w.first = w.last; !young(w.last) {
		w.first = time.Time{}
		w.sure, w.maybe = false, nil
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
func (w *watcher) ring(path string) {
	e := w.old[path]
	e.ring(time.Now())
	if w.repeat == nil {
		w.repeat = map[string]*echo{}
	}
	w.repeat[path] = e
	if w.armed {
		w.hint()
	}
}

// hear takes in one change.
func (w *watcher) hear(s *sound) {
	if s.path == "" {
		w.anew = true
		w.stir()
		return
	}
	path := composed(s.path)
	for i := range w.places {
		p := &w.places[i]
		rel, in := under(path, p.dir)
		if !in {
			continue
		}
		if path != s.path && rel != "" && p.r.rawNames(w.ctx) {
			names := strings.Split(s.path, "/")
			rel = strings.Join(names[len(names)-1-strings.Count(rel, "/"):], "/")
		}
		if s.lost {
			if p.area == tree && rel != "" && w.deaf(p.r, rel+"/") {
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
	// Changes were lost, or this is a name of the folder the program does not know.
	w.anew = w.anew || s.lost
	w.stir()
}

// deaf tells whether nothing that was lost in a folder can be news to r.
func (w *watcher) deaf(r *repo, dir string) bool {
	for _, d := range append(above(dir), dir) {
		if r.skips(d) {
			// The end of a repository would be.
			_, nested := r.inner[d]
			return !nested || isRepository(filepath.Join(r.top, filepath.FromSlash(d)))
		}
	}
	return false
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
		} else if s.kind == made && r != w.repos[0] {
			// Another folder lies where a submodule did.
			w.anew = true
			w.stir()
		}
		return
	}
	for _, d := range above(rel) {
		if d == ".git/" {
			return
		}
		if in, is := strings.CutSuffix(d, "/.git/"); is {
			// Of a repository that was met it is known: a submodule's .git is a place of its own. One that is tracked and
			// that no .gitmodules names is met here first, when somebody commits in it.
			if in += "/"; !w.sure {
				if _, met := r.inner[in]; !met {
					w.wonder(r, in, doubt{nest: true})
				}
			}
			return
		}
		if !r.skips(d) {
			continue
		}
		if _, nested := r.inner[d]; !nested || rel != d+".git" {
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
	}
	folder := rel + "/"
	d := doubt{moved: s.kind != altered}
	if s.is == unknown {
		_, was := r.said(folder)
		switch {
		case s.kind == made:
			d.open = true
		case was:
			s.is = aFolder
		default:
			_, file := r.said(rel)
			d.open = !file
		}
	}
	if s.is == aFolder {
		if s.kind == altered {
			return
		}
		rel = folder
	}
	v := r.verdict(rel)
	// Also when all is said anyway: what is known has to stay true.
	if s.kind != altered && r.forget(folder) {
		w.anew = true
	}
	if w.sure && deep {
		w.touch()
		return
	}
	if s.kind == gone && s.is != aFile {
		w.ears.drop(s.path)
	}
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
	if v == yes && !w.sure && w.old[s.path] != nil {
		w.ring(s.path)
		return
	}
	if v == yes && w.old[s.path] == nil && len(w.old) < maxAsks {
		if w.old == nil {
			w.old = map[string]*echo{}
		}
		w.old[s.path] = &echo{}
	}
	if v == yes || w.sure {
		w.stir()
		return
	}
	w.wonder(r, rel, d)
}

// wonder: git has to be asked about a path.
func (w *watcher) wonder(r *repo, rel string, d doubt) {
	if w.maybe == nil {
		w.maybe = map[*repo]map[string]doubt{}
	}
	if w.maybe[r] == nil {
		w.maybe[r] = map[string]doubt{}
	}
	was := w.maybe[r][rel]
	d.moved, d.nest = d.moved || was.moved, d.nest || was.nest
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
		if !w.sure && at.Before(w.quiet) {
			at = w.quiet
		}
		if at.Before(w.held) {
			at = w.held
		}
	}
	if w.armed {
		for _, e := range w.repeat {
			next := e.due(w.told)
			if next.Before(w.held) {
				next = w.held
			}
			if next.Before(at) {
				at = next
			}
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
	if w.first.IsZero() || a.Before(b) {
		return a
	}
	return b
}

// act does what is due and tells the app of it.
func (w *watcher) act(now time.Time) error {
	work := begun()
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
		w.sortAgain(r)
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
	for _, e := range w.repeat {
		w.sure = w.sure || !now.Before(e.due(w.told))
	}
	w.announce()
	if w.sure && w.gitWorks(now) {
		w.hint()
		w.held, w.maybe, w.fresh, w.index = now.Add(time.Second), nil, nil, nil
		return nil
	}
	if w.sure {
		for _, e := range w.repeat {
			e.tell(w.told, now)
		}
		w.armed, w.hinted, w.repeat, w.told = false, false, nil, now
		w.tell.say(line{Type: "changed"})
	} else {
		// Names nobody has seen before, all ignored, may go on for ever.
		w.quiet = time.Now().Add(share * work.took())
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
		var paths, nests []string
		all := map[string]bool{}
		in := func(p string) string { return filepath.Join(r.top, filepath.FromSlash(p)) }
		for p, d := range doubts {
			if d.open {
				if st, err := os.Lstat(in(p)); err == nil && st.IsDir() {
					p += "/"
				}
			}
			// (With p itself when it is a folder.)
			for _, u := range above(p + "x") {
				// (A folder may be known since before it was a repository.)
				if _, known := r.said(u); known && !(d.nest && u == p) || all[u] {
					continue
				}
				if all[u] = true; isRepository(in(u)) {
					nests = append(nests, u)
				}
			}
			all[p] = true
			// Something in an altered folder is, and that is heard itself.
			if d.moved || !strings.HasSuffix(p, "/") {
				paths = append(paths, p)
			}
		}
		if w.sort(r, nests); w.anew || !r.learnIgnored(w.ctx, slices.Sorted(maps.Keys(all))) {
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
