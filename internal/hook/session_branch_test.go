package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

func TestGitBranch(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) string {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Normal repo + nested subdirectory.
	repo := filepath.Join(root, "repo")
	write("repo/.git/HEAD", "ref: refs/heads/feat/past-talks\n")
	sub := filepath.Join(repo, "a", "b", "c")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := gitBranch(repo); got != "feat/past-talks" {
		t.Errorf("repo root: got %q, want %q", got, "feat/past-talks")
	}
	if got := gitBranch(sub); got != "feat/past-talks" {
		t.Errorf("repo subdir: got %q, want %q", got, "feat/past-talks")
	}

	// Detached HEAD returns "".
	write("detached/.git/HEAD", "0123456789abcdef0123456789abcdef01234567\n")
	if got := gitBranch(filepath.Join(root, "detached")); got != "" {
		t.Errorf("detached HEAD: got %q, want empty", got)
	}

	// Reftable stub ".invalid" and literal "HEAD" return "".
	write("reftable/.git/HEAD", "ref: refs/heads/.invalid\n")
	if got := gitBranch(filepath.Join(root, "reftable")); got != "" {
		t.Errorf("reftable stub: got %q, want empty", got)
	}
	write("headname/.git/HEAD", "ref: refs/heads/HEAD\n")
	if got := gitBranch(filepath.Join(root, "headname")); got != "" {
		t.Errorf("HEAD name: got %q, want empty", got)
	}

	// Worktree with absolute gitdir:.
	wtGit := filepath.Join(root, "main.git", "worktrees", "wt1")
	write("main.git/worktrees/wt1/HEAD", "ref: refs/heads/fix/usage-ask\r\n")
	write("wt1/.git", "gitdir: "+filepath.ToSlash(wtGit)+"\r\n")
	if got := gitBranch(filepath.Join(root, "wt1")); got != "fix/usage-ask" {
		t.Errorf("abs worktree: got %q, want %q", got, "fix/usage-ask")
	}

	// Submodule with relative gitdir:.
	write("parent/.git/modules/sub/HEAD", "ref: refs/heads/main\n")
	write("parent/sub/.git", "gitdir: ../.git/modules/sub\n")
	if got := gitBranch(filepath.Join(root, "parent", "sub")); got != "main" {
		t.Errorf("rel submodule: got %q, want %q", got, "main")
	}

	// Non-git directory returns "".
	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := gitBranch(plain); got != "" {
		t.Errorf("non-git dir: got %q, want empty", got)
	}

	// Over-long branch (>255 bytes) or whitespace rejected.
	write("long/.git/HEAD", "ref: refs/heads/"+strings.Repeat("a", 256)+"\n")
	if got := gitBranch(filepath.Join(root, "long")); got != "" {
		t.Errorf("over-long branch: got %q, want empty", got)
	}
	write("space/.git/HEAD", "ref: refs/heads/bad name\n")
	if got := gitBranch(filepath.Join(root, "space")); got != "" {
		t.Errorf("branch with space: got %q, want empty", got)
	}
	write("badutf8/.git/HEAD", "ref: refs/heads/feat/\xff\xfe\n")
	if got := gitBranch(filepath.Join(root, "badutf8")); got != "" {
		t.Errorf("invalid utf-8 branch: got %q, want empty", got)
	}
	write("ctrl/.git/HEAD", "ref: refs/heads/feat/\u0085x\n")
	if got := gitBranch(filepath.Join(root, "ctrl")); got != "" {
		t.Errorf("C1 control branch: got %q, want empty", got)
	}
}

func TestSessionWriteBranch(t *testing.T) {
	askHome(t)
	wasOrigin := origin
	t.Cleanup(func() { origin = wasOrigin })
	origin = func(*Hook) tabid.Origin { return tabid.Origin{} }
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	headPath := filepath.Join(repo, ".git", "HEAD")
	if err := os.MkdirAll(filepath.Dir(headPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/feat/br-field\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	readRec := func(h *Hook) map[string]any {
		t.Helper()
		b, err := os.ReadFile(h.sessFile() + ".json")
		if err != nil {
			t.Fatalf("read session record: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("unmarshal %q: %v", string(b), err)
		}
		return m
	}

	makeHook := func(dir string, ev event) *Hook {
		h := New("opencode", "serve")
		h.Ev = ev
		h.RawSid = "oc-session-1"
		h.Sid = sidKey(h.RawSid)
		h.Now = 1793232000
		if dir != "" {
			h.DirV = jsonx.TextAll(dir)
		}
		h.OC.Claims = "one"
		return h
	}

	// Records branch for an OpenCode session in a Git repo.
	h := makeHook(repo, evPrompt)
	h.sessWrite("running", "hello")
	rec := readRec(h)
	if rec["br"] != "feat/br-field" {
		t.Fatalf("first write: br=%v, want feat/br-field", rec["br"])
	}

	// Event without a folder preserves the previously recorded branch.
	h2 := makeHook("", evStop)
	h2.sessWrite("idle", "")
	rec = readRec(h2)
	if rec["br"] != "feat/br-field" {
		t.Fatalf("missing dir preserve: br=%v, want feat/br-field", rec["br"])
	}

	// Switching branches updates "br" on the next write.
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h3 := makeHook(repo, evStop)
	h3.sessWrite("idle", "")
	rec = readRec(h3)
	if rec["br"] != "main" {
		t.Fatalf("after switch: br=%v, want main", rec["br"])
	}

	// Detached HEAD drops "br" rather than leaving a stale branch.
	if err := os.WriteFile(headPath, []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h4 := makeHook(repo, evStop)
	h4.sessWrite("idle", "")
	rec = readRec(h4)
	if _, ok := rec["br"]; ok {
		t.Fatalf("detached HEAD: expected br omitted, got %v", rec["br"])
	}
}
