package setup

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// record is ~/.simpleterm/setup.json: whether SimpleTerm is on here, and what setup put where. A file at
// one of our paths is ours when the record says so and it still has that sum, or, without a record of
// it, when it is to the byte what is built in. Any other is its user's: it is not written over and not
// deleted, and the agent is told of as not-ours. A word in a file says nothing (a hook of the user's
// own may well call simpleterm notify).
//
// setup is run by more than one: a shell where CLAUDE_CONFIG_DIR names a folder, and the app's
// connection, where nothing does. The record is how each finds what the other put there.
type record struct {
	V      int       `json:"v"`
	On     *bool     `json:"on,omitempty"` // nil: nobody has been asked
	Places []*placed `json:"places,omitempty"`
}

// placed is what is ours in one folder of an agent's.
type placed struct {
	Agent string `json:"agent"`
	// Dir is the agent's own folder: in the file ~/… when it is below the home, so that the record of a
	// home that was moved or copied speaks of that one and not of the other.
	Dir string `json:"dir"`
	// Files: a path below Dir and the SHA-256 of what was put there. While a run changes a file it has
	// the sum before too, so that a run that broke off leaves nothing that is taken for another's.
	Files map[string][]string `json:"files,omitempty"`
	// Made: the folders below Dir that setup made, as long as they are there.
	Made []string `json:"made,omitempty"`
	// Approved: the hooks that Codex said last it runs (codex.digest).
	Approved string `json:"approved,omitempty"`
	// Put: a run ended with all of ours there (takenOut).
	Put bool `json:"put,omitempty"`
	// Out: remove --agent took ours out of this place alone (takenOut).
	Out bool `json:"out,omitempty"`
	// Off: ours was turned off in Codex when remove took it out, and its setting with it (codex.forget).
	Off bool `json:"off,omitempty"`
}

func (h *host) recordPath() string { return filepath.Join(h.st, "setup.json") }

// load reads the record; none, or one that is not one, is an empty record.
func (h *host) load() record {
	t, _, _ := read(h.recordPath())
	r := record{}
	if json.Unmarshal([]byte(t), &r) != nil || r.V != 1 {
		r = record{}
	}
	r.V = 1
	r.Places = slices.DeleteFunc(r.Places, func(p *placed) bool { return p == nil || byName(p.Agent) == nil })
	// (A damaged record names nothing outside the agent's folder.)
	for _, p := range r.Places {
		if rel, ok := strings.CutPrefix(p.Dir, "~/"); ok {
			p.Dir = h.in(filepath.FromSlash(rel))
		}
		maps.DeleteFunc(p.Files, func(rel string, _ []string) bool { return !filepath.IsLocal(filepath.FromSlash(rel)) })
		p.Made = slices.DeleteFunc(p.Made, func(rel string) bool { return !filepath.IsLocal(filepath.FromSlash(rel)) })
	}
	r.Places = slices.DeleteFunc(r.Places, func(p *placed) bool { return !filepath.IsAbs(p.Dir) })
	return r
}

