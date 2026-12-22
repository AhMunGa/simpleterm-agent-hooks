package admin

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// A stand-in for the program on Windows: this test binary with a version written behind it,
// which it prints when it is asked for one.
const trailer = "\nst-test-" + "version:"

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		self, _ := os.Executable()
		if b, err := os.ReadFile(self); err == nil {
			if k := bytes.LastIndex(b, []byte(trailer)); k >= 0 && len(b)-k < 64 {
				fmt.Println("simpleterm-hook " + string(b[k+len(trailer):]))
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func program(t *testing.T, v string) []byte {
	t.Helper()
	if !sys.Windows {
		return []byte("#!/bin/sh\necho 'simpleterm-hook " + v + "'\n")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, trailer+v...)
}

type page struct {
	version string
	file    []byte
	sums    string
	asked   []string
}

func (p *page) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	p.asked = append(p.asked, q.Method+" "+q.URL.Path)
	name := prefix + platform() + ext
	switch q.URL.Path {
	case "/releases/latest":
		w.Header().Set("Location", "https://example.invalid/x/releases/tag/v"+p.version)
		w.WriteHeader(302)
	case "/releases/download/v" + p.version + "/SHA256SUMS":
		if p.sums == "" {
			_, _ = fmt.Fprintf(w, "%x  simpleterm-hook-plan9-mips\n%x  %s\n", sha256.Sum256(nil), sha256.Sum256(p.file), name)
			return
		}
		_, _ = io.WriteString(w, p.sums)
	case "/releases/download/v" + p.version + "/" + name:
		_, _ = w.Write(p.file)
	default:
		w.WriteHeader(404)
	}
}

func setup(t *testing.T) (*page, string) {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	p := &page{}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	was := sys.Testing
	t.Cleanup(func() { sys.Testing = was })
	sys.Testing = true
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_RELEASES", srv.URL+"/releases")
	return p, installDir()
}

func inUse(t *testing.T, dir, want string) {
	t.Helper()
	if v, _ := current(dir); v != want {
		t.Errorf("in use: %q, want %q", v, want)
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func TestUpdate(t *testing.T) {
	p, dir := setup(t)
	release := func(v string) { p.version, p.file, p.sums, p.asked = v, program(t, v), "", nil }
	release("0.13.0")
	if err := Update(true); err != nil || sys.IsDir(dir) {
		t.Fatalf("--check: %v, installed: %v", err, sys.IsDir(dir))
	}
	for _, v := range []string{"0.13.0", "0.13.1", "0.14.0"} {
		release(v)
		if err := Update(false); err != nil {
			t.Fatal(v, err)
		}
		inUse(t, dir, v)
	}
	// The one in use and the one before it stay.
	if got := strings.Join(installed(dir), " "); got != "0.14.0 0.13.1" {
		t.Errorf("kept: %s", got)
	}
	release("0.13.9")
	if err := Update(false); err != nil || len(p.asked) != 1 {
		t.Errorf("an older release: %v, asked %v", err, p.asked)
	}
	inUse(t, dir, "0.14.0")

	bad := func(name, why string) {
		t.Helper()
		if err := Update(false); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", name, err)
		}
		inUse(t, dir, "0.14.0")
	}
	release("0.15.0")
	p.sums = fmt.Sprintf("%064x  %s\n", 1, prefix+platform()+ext)
	bad("another SHA-256", "does not match")
	p.sums = "nothing for us\n"
	bad("no program for this system", "no program for")
	release("0.15.0")
	p.file = program(t, "0.9.0")
	bad("a program that says another version", "does not run here")
	p.file = []byte("not a program")
	bad("a file that does not run", "does not run here")
	p.version = "../../x"
	bad("a tag that is no version", "no release")

	if err := Rollback(); err != nil {
		t.Fatal(err)
	}
	inUse(t, dir, "0.13.1")
}

// What was there as a plain file is kept for a way back, and stays in use when the update fails.
func TestUpdateOverAPlainFile(t *testing.T) {
	p, dir := setup(t)
	plain := func() {
		t.Helper()
		_ = os.RemoveAll(dir)
		if err := sys.MkPrivate(filepath.Dir(dir), dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pointer), program(t, "0.12.0"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	plain()
	p.version, p.file = "0.12.1", program(t, "0.12.1")
	if err := Update(false); err != nil {
		t.Fatal(err)
	}
	inUse(t, dir, "0.12.1")
	if err := Rollback(); err != nil {
		t.Fatal(err)
	}
	inUse(t, dir, "0.12.0")

	// The new program runs, but not through the command.
	plain()
	real := runs
	runs = func(file, v string) error {
		if filepath.Base(file) == pointer {
			return errors.New("silent")
		}
		return real(file, v)
	}
	err := Update(false)
	runs = real
	if err == nil {
		t.Error("an update that does not answer: no error")
	}
	inUse(t, dir, "0.12.0")

	// The command cannot be changed.
	plain()
	if err := os.MkdirAll(filepath.Join(dir, "."+pointer+"."+strconv.Itoa(os.Getpid()), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Update(false); err == nil {
		t.Error("no link possible: no error")
	}
	if v, _ := current(dir); v != "0.12.0" {
		t.Errorf("no link possible: %q is in use", v)
	}
}

func TestNewer(t *testing.T) {
	order := []string{"0.9.9", "0.12.0-rc.1", "0.12.0", "0.12.1", "0.100.0", "1.0.0"}
	for i, a := range order {
		for j, b := range order {
			if newer(a, b) != (i > j) {
				t.Errorf("newer(%s, %s) = %v", a, b, newer(a, b))
			}
		}
	}
}

func TestToml(t *testing.T) {
	m := toml(`# comment
top = 1
"quoted key" = 'lit # eral'
[features]
daemon_auto_start = false # why
[marketplaces."simpleterm-agent-hooks"]
ref = "release"
source = { source = "github", repo = "a/b" }
[hooks.state."simpleterm@simpleterm-agent-hooks:x"]
trusted_hash = "sha256:1\"2"
long = """
[not.a.table]
a = 1
"""
list = ["a", # one
  "b]"]
broken = "no end
[[arr]]
x = true
`)
	for k, want := range map[string]string{
		"top": "1", "quoted key": "'lit # eral'", "features.daemon_auto_start": "false", "marketplaces.simpleterm-agent-hooks.ref": `"release"`,
		"marketplaces.simpleterm-agent-hooks.source.repo": `"a/b"`, "arr.x": "true", "not.a.table.a": "",
	} {
		if got := m[strings.ReplaceAll(k, ".", "\x00")]; got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	state := "hooks\x00state\x00simpleterm@simpleterm-agent-hooks:x\x00"
	if v := tomlStr(m[state+"trusted_hash"]); v != `sha256:1"2` {
		t.Errorf("hash %q", v)
	}
	if l := tomlList(m[state+"list"]); len(l) != 2 || l[1] != "b]" {
		t.Errorf("list %q", l)
	}
}

// FuzzToml: no config file makes the reader hang or panic.
func FuzzToml(f *testing.F) {
	for _, s := range []string{"a={b={c=1}}", "a=[", "[", "[[", `a="""`, "a.b.'c'=1", "=", "a={", `"`, "a=1,"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) {
		for _, v := range toml(s) {
			_, _ = tomlStr(v), tomlList(v)
		}
	})
}
