package watch

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	seed  = flag.Int64("watch.seed", 1, "the first of the random orders")
	seeds = flag.Int("watch.seeds", 2, "how many random orders")
	steps = flag.Int("watch.steps", 60, "how many changes in each")
)

// A random order looks for what is told within seconds.
func init() { againMost = 2 * time.Second }

// box is a repository of the test's own, and git that reads no settings but its.
type box struct {
	t   testing.TB
	dir string
	env []string
}

func newBox(t testing.TB) *box {
	t.Helper()
	if findGit() == "" {
		t.Skip("no git")
	}
	d := real(t.TempDir())
	b := &box{t: t, dir: filepath.Join(d, "work tree")}
	// Nothing of git's from outside: a push that runs these tests in its hook gives them the
	// repository it pushes, and they would commit there.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			b.env = append(b.env, v)
		}
	}
	b.env = append(b.env, "HOME="+d, "USERPROFILE="+d, "XDG_CONFIG_HOME="+d, "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C",
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=tester",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_OPTIONAL_LOCKS=0")
	b.must(os.MkdirAll(b.dir, 0o755))
	b.git("init", "-q", "-b", "main")
	if at := strings.TrimSpace(b.git("rev-parse", "--absolute-git-dir")); !samePath(real(filepath.FromSlash(at)), b.path(".git")) {
		t.Fatalf("git works on another repository: %s", at)
	}
	b.git("config", "core.autocrlf", "false")
	b.write(".gitignore", "build/\n*.log\n!keep.log\n")
	b.write("a.txt", "a\n")
	b.write("src/deep/b.txt", "b\n")
	b.git("add", ".")
	b.git("commit", "-qm", "first")
	return b
}

func (b *box) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b *box) try(args ...string) (string, error) {
	c := exec.Command("git", args...)
	c.Dir, c.Env = b.dir, b.env
	out, err := c.CombinedOutput()
	return string(out), err
}