// save writes the record when it says something else than what is there.
func (h *host) save() error {
	r := h.rec
	r.Places = nil
	for _, p := range h.rec.Places {
		w := *p
		if rel, err := filepath.Rel(h.home, p.Dir); err == nil && filepath.IsLocal(rel) {
			w.Dir = "~/" + filepath.ToSlash(rel)
		}
		r.Places = append(r.Places, &w)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if t, _, _ := read(h.recordPath()); t == string(b) {
		return nil
	}
	_, err = sys.Save(h.recordPath(), b, sys.SaveOpts{Mode: 0o600})
	return err
}

// turn remembers that SimpleTerm is on here, or off.
func (h *host) turn(on bool) error {
	h.rec.On = &on
	return h.save()
}

// place is an agent in one of its folders.
type place struct {
	agent
	h   *host
	dir string
	rec *placed
}

// place is agent a in folder dir, with what the record has of it.
func (h *host) place(a agent, dir string) *place {
	for _, r := range h.rec.Places {
		if r.Agent == a.app() && samePath(r.Dir, dir) {
			return &place{a, h, r.Dir, r}
		}
	}
	return &place{a, h, dir, &placed{Agent: a.app(), Dir: dir}}
}

// keep puts a place's part into the record.
func (p *place) keep() {
	if !slices.Contains(p.h.rec.Places, p.rec) {
		p.h.rec.Places = append(p.h.rec.Places, p.rec)
	}
}

// places are the folders of an agent: the one that this process's environment names, when the agent is
// there or all says so, and the ones where the record has something, as long as they are there.
func (h *host) places(a agent, all bool) (out []*place) {
	now := h.place(a, a.dir(h))
	if all || a.found(h) || slices.Contains(h.rec.Places, now.rec) && (sys.IsDir(now.dir) || h.isOn() && now.rec.Out) {
		out = append(out, now)
	}
	for _, r := range h.rec.Places {
		if r.Agent == a.app() && r != now.rec && sys.IsDir(r.Dir) {
			out = append(out, &place{a, h, r.Dir, r})
		}
	}
	return out
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, e1 := os.Stat(a)
	y, e2 := os.Stat(b)
	return e1 == nil && e2 == nil && os.SameFile(x, y)
}

func (p *place) at(rel string) string { return filepath.Join(p.dir, filepath.FromSlash(rel)) }

// What is at one of our paths.
type whose int

const (
	none   whose = iota
	same         // what is built in
	mine         // ours, in another form: of a version before
	theirs       // its user's
)

// see tells what is at the path of f. link: through a link, which its user made: it is never changed or
// removed.
func (p *place) see(f file) (what whose, link bool, err error) {
	at := p.at(f.path)
	if st, err := os.Lstat(at); err == nil {
		link = st.Mode()&os.ModeSymlink != 0
	}
	t, there, err := read(at)
	switch {
	case err != nil:
		return theirs, link, err
	case !there:
		return none, link, nil
	case t == f.text:
		return same, link, nil
	case !link && (slices.Contains(p.rec.Files[f.path], wire.Sha256(t)) || p.wasOurs(f.path, t)):
		return mine, link, nil
	}
	return theirs, link, nil
}

// all are the files that are to be there, and those that a version before put there and this one has not.
func (p *place) all() []file {
	out := slices.Clone(p.files())
	for rel := range p.rec.Files {
		if !slices.ContainsFunc(out, func(f file) bool { return f.path == rel }) {
			out = append(out, file{path: rel})
		}
	}
	return out
}

// holds tells what is in the folder with our name: files of ours, and others. Empty folders say nothing,
// nor does what a run that was killed left, nor macOS's own file.
func (p *place) holds() (ours, others bool) {
	root := p.folder()
	files := p.all()
	_ = fs.WalkDir(os.DirFS(p.at(root)), ".", func(rel string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() == ".DS_Store" {
			return nil
		}
		at := root + "/" + rel
		k := slices.IndexFunc(files, func(f file) bool { return f.path == at || leftOf(f.path, at) })
		if k >= 0 && files[k].path == at {
			if what, _, _ := p.see(files[k]); what == same || what == mine {
				ours = true
				return nil
			}
		}
		others = others || k < 0 || files[k].path == at
		return nil
	})
	return ours, others
}

// foreign: the folder with our name is its user's own (a skill called simpleterm, a link of theirs):
// it was not made by setup, and holds something, and nothing of ours.
func (p *place) foreign() bool {
	if p.folder() == "" || slices.Contains(p.rec.Made, p.folder()) {
		return false
	}
	ours, others := p.holds()
	return others && !ours
}

// adopt has the folder with our name count as made by setup where the record was lost, or came without
// the agent's folder: it holds our files, and no other.
func (p *place) adopt() {
	root := p.folder()
	if st, err := os.Lstat(p.at(root)); root == "" || err != nil || !st.IsDir() || slices.Contains(p.rec.Made, root) {
		return
	}
	if ours, others := p.holds(); !ours || others {
		return
	}
	for _, f := range p.files() {
		for d := parent(f.path); len(d) >= len(root); d = parent(d) {
			if sys.IsDir(p.at(d)) && !slices.Contains(p.rec.Made, d) {
				p.rec.Made = append(p.rec.Made, d)
			}
		}
	}
}

// leftOf: the file at rel is the new one that a run was to put in the place of path when it was killed
// (sys.Save names it so).
func leftOf(path, rel string) bool {
	return parent(path) == parent(rel) && strings.HasPrefix(rel[strings.LastIndexByte(rel, '/')+1:], "."+path[strings.LastIndexByte(path, '/')+1:]+".tmp")
}

// sweep removes those. One run at a time writes there (hold), so none of them is still to be used.
func sweep(dir string, files []file) {
	for _, f := range files {
		in := filepath.Join(dir, filepath.FromSlash(parent(f.path)))
		es, _ := os.ReadDir(in)
		for _, e := range es {
			if leftOf(f.path, strings.TrimPrefix(parent(f.path)+"/"+e.Name(), "./")) && !e.IsDir() {
				_ = os.Remove(filepath.Join(in, e.Name()))
			}
		}
	}
}

// takenOut: all of ours was there, and none of it is, though the agent's folder is: its user took it out, by the
// agent's own command or by hand. It stays so until they turn SimpleTerm on again (Run). A run that broke off
// did not put all of it there. An agent whose folder a run found gone is forgotten, and one that comes back is new.
// Where every hook is off in the agent too, that counts: setup could not bring ours back there.
func (p *place) takenOut() bool {
	return p.h.isOn() && (p.rec.Put || p.rec.Out) && p.gone(p) && p.off(p) != allOff
}

// standing is how one place is.
type standing struct {
	state string
	why   error
	some  bool // something of ours is there
}

// look tells how a place is, with reads alone.
func (p *place) look() standing {
	if p.takenOut() {
		return standing{state: Off, why: errTakenOut}
	}
	out := standing{state: Missing}
	fit, files := 0, p.all()
	for _, f := range files {
		what, _, err := p.see(f)
		switch {
		case err != nil:
			return standing{state: Unknown, why: err}
		case what == same && f.text != "":
			fit++
			out.some = true
		case what == same, what == mine:
			out.some = true
		case what == theirs:
			out.why = errNotOurs
		case f.text == "":
			fit++ // one of a version before that is gone, as it should be
		}
	}
	if p.foreign() {
		out.why = errNotOurs
	}
	registered, part, err := p.registered(p)
	told := errors.Is(err, errNotOurs) || errors.Is(err, errApproval) || errors.Is(err, errNoCommand)
	if err != nil && !told {
		return standing{state: Unknown, why: err}
	}
	out.some = out.some || part
	old := samePath(p.dir, p.agent.dir(p.h)) && len(p.old(p.h)) > 0
	switch {
	case told:
		out.why = err
	case fit == len(files) && registered && !old:
		out.state = On
	case old:
		out.state, out.why = Half, errOldPlugin
	}
	if out.state == Missing && out.some {
		out.state = Half
		if out.why == nil {
			out.why = errIncomplete
		}
	}
	if out.some || p.h.isOn() {
		switch p.off(p) {
		case allOff:
			out.state, out.why = Off, nil
		case partOff:
			if out.state == On {
				out.why = errPartOff
			}
		}
	}
	if sw := p.h.rec.On; sw != nil && !*sw && out.some && out.state != Unknown {
		// Turned off here, and the agent kept ours.
		if out.state = Half; out.why == nil || errors.Is(out.why, errPartOff) {
			out.why = errIncomplete
		}
	}
	return out
}

// put writes the files that are not as they should be, the one that makes the agent read the others
// last, has the agent register them where it must, and then takes away what a version before left.
// Where its user turned ours off in the agent nothing is written or asked.
func (p *place) put() error {
	if p.off(p) == allOff {
		return nil
	}
	sweep(p.dir, p.all())
	if p.foreign() {
		return errNotOurs
	}
	p.adopt()
	p.rec.Out = false
	p.rec.Put = p.rec.Put && p.look().state == On
	var write []file
	for _, f := range p.files() {
		what, link, err := p.see(f)
		switch {
		case err != nil:
			return err
		case what == theirs:
			return errNotOurs
		case what == same && link:
			continue
		case what != same:
			write = append(write, f)
		}
		p.note(f, what)
	}
	for _, f := range write {
		for d := parent(f.path); d != "."; d = parent(d) {
			if _, err := os.Lstat(p.at(d)); errors.Is(err, fs.ErrNotExist) && !slices.Contains(p.rec.Made, d) {
				p.rec.Made = append(p.rec.Made, d)
			}
		}
	}
	if !sys.IsDir(p.dir) && !slices.Contains(p.rec.Made, ".") {
		p.rec.Made = append(p.rec.Made, ".")
	}
	p.keep()
	if err := p.h.save(); err != nil {
		return err
	}
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return err
	}
	for _, f := range write {
		if err := os.MkdirAll(filepath.Dir(p.at(f.path)), 0o700); err != nil {
			return err
		}
		if _, err := saveFile(p.at(f.path), []byte(f.text), sys.SaveOpts{Mode: 0o600}); err != nil {
			return err
		}
		p.rec.Files[f.path] = []string{wire.Sha256(f.text)}
	}
	if err := p.register(p); err != nil {
		return err
	}
	if err := p.h.takeOldOf(p); err != nil {
		return err
	}
	for _, f := range p.all() {
		if f.text == "" {
			if err := p.drop(f); err != nil {
				return err
			}
		}
	}
	p.rec.Put = true
	p.rec.Out = false
	return p.h.save()
}

