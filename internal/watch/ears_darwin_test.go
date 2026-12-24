package watch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Korean word, and the same as the Finder writes it: each letter by itself.
var (
	whole = string([]rune{0xBE4C, 0xB4DC})
	apart = string([]rune{0x1107, 0x1175, 0x11AF, 0x1103, 0x1173})
)

func TestComposed(t *testing.T) {
	for _, c := range [][2][]rune{
		{{0xAC00, 0x11A8}, {0xAC01}},
		{{0x1100}, {0x1100}},
		{{0x1161}, {0x1161}},
		{{0x1100, 'x', 0x1161}, {0x1100, 'x', 0x1161}},
		{{0xAC01, 0x11A8}, {0xAC01, 0x11A8}},
		{[]rune("/a/" + apart + "/b"), []rune("/a/" + whole + "/b")},
		{[]rune(whole), []rune(whole)},
		{nil, nil},
	} {
		if got := composed(string(c[0])); got != string(c[1]) {
			t.Errorf("%+q becomes %+q, not %+q", string(c[0]), got, string(c[1]))
		}
	}
}

func TestNamesTheFinderWrote(t *testing.T) {
	b := newBox(t)
	b.git("config", "core.precomposeunicode", "true")
	b.write(".gitignore", whole+"/\n")
	b.must(os.Mkdir(b.path(apart), 0o755))
	b.must(os.Mkdir(b.path(apart+"2"), 0o755))
	a := watchBox(t, b.dir)
	a.expect("ready")
	a.silent("in an ignored folder", func() { b.write(apart+"/o.bin", "ignored") })
	a.step(b, "one beside it", func() { b.write(apart+"2/f", "not ignored") })
	a.end()

	// Without that setting git takes the name as the disk has it, and the rule is for another.
	b.git("config", "core.precomposeunicode", "false")
	a = watchBox(t, b.dir)
	a.expect("ready")
	a.step(b, "a rule for the other form", func() { b.write(apart+"/o2.bin", "not ignored") })
}

// The app may name the work tree in another way than the disk does.
func TestAnotherNameOfTheWorkTree(t *testing.T) {
	for on, asked := range map[string]string{apart + "tree": whole + "tree", "Tree": "tREE"} {
		b := newBox(t)
		at := filepath.Join(filepath.Dir(b.dir), on)
		b.must(os.Rename(b.dir, at))
		b.dir = filepath.Join(filepath.Dir(b.dir), asked)
		if _, err := os.Stat(b.dir); err != nil {
			t.Logf("this disk tells %q from %q", on, asked)
			continue
		}
		a := watchBox(t, b.dir)
		a.expect("ready")
		a.step(b, "edit in "+asked, func() { b.must(os.WriteFile(filepath.Join(at, "a.txt"), []byte("changed"), 0o644)) })
		a.step(b, "stage in "+asked, func() { b.git("add", "a.txt") })
	}
}

func TestLearnsAnewWithoutLeavingFilesOpen(t *testing.T) {
	b := newBox(t)
	w, err := begin(t.Context(), b.dir, &teller{w: new(strings.Builder)})
	b.must(err)
	defer w.close()
	files := func() int {
		es, _ := os.ReadDir("/dev/fd")
		return len(es)
	}
	before := files()
	for range 20 {
		b.must(w.open())
	}
	// The system closes its own a little later.
	for ended := time.Now(); files() > before+3; time.Sleep(20 * time.Millisecond) {
		if time.Since(ended) > patient {
			t.Fatalf("%d files are open, %d were", files(), before)
		}
	}
}