func (b *box) git(args ...string) string {
	b.t.Helper()
	out, err := b.try(args...)
	if err != nil {
		b.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (b *box) path(name string) string { return filepath.Join(b.dir, filepath.FromSlash(name)) }

func (b *box) write(name, text string) {
	b.t.Helper()
	b.must(os.MkdirAll(filepath.Dir(b.path(name)), 0o755))
	b.must(os.WriteFile(b.path(name), []byte(text), 0o644))
}

// app is the other side of a watch.
type app struct {
	t     testing.TB
	in    *io.PipeWriter
	lines chan line
	seen  atomic.Int32
	code  chan int
}

func watchBox(t testing.TB, dir string) *app {
	t.Helper()
	q, _ := json.Marshal(request{V: 1, Root: dir})
	a := startApp(t)
	a.send("\n\n" + string(q) + "\n")
	return a
}

func startApp(t testing.TB) *app {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	a := &app{t: t, in: inW, lines: make(chan line, 100), code: make(chan int, 1)}
	go func() {
		a.code <- Run(inR, outW)
		_ = outW.Close()
		_ = inR.Close()
	}()
	go func() {
		s := bufio.NewScanner(outR)
		for s.Scan() {
			var l line
			if err := json.Unmarshal(s.Bytes(), &l); err != nil || l.V != 1 {
				t.Errorf("not a line of the answer: %q", s.Text())
			}
			if l.Type == "seen" {
				a.seen.Add(1)
				continue
			}
			a.lines <- l
		}
		close(a.lines)
	}()
	t.Cleanup(func() { a.end() })
	return a
}

func (a *app) send(s string) { _, _ = io.WriteString(a.in, s) }

// looks is what the app sends before it looks.
func (a *app) looks() { a.send("{\"v\":1}\n") }

func (a *app) end() { _ = a.in.Close() }

func (a *app) next(within time.Duration) (line, bool) {
	select {
	case l, open := <-a.lines:
		return l, open
	case <-time.After(within):
		return line{}, false
	}
}

func (a *app) expect(kind string) line {
	a.t.Helper()
	l, ok := a.next(20 * time.Second)
	if !ok || l.Type != kind {
		a.t.Fatalf("not %s: %+v %v", kind, l, ok)
	}
	return l
}

// settle: nothing more comes of what was done before.
func (a *app) settle() {
	for {
		a.looks()
		if _, ok := a.next(400 * time.Millisecond); !ok {
			return
		}
	}
}

func TestTellsOfEachChange(t *testing.T) {
	b := newBox(t)
	b.write("build/kept", "k\n")
	b.write("a.txt", "a2\n")
	b.git("add", "-f", "build/kept")
	b.git("commit", "-qam", "second")
	other := filepath.Join(filepath.Dir(b.dir), "other")
	b.git("worktree", "add", "-q", "-b", "side", other)
	hub := filepath.Join(filepath.Dir(b.dir), "hub.git")
	b.git("clone", "-q", "--bare", b.dir, hub)
	b.git("remote", "add", "hub", hub)
	b.git("fetch", "-q", "hub")
	a := watchBox(t, b.dir)
	if l := a.expect("ready"); l.Hears != "all" {
		t.Fatalf("does not hear all here: %+v", l)
	}
	in := func(dir string, args ...string) func() {
		return func() { b.git(append([]string{"-C", dir}, args...)...) }
	}
	rm := func(name string) func() { return func() { b.must(os.RemoveAll(b.path(name))) } }
	write := func(name, text string) func() { return func() { b.write(name, text) } }
	for _, c := range []struct {
		name string
		do   func()
		told bool
	}{
		{"edit", write("a.txt", "changed\n"), true},
		{"edit again", write("a.txt", "changed 2\n"), true},
		{"edit below", write("src/deep/b.txt", "changed\n"), true},
		{"new file", write("new.txt", "n\n"), true},
		{"new file in new folders", write("x/y/z/new.txt", "n\n"), true},
		{"edit in the new folder", write("x/y/z/new.txt", "n2\n"), true},
		{"an ignored file", write("debug.log", "l\n"), false},
		{"an ignored file again", write("debug.log", "l2\n"), false},
		{"an ignored folder", write("build/out/o.bin", "o\n"), false},
		{"more in the ignored folder", write("build/out/deeper/o2.bin", "o\n"), false},
		{"a tracked file in the ignored folder", write("build/kept", "changed\n"), true},
		{"a file a rule takes back", write("src/keep.log", "k\n"), true},
		{"rename", func() { b.must(os.Rename(b.path("new.txt"), b.path("moved.txt"))) }, true},
		{"rename a folder", func() { b.must(os.Rename(b.path("x"), b.path("w"))) }, true},
		{"edit in the renamed folder", write("w/y/z/new.txt", "n3\n"), true},
		{"delete", rm("moved.txt"), true},
		{"delete a folder", rm("w"), true},
		{"stage", in(b.dir, "add", "a.txt"), true},
		{"unstage", in(b.dir, "reset", "-q", "a.txt"), true},
		{"commit", in(b.dir, "commit", "-qam", "third"), true},
		{"a new branch", in(b.dir, "branch", "feature/one"), true},
		{"another beside it", in(b.dir, "branch", "feature/two"), true},
		{"switch", in(b.dir, "switch", "-q", "feature/one"), true},
		{"tag", in(b.dir, "tag", "v1"), true},
		{"dirty for the stash", write("a.txt", "s1\n"), true},
		{"stash", in(b.dir, "stash", "-q"), true},
		{"dirty for another", write("a.txt", "s2\n"), true},
		{"stash again", in(b.dir, "stash", "-q"), true},
		{"drop the first stash", in(b.dir, "stash", "drop", "-q", "stash@{1}"), true},
		{"pop", in(b.dir, "stash", "pop", "-q"), true},
		{"push", in(b.dir, "push", "-q", "hub", "feature/one"), true},
		{"a commit in another worktree", in(other, "commit", "-q", "--allow-empty", "-m", "there"), true},
		{"a switch in another worktree", in(other, "switch", "-q", "-c", "side2"), true},
		{"a file in another worktree", func() { b.must(os.WriteFile(filepath.Join(other, "f"), nil, 0o644)) }, false},
		{"a worktree goes", in(b.dir, "worktree", "remove", "--force", other), true},
		{"a remote goes", in(b.dir, "remote", "remove", "hub"), true},
		{"refs are packed", in(b.dir, "pack-refs", "--all"), true},
		{"a branch goes", in(b.dir, "branch", "-q", "-D", "feature/two"), true},
		{"objects alone", in(b.dir, "hash-object", "-w", "src/deep/b.txt"), false},
		{"a new rule", write(".gitignore", "*.log\n"), true},
	} {
		a.settle()
		began := time.Now()
		c.do()
		if !c.told {
			if l, ok := a.next(700 * time.Millisecond); ok {
				t.Errorf("%s: told though nothing the app shows changed: %+v", c.name, l)
			}
			continue
		}
		if l, ok := a.next(5 * time.Second); !ok || l.Type != "changed" {
			t.Errorf("%s: not told: %+v", c.name, l)
			continue
		}
		t.Logf("%-40s %4d ms", c.name, time.Since(began).Milliseconds())
	}
	// By the new rule the folder is no longer ignored, and what is in it is heard.
	a.settle()
	b.write("build/out/o.bin", "changed\n")
	a.expect("changed")
	a.end()
	if code := <-a.code; code != exitOK {
		t.Errorf("ended with %d", code)
	}
}

// However much changes, the app hears of it once until it looks.
func TestTellsOnceUntilTheAppLooks(t *testing.T) {
	b := newBox(t)
	a := watchBox(t, b.dir)
	a.expect("ready")
	for i := range 20 {
		b.write("a.txt", fmt.Sprint(i))
		time.Sleep(20 * time.Millisecond)
	}
	a.expect("changed")
	if l, ok := a.next(500 * time.Millisecond); ok {
		t.Fatalf("told again before the app looked: %+v", l)
	}
	// What changed before the app looked it sees itself.
	a.looks()
	if l, ok := a.next(500 * time.Millisecond); ok {
		t.Fatalf("told of what the app saw: %+v", l)
	}
	if n := a.seen.Load(); n != 1 {
		t.Errorf("said %d times that the look sees what was heard", n)
	}
	b.write("a.txt", "last")
	a.expect("changed")
}

func TestWaitsWhileGitWorks(t *testing.T) {
	b := newBox(t)
	a := watchBox(t, b.dir)
	a.expect("ready")
	lock := b.path(".git/index.lock")
	b.must(os.WriteFile(lock, nil, 0o644))
	for i := range 5 {
		b.write("a.txt", fmt.Sprint(i))
		time.Sleep(100 * time.Millisecond)
	}
	if l, ok := a.next(1500 * time.Millisecond); ok {
		t.Fatalf("told in the middle of a git command: %+v", l)
	}
	if n := a.seen.Load(); n != 1 {
		t.Errorf("a look meanwhile is not told that something was heard: %d", n)
	}
	b.must(os.Remove(lock))
	a.expect("changed")

	// One that crashed long ago left its lock.
	b.must(os.WriteFile(lock, nil, 0o644))
	old := time.Now().Add(-time.Minute)
	b.must(os.Chtimes(lock, old, old))
	a.settle()
	b.write("a.txt", "last")
	// expect waits less long than patience.
	a.expect("changed")
}

func TestAFileThatChangesAgainAndAgain(t *testing.T) {
	b := newBox(t)
	a := watchBox(t, b.dir)
	a.expect("ready")
	told, last := 0, time.Now()
	for began := time.Now(); time.Since(began) < 8*time.Second; time.Sleep(20 * time.Millisecond) {
		b.write("run.txt", fmt.Sprint(time.Now()))
		if len(a.lines) > 0 {
			a.expect("changed")
			told, last = told+1, time.Now()
			a.looks()
		}
	}
	// At once, then after 1 and 2 seconds, and here every 2.
	if told < 2 || told > 6 {
		t.Errorf("told %d times in 8 s of a file that is written without a pause", told)
	}
	if a.seen.Load() == 0 {
		t.Error("the app does not know that something was heard")
	}
	// What is new is told at once meanwhile, and so is the same file after a commit.
	for _, do := range []func(){
		func() { b.write("other.txt", "o") },
		func() { b.git("add", "-A") },
	} {
		time.Sleep(time.Until(last.Add(200 * time.Millisecond)))
		do()
		if l, ok := a.next(time.Second); !ok || l.Type != "changed" {
			t.Errorf("another change waits for the one that goes on: %+v", l)
		}
		a.looks()
		last = time.Now()
	}
	a.settle()
	b.write("run.txt", "once more")
	if l, ok := a.next(time.Second); !ok || l.Type != "changed" {
		t.Errorf("waited for after the index changed: %+v", l)
	}
}

func TestKeepsToItsRepository(t *testing.T) {
	other := newBox(t)
	was := other.git("log", "--all", "--format=%H") + other.git("config", "--local", "-l")
	t.Setenv("GIT_DIR", other.path(".git"))
	t.Setenv("GIT_WORK_TREE", other.dir)
	t.Setenv("GIT_INDEX_FILE", other.path(".git/index"))
	b := newBox(t)
	a := watchBox(t, b.dir)
	a.expect("ready")
	b.write("a.txt", "here")
	a.expect("changed")
	b.git("commit", "-qam", "here")
	if now := other.git("log", "--all", "--format=%H") + other.git("config", "--local", "-l"); now != was {
		t.Errorf("the repository of the environment changed:\n%s\nwas\n%s", now, was)
	}
}

func TestLosesNothingButWhatIsIgnored(t *testing.T) {
	r := &repo{top: "/r", gitDir: "/r/.git", common: "/r/.git", known: map[string]bool{"node_modules/": true, "src/": false}}
	for path, news := range map[string]bool{
		"/r/node_modules": false, "/r/node_modules/a/b": false, "/r/src": true, "/r": true, "/r/.git": true, "/": true, "": true,
	} {
		w := &watcher{repos: []*repo{r}, places: []place{{"/r/.git", own, r}, {"/r", tree, r}}}
		w.hear(&sound{path: path, is: aFolder, lost: true})
		if w.sure != news || w.anew != news {
			t.Errorf("lost in %q: tells %v, learns %v", path, w.sure, w.anew)
		}
	}
}

func TestLinkedWorktreeAndSubmodule(t *testing.T) {
	b := newBox(t)
	lib := filepath.Join(filepath.Dir(b.dir), "lib")
	b.git("clone", "-q", b.dir, lib)
	b.git("-c", "protocol.file.allow=always", "submodule", "--quiet", "add", lib, "sub mod")
	b.git("commit", "-qm", "with a submodule")
	a := watchBox(t, b.dir)
	a.expect("ready")
	a.settle()
	b.write("sub mod/a.txt", "changed in the submodule\n")
	a.expect("changed")
	a.settle()
	b.git("-C", b.path("sub mod"), "commit", "-qam", "there")
	a.expect("changed")
	a.settle()
	b.write("sub mod/build/o", "ignored there\n")
	if l, ok := a.next(700 * time.Millisecond); ok {
		t.Errorf("told of an ignored file of the submodule: %+v", l)
	}
	a.end()

	tree := filepath.Join(filepath.Dir(b.dir), "tree")
	b.git("worktree", "add", "-q", "-b", "side", tree)
	a = watchBox(t, tree)
	a.expect("ready")
	a.settle()
	b.git("-C", tree, "commit", "-q", "--allow-empty", "-m", "here")
	a.expect("changed")
	a.settle()
	b.git("-C", tree, "tag", "from-there")
	a.expect("changed")
	a.settle()
	b.write("a.txt", "of the main worktree\n")
	b.git("add", "a.txt")
	if l, ok := a.next(700 * time.Millisecond); ok {
		t.Errorf("told of the main worktree's files: %+v", l)
	}
	a.settle()
	b.git("switch", "-q", "-c", "main2")
	a.expect("changed")
}

func TestEnds(t *testing.T) {
	b := newBox(t)
	ended := func(a *app, want int) {
		t.Helper()
		select {
		case code := <-a.code:
			if code != want {
				t.Errorf("ended with %d, not %d", code, want)
			}
		case <-time.After(10 * time.Second):
			t.Error("still there")
		}
	}

	a := watchBox(t, b.dir)
	a.expect("ready")
	a.end()
	ended(a, exitOK)

	a = startApp(t)
	a.send("\n")
	a.end()
	ended(a, exitOK)

	a = startApp(t)
	a.send("status\n")
	if l := a.expect("end"); l.Why != "request" {
		t.Errorf("%+v", l)
	}
	ended(a, exitMisuse)

	a = watchBox(t, filepath.Dir(b.dir))
	if l := a.expect("end"); l.Why != "repository" {
		t.Errorf("%+v", l)
	}
	ended(a, exitFailed)

	// Not a work tree's top folder.
	a = watchBox(t, b.path("src"))
	if l := a.expect("end"); l.Why != "repository" {
		t.Errorf("%+v", l)
	}

	old := lease
	lease = 1500 * time.Millisecond
	defer func() { lease = old }()
	a = watchBox(t, b.dir)
	a.expect("ready")
	for range 4 {
		time.Sleep(500 * time.Millisecond)
		a.looks()
	}
	if l := a.expect("end"); l.Why != "lease" {
		t.Errorf("%+v", l)
	}
	ended(a, exitOK)
	lease = old

	a = watchBox(t, b.dir)
	a.expect("ready")
	b.must(os.RemoveAll(b.dir))
	for l := a.expect("changed"); l.Type != "end"; l, _ = a.next(10 * time.Second) {
		if l.Type != "changed" {
			t.Fatalf("%+v", l)
		}
		a.looks()
	}
	ended(a, exitFailed)
}

// shown is all the app's Git screen reads of a repository.
func (b *box) shown() string {
	var s strings.Builder
	for _, args := range [][]string{
		{"status", "--porcelain=v2", "--branch", "--untracked-files=all"}, {"worktree", "list", "--porcelain"},
		{"for-each-ref"}, {"stash", "list", "--format=%H"}, {"config", "--local", "--list"},
	} {
		out, _ := b.try(args...)
		s.WriteString(out)
		s.WriteString("--\n")
	}
	return s.String()
}

// TestNeverMissesAChange does random things to a repository in a random rhythm. Whenever the app
// would show something else than at its last look, it has to be told. It also looks by itself now and
// then, and what such a look finds has to be said as well: the app trusts no watch that did not hear it.
func TestNeverMissesAChange(t *testing.T) {
	for n := range *seeds {
		s := *seed + int64(n)
		t.Run(fmt.Sprint(s), func(t *testing.T) { randomOrder(t, rand.New(rand.NewSource(s))) })
	}
}

func randomOrder(t *testing.T, r *rand.Rand) {
	b := newBox(t)
	a := watchBox(t, b.dir)
	a.expect("ready")
	names := []string{"a.txt", "src/deep/b.txt", "src/c.txt", "n/one.txt", "n/m/two.txt", "n/m/k/three.txt", "build/o.txt", "e.log", "keep.log"}
	folders := []string{"src", "n", "n/m", "build", "src/deep", "p"}
	pick := func(l []string) string { return l[r.Intn(len(l))] }
	do := []func() string{
		func() string { n := pick(names); b.write(n, fmt.Sprint(r.Int63())); return "write " + n },
		func() string { n := pick(names); b.write(n, fmt.Sprint(r.Int63())); return "write " + n },
		func() string { n := pick(names); _ = os.Remove(b.path(n)); return "delete " + n },
		func() string { n := pick(folders); _ = os.RemoveAll(b.path(n)); return "delete folder " + n },
		func() string {
			x, y := pick(folders), pick(folders)
			_ = os.Rename(b.path(x), b.path(y))
			return "rename " + x + " " + y
		},
		func() string { _, _ = b.try("add", "-A"); return "add" },
		func() string { _, _ = b.try("commit", "-qam", "c"); return "commit" },
		func() string { _, _ = b.try("stash", "-q", "-u"); return "stash" },
		func() string { _, _ = b.try("stash", "pop", "-q"); return "pop" },
		func() string { _, _ = b.try("stash", "drop", "-q", "stash@{1}"); return "drop" },
		func() string {
			n := fmt.Sprintf("b%d/%d", r.Intn(3), r.Intn(4))
			_, _ = b.try("branch", n)
			return "branch " + n
		},
		func() string {
			n := fmt.Sprintf("b%d/%d", r.Intn(3), r.Intn(4))
			_, _ = b.try("switch", "-q", n)
			return "switch " + n
		},
		func() string {
			n := fmt.Sprintf("b%d/%d", r.Intn(3), r.Intn(4))
			_, _ = b.try("branch", "-D", n)
			return "branch -D " + n
		},
		func() string { _, _ = b.try("tag", "-f", fmt.Sprintf("t%d", r.Intn(4))); return "tag" },
		func() string { _, _ = b.try("pack-refs", "--all"); return "pack-refs" },
		func() string { _, _ = b.try("gc", "-q"); return "gc" },
		func() string { _, _ = b.try("add", "-f", "build/o.txt"); return "add -f" },
		func() string { _, _ = b.try("reset", "-q", "--hard"); return "reset" },
		func() string {
			b.write(".gitignore", []string{"build/\n*.log\n", "*.log\n", "n/\n", "build/\n!keep.log\n"}[r.Intn(4)])
			return "rules"
		},
	}
	a.looks()
	seen, done := b.shown(), []string{}
	for range *steps {
		for range 1 + r.Intn(3) {
			done = append(done, do[r.Intn(len(do))]())
			time.Sleep(time.Duration(r.Intn(4)) * 15 * time.Millisecond)
		}
		if r.Intn(4) == 0 {
			time.Sleep(time.Duration(r.Intn(3)) * 40 * time.Millisecond)
			before := a.seen.Load()
			told := len(a.lines) > 0
			a.looks()
			now := b.shown()
			for end := time.Now().Add(3 * time.Second); now != seen && !told && a.seen.Load() == before; time.Sleep(5 * time.Millisecond) {
				if told = len(a.lines) > 0; time.Now().After(end) {
					t.Fatalf("a look found what was not heard; the last things done: %q\nseen\n%s\nnow\n%s", done[max(0, len(done)-6):], seen, now)
				}
			}
			seen = now
		}
		for {
			now := b.shown()
			within := time.Duration(0)
			if now != seen {
				within = 5 * time.Second
			}
			l, ok := a.next(within)
			if !ok && now != seen {
				t.Fatalf("not told; the last things done: %q\nseen\n%s\nnow\n%s", done[max(0, len(done)-6):], seen, now)
			}
			if !ok {
				break
			}
			if l.Type == "end" {
				t.Fatalf("ended: %+v after %q", l, done[max(0, len(done)-6):])
			}
			a.looks()
			seen = b.shown()
		}
	}
}