// saveFile writes a file of ours. A variable: a test looks what the record says by then.
var saveFile = sys.Save

// note has the record know what is to be at f's path, and what of ours is there now.
func (p *place) note(f file, what whose) {
	sums := []string{}
	if what == mine {
		t, _, _ := read(p.at(f.path))
		sums = append(sums, wire.Sha256(t))
	}
	if p.rec.Files == nil {
		p.rec.Files = map[string][]string{}
	}
	p.rec.Files[f.path] = append(sums, wire.Sha256(f.text))
}

// drop removes a file that is ours, and forgets it.
func (p *place) drop(f file) error {
	what, link, err := p.see(f)
	if err != nil {
		return err
	}
	if (what == same || what == mine) && !link {
		if err := sys.Remove(p.at(f.path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	delete(p.rec.Files, f.path)
	return nil
}

// take has the agent forget ours and removes the files, never one that is not ours, and the folders
// that setup made, once they are empty. What could not be taken away stays in the record.
func (p *place) take() error {
	sweep(p.dir, p.all())
	p.adopt() // (~/.simpleterm was deleted by hand, and the record with it)
	p.rec.Put = false
	p.rec.Out = false
	err := p.forget(p)
	for _, f := range slices.Backward(p.all()) {
		err = errors.Join(err, p.drop(f))
	}
	// The deepest first. One that holds anything else stays, and on record: it is still not one that its
	// user made, and the next setup goes there.
	slices.SortFunc(p.rec.Made, func(x, y string) int { return len(y) - len(x) })
	open := p.reads(p)
	p.rec.Made = slices.DeleteFunc(p.rec.Made, func(d string) bool {
		if open && d == p.folder() {
			return false
		}
		_ = os.Remove(p.at(d))
		_, err := os.Lstat(p.at(d))
		return errors.Is(err, fs.ErrNotExist)
	})
	if err == nil && len(p.rec.Files) == 0 && len(p.rec.Made) == 0 && !p.rec.Off {
		p.h.rec.Places = slices.DeleteFunc(p.h.rec.Places, func(r *placed) bool { return r == p.rec })
	}
	return err
}

func parent(rel string) string {
	if k := strings.LastIndexByte(rel, '/'); k > 0 {
		return rel[:k]
	}
	return "."
}
