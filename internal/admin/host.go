package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The app's commands for the files under ~/.simpleterm (README.md, "Admin commands"): one SSH
// exec channel reads and changes them all, so the app needs no SFTP. Each command that changes a
// file reads one JSON object on standard input (a secret never goes on the command line) and each
// prints one JSON object on standard output: {"v":1,"ok":true,...}, or {"v":1,"ok":false,"error":
// "<code>",...} with exit 1. Nothing here prints or logs a link's secret, enc or mac.

// Caps are what this program offers the app besides its hooks (version --json), so that the app
// asks by capability, never by comparing versions: admin-v1 is the frame above, the others name
// their commands (link: link put, set and rm).
var Caps = []string{"admin-v1", "state", "link", "conf", "alerts", "reinstall", "setup"}

// VersionJSON is the answer of version --json.
func VersionJSON() string {
	return usage.JSON(struct {
		V       int      `json:"v"`
		Version string   `json:"version"`
		Caps    []string `json:"caps"`
	}{1, version.Version, Caps})
}

// The limits of what the commands take.
const (
	maxInput  = 256 << 10 // a request: a settings file of maxConf in base64 and more
	maxConf   = 65536     // agent-hook.conf, session-alerts (if/hook-conf-file#read-only)
	maxLink   = 4096      // a link file (if/link-files#bytes)
	maxLinkLn = 512
	maxMarks  = 4096 // reinstall (if/link-files#reinstall-mark)
	maxIDs    = 64   // link rm
	lockWait  = 2 * time.Second
)

// Reply is the answer of an admin command: Body's fields beside v, ok and, when it failed, error.
type Reply struct {
	Err  string
	Body map[string]any
}

// OK tells whether the command did what it was asked.
func (r Reply) OK() bool { return r.Err == "" }

// JSON is the answer's line.
func (r Reply) JSON() string {
	m := map[string]any{"v": 1, "ok": r.OK()}
	for k, v := range r.Body {
		m[k] = v
	}
	if !r.OK() {
		m["error"] = r.Err
	}
	return usage.JSON(m)
}

func done(body map[string]any) Reply { return Reply{Body: body} }

func refuse(code string, kv ...any) Reply {
	r := Reply{Err: code, Body: map[string]any{}}
	for k := 0; k+1 < len(kv); k += 2 {
		r.Body[kv[k].(string)] = kv[k+1]
	}
	return r
}

// fileError is the reply for what sys.Target or a write refused at path.
func fileError(err error, path string) Reply {
	p := tilde(path)
	switch {
	case errors.Is(err, sys.ErrSymlink):
		return refuse("symlink", "path", p)
	case errors.Is(err, sys.ErrDangling):
		return refuse("dangling", "path", p)
	case errors.Is(err, sys.ErrNotFile):
		return refuse("not-a-file", "path", p)
	case errors.Is(err, sys.ErrNotOwn):
		return refuse("not-own", "path", p)
	case errors.Is(err, sys.ErrBusy):
		return refuse("busy", "path", p)
	}
	return refuse("io", "path", p, "detail", ioWhy(err))
}

// ioWhy names an error without its text, which may hold a path of another user's.
func ioWhy(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrNotExist):
		return "not-found"
	case errors.Is(err, fs.ErrExist):
		return "exists"
	}
	return "failed"
}

// request reads the one JSON object on standard input into v. Its "v", when given, must be 1.
func request(in io.Reader, v any) (Reply, bool) {
	b, err := io.ReadAll(io.LimitReader(in, maxInput+1))
	switch {
	case err != nil:
		return refuse("io", "detail", "stdin"), false
	case len(b) > maxInput:
		return refuse("too-large", "field", "stdin"), false
	}
	var head struct {
		V *json.RawMessage `json:"v"`
	}
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' || json.Unmarshal(t, &head) != nil {
		return refuse("bad-json"), false
	}
	if head.V != nil && string(*head.V) != "1" {
		return refuse("bad-request", "field", "v"), false
	}
	if json.Unmarshal(b, v) != nil {
		return refuse("bad-request"), false
	}
	return Reply{}, true
}

// stDir is ~/.simpleterm, "" without a home folder.
func stDir() string {
	h := sys.Home()
	if h == "" {
		return ""
	}
	return filepath.Join(h, ".simpleterm")
}

// setUp is ~/.simpleterm when it is there: the app's files are written only then
// (if/link-files#layout), but by setup and link put.
func setUp() (string, Reply, bool) {
	d := stDir()
	if d == "" {
		return "", refuse("no-home"), false
	}
	if !sys.IsDir(d) {
		return "", refuse("not-set-up", "path", tilde(d)), false
	}
	return d, Reply{}, true
}

// lock takes the lock of the writers of the app's files (hook.WriteLock).
func lock(dir string) (func(), Reply, bool) {
	if err := sys.MkPrivate(filepath.Join(dir, "run")); err != nil {
		return func() {}, fileError(err, filepath.Join(dir, "run")), false
	}
	unlock, err := sys.Lock(hook.WriteLock(dir), lockWait)
	if err != nil {
		return unlock, fileError(err, hook.WriteLock(dir)), false
	}
	return unlock, Reply{}, true
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// File is what state says of one of the app's files: its bytes as they are (base64, so a
// comment in another code page survives), and its SHA-256, which a set names as expect.
type File struct {
	Exists  bool   `json:"exists"`
	Symlink bool   `json:"symlink,omitempty"` // the path is a symbolic link: the rest is of the file it names
	Error   string `json:"error,omitempty"`   // it cannot be read: dangling, not-a-file, not-own, io
	Size    int64  `json:"size"`
	Mode    string `json:"mode,omitempty"` // its permission bits, 0600 (Windows: what Go reports)
	Data    string `json:"data"`           // base64 of its first bytes, at most the file's limit
	Cut     bool   `json:"cut,omitempty"`  // it is longer than its limit: it is not set here
	SHA256  string `json:"sha256,omitempty"`
}

// readFile reads one of the app's files (links followed), at most limit bytes.
func readFile(path string, limit int64) (File, []byte) {
	var f File
	lst, err := os.Lstat(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			f.Exists, f.Error = true, "io"
		}
		return f, nil
	}
	f.Exists, f.Symlink = true, lst.Mode()&os.ModeSymlink != 0
	target, st, err := sys.Target(path, true)
	if err != nil {
		f.Error = fileError(err, path).Err
		return f, nil
	}
	b, err := readAll(target, limit)
	if err != nil {
		f.Error = "io"
		return f, nil
	}
	f.Size, f.Mode = st.Size(), modeText(st.Mode().Perm())
	if int64(len(b)) > limit {
		f.Cut, b = true, b[:limit]
	} else {
		f.SHA256 = digest(b)
	}
	f.Data = base64.StdEncoding.EncodeToString(b)
	return f, b
}

func modeText(m os.FileMode) string {
	const digits = "01234567"
	return string([]byte{'0', digits[m>>6&7], digits[m>>3&7], digits[m&7]})
}

// readAll is up to limit+1 bytes of a file.
func readAll(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// --- state ----------------------------------------------------------------------------------

// Group is the host group file (if/link-files#group-file).
type Group struct {
	State string `json:"state"` // ok, absent, invalid or unreadable
	ID    string `json:"id,omitempty"`
}

// LinkState is one link file, without its secret, enc and mac, its label or device name.
type LinkState struct {
	ID            string `json:"id"`
	State         string `json:"state"`          // ok, revoked or invalid
	Why           string `json:"why,omitempty"`  // invalid: version, fields, relay, too-large, symlink-target, unreadable
	Kind          string `json:"kind,omitempty"` // relay or tunnel
	TunnelRouting bool   `json:"tunnelRouting,omitempty"`
	Relay         string `json:"relay,omitempty"`
	Symlink       bool   `json:"symlink,omitempty"`
	Private       bool   `json:"private"` // the user's alone (mode 600 on Unix)
}

// State is the answer of state: what the app reads of this host at connect, in one call.
type State struct {
	V         int               `json:"v"`
	OK        bool              `json:"ok"`
	Version   string            `json:"version"`
	Caps      []string          `json:"caps"`
	OS        string            `json:"os"`
	Binary    string            `json:"binary"` // the version that ~/.simpleterm/bin/simpleterm-hook runs, "" none
	Dir       bool              `json:"dir"`    // ~/.simpleterm is there
	Private   bool              `json:"private"`
	Source    bool              `json:"source"`
	Agents    []Agent           `json:"agents"`
	Group     Group             `json:"group"`
	Reinstall File              `json:"reinstall"`
	Conf      File              `json:"conf"`
	Values    map[string]string `json:"values"`   // agent-hook.conf's keys that have a line, the value as read
	Settings  map[string]any    `json:"settings"` // agent-hook.conf as the hooks take it
	Alerts    File              `json:"alerts"`
	Links     []LinkState       `json:"links"`
}

// HostState reads what the app needs at connect: what scan says, and the app's files.
func HostState() State {
	s := ScanHost()
	out := State{V: 1, OK: true, Version: version.Version, Caps: Caps, OS: platform(), Source: s.Source, Agents: s.Agents,
		Settings: s.Conf, Values: map[string]string{}, Links: []LinkState{}}
	out.Binary, _ = current(installDir())
	d := stDir()
	if d == "" {
		return out
	}
	if st, err := os.Stat(d); err == nil && st.IsDir() {
		out.Dir, out.Private = true, sys.Private(st)
	}
	out.Group = readGroup(filepath.Join(d, "group"))
	out.Reinstall, _ = readFile(filepath.Join(d, "reinstall"), maxMarks)
	var conf []byte
	out.Conf, conf = readFile(filepath.Join(d, "agent-hook.conf"), maxConf)
	out.Values = hook.ConfValues(string(conf))
	out.Alerts, _ = readFile(filepath.Join(d, "session-alerts"), maxConf)
	out.Links = linkStates(filepath.Join(d, "links"), filepath.Join(d, "run"))
	return out
}

func readGroup(path string) Group {
	f, b := readFile(path, 64)
	switch {
	case !f.Exists:
		return Group{State: "absent"}
	case f.Error != "":
		return Group{State: "unreadable"}
	}
	if id := strings.TrimSpace(string(b)); !f.Cut && wire.IsHex(id, 32) {
		return Group{State: "ok", ID: id}
	}
	return Group{State: "invalid"}
}

func linkStates(dir, runDir string) []LinkState {
	out := []LinkState{}
	es, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok || !wire.IsHex(id, 32) || len(out) >= 256 {
			continue
		}
		p := filepath.Join(dir, e.Name())
		s := LinkState{ID: id, State: "invalid", Symlink: e.Type()&os.ModeSymlink != 0}
		target, st, err := sys.Target(p, true)
		if err != nil {
			s.Why = "symlink-target"
			if !s.Symlink {
				s.Why = "unreadable"
			}
			out = append(out, s)
			continue
		}
		s.Private = sys.Private(st)
		b, err := readAll(target, maxLink)
		switch {
		case err != nil:
			s.Why = "unreadable"
		case len(b) > maxLink:
			s.Why = "too-large"
		}
		if s.Why != "" {
			out = append(out, s)
			continue
		}
		l, why := links.Parse(p, string(b))
		if l == nil {
			s.Why = why
			out = append(out, s)
			continue
		}
		s.State, s.Kind, s.TunnelRouting, s.Relay = "ok", "relay", l.TunnelRouting, l.URL
		if l.Tunnel {
			s.Kind = "tunnel"
		}
		if l.ID != id {
			s.State, s.Why = "invalid", "fields"
		} else if _, err := os.Stat(links.Revoked(runDir, id)); err == nil {
			s.State = "revoked"
		}
		out = append(out, s)
	}
	return out
}

// --- setup ----------------------------------------------------------------------------------

// Setup makes what the app's other files need: ~/.simpleterm (mode 700; an existing one is made
// 700 too, as every hook run does), the host group file when it holds no group id, and
// session-alerts, header alone, when there is none (if/session-alerts-file#presence).
func Setup() Reply {
	d := stDir()
	if d == "" {
		return refuse("no-home")
	}
	made := map[string]bool{"dir": false, "group": false, "alerts": false}
	if _, err := os.Stat(d); errors.Is(err, fs.ErrNotExist) {
		made["dir"] = true
	}
	if st, err := os.Stat(d); err == nil && !st.IsDir() {
		return refuse("not-a-file", "path", tilde(d))
	} else if err == nil && !sys.Own(st) {
		return refuse("not-own", "path", tilde(d))
	}
	if err := sys.MkPrivate(d); err != nil {
		return fileError(err, d)
	}
	unlock, r, ok := lock(d)
	defer unlock()
	if !ok {
		return r
	}
	gp := filepath.Join(d, "group")
	g := readGroup(gp)
	if g.State != "ok" {
		if _, err := sys.Save(gp, []byte(wire.RandHex(16)+"\n"), sys.SaveOpts{Mode: 0o600, Keep: true, Follow: true}); err != nil {
			return fileError(err, gp)
		}
		if g = readGroup(gp); g.State != "ok" {
			return refuse("verify-failed", "path", tilde(gp))
		}
		made["group"] = true
	}
	ap := filepath.Join(d, "session-alerts")
	if _, err := os.Lstat(ap); errors.Is(err, fs.ErrNotExist) {
		made["alerts"] = sys.Claim(ap, "v=1\n")
	}
	return done(map[string]any{"created": made, "group": g.ID})
}

// --- links ----------------------------------------------------------------------------------

// linkDir is ~/.simpleterm/links made (mode 700) where a link file may be written: never
// through a symbolic link, never another user's folder.
func linkDir(d string) (string, Reply, bool) {
	ld := filepath.Join(d, "links")
	st, err := os.Lstat(ld)
	switch {
	case err == nil && st.Mode()&os.ModeSymlink != 0:
		return "", refuse("symlink", "path", tilde(ld)), false
	case err == nil && !st.IsDir():
		return "", refuse("not-a-file", "path", tilde(ld)), false
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", fileError(err, ld), false
	}
	if err := sys.MkPrivate(d, ld); err != nil {
		return "", fileError(err, ld), false
	}
	if st, err = os.Stat(ld); err != nil || !sys.Private(st) {
		return "", refuse("not-own", "path", tilde(ld)), false
	}
	return ld, Reply{}, true
}

// linkText says what is wrong with the text of a link file for linkId: "" when it is one the
// hooks read, as the app writes it (if/link-files#bytes).
func linkText(id, conf string) string {
	switch {
	case len(conf) > maxLink:
		return "too-large"
	case !utf8.ValidString(conf) || strings.ContainsAny(conf, "\r\x00"):
		return "encoding"
	case !strings.HasSuffix(conf, "\n"):
		return "final-lf"
	}
	for _, l := range strings.Split(conf, "\n") {
		if len(l) > maxLinkLn {
			return "line"
		}
	}
	l, why := links.Parse("", conf)
	switch {
	case l == nil:
		return why
	case l.ID != id:
		return "link"
	}
	return ""
}

// LinkPut writes a link file from {"linkId": "<32 hex>", "conf": "<its text>"} on standard input:
// mode 600 in ~/.simpleterm/links (mode 700, made with ~/.simpleterm when needed), through a new
// file and a rename, then read back. A symbolic link at its path is refused, not replaced.
func LinkPut(in io.Reader) Reply {
	var req struct {
		LinkID *string `json:"linkId"`
		Conf   *string `json:"conf"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	switch {
	case req.LinkID == nil || !wire.IsHex(*req.LinkID, 32):
		return refuse("invalid-linkId")
	case req.Conf == nil:
		return refuse("bad-request", "field", "conf")
	}
	id, conf := *req.LinkID, *req.Conf
	if why := linkText(id, conf); why != "" {
		return refuse("invalid-conf", "why", why)
	}
	d := stDir()
	if d == "" {
		return refuse("no-home")
	}
	ld, r, ok := linkDir(d)
	if !ok {
		return r
	}
	p := filepath.Join(ld, id+".conf")
	if _, err := sys.Save(p, []byte(conf), sys.SaveOpts{Mode: 0o600}); err != nil {
		return fileError(err, p)
	}
	if b, err := readAll(p, maxLink); err != nil || string(b) != conf {
		return refuse("verify-failed", "path", tilde(p))
	}
	return done(map[string]any{"linkId": id})
}

// LinkSet changes the tunnel_routing line of a link file that is there, the only line the app
// changes after writing one: {"linkId", "tunnelRouting": true or false}. The line is dropped
// wherever it is and, for true, added last (tunnel_routing=1). The file is mode 600, as every
// link file: it holds the link's keys. It must be the link file of linkId (v=1, link=<linkId>),
// at most 4096 bytes.
func LinkSet(in io.Reader) Reply {
	var req struct {
		LinkID        *string `json:"linkId"`
		TunnelRouting *bool   `json:"tunnelRouting"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	switch {
	case req.LinkID == nil || !wire.IsHex(*req.LinkID, 32):
		return refuse("invalid-linkId")
	case req.TunnelRouting == nil:
		return refuse("bad-request", "field", "tunnelRouting")
	}
	id := *req.LinkID
	d, r, ok := setUp()
	if !ok {
		return r
	}
	ld, r, ok := linkDir(d)
	if !ok {
		return r
	}
	p := filepath.Join(ld, id+".conf")
	_, st, err := sys.Target(p, false)
	switch {
	case err != nil:
		return fileError(err, p)
	case st == nil:
		return refuse("absent", "linkId", id)
	}
	b, err := readAll(p, maxLink)
	if err != nil {
		return fileError(err, p)
	}
	if len(b) > maxLink {
		return refuse("too-large", "path", tilde(p))
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	key := func(l string) string { k, _, _ := strings.Cut(strings.TrimSuffix(l, "\r"), "="); return k }
	var keep []string
	isV, isLink := false, false
	for _, l := range lines {
		switch k := key(l); {
		case k == "tunnel_routing":
			continue
		case strings.TrimSuffix(l, "\r") == "v=1":
			isV = true
		case strings.TrimSuffix(l, "\r") == "link="+id:
			isLink = true
		}
		keep = append(keep, l)
	}
	if !isV || !isLink {
		return refuse("not-a-link", "linkId", id)
	}
	if *req.TunnelRouting {
		keep = append(keep, "tunnel_routing=1")
	}
	text := strings.Join(keep, "\n") + "\n"
	if len(text) > maxLink {
		return refuse("too-large", "path", tilde(p))
	}
	if text == string(b) {
		return done(map[string]any{"linkId": id, "changed": false})
	}
	if _, err := sys.Save(p, []byte(text), sys.SaveOpts{Mode: 0o600}); err != nil {
		return fileError(err, p)
	}
	if b, err := readAll(p, maxLink); err != nil || string(b) != text {
		return refuse("verify-failed", "path", tilde(p))
	}
	return done(map[string]any{"linkId": id, "changed": true})
}

// LinkRm deletes link files: {"linkId": "<32 hex>"} or {"linkIds": [...]}, 64 at most. A
// symbolic link there is removed itself, never the file it names. Every id is checked before
// anything is deleted.
func LinkRm(in io.Reader) Reply {
	var req struct {
		LinkID  *string  `json:"linkId"`
		LinkIDs []string `json:"linkIds"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	ids := req.LinkIDs
	if req.LinkID != nil {
		ids = append([]string{*req.LinkID}, ids...)
	}
	if len(ids) == 0 || len(ids) > maxIDs {
		return refuse("bad-request", "field", "linkIds")
	}
	for _, id := range ids {
		if !wire.IsHex(id, 32) {
			return refuse("invalid-linkId")
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	d, r, ok := setUp()
	if !ok {
		return r
	}
	ld := filepath.Join(d, "links")
	if st, err := os.Lstat(ld); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return refuse("symlink", "path", tilde(ld))
	}
	removed, absent := []string{}, []string{}
	var gone []string
	for _, id := range ids {
		p := filepath.Join(ld, id+".conf")
		st, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			absent = append(absent, id)
			continue
		case err != nil:
			return fileError(err, p)
		case st.IsDir():
			return refuse("not-a-file", "path", tilde(p))
		}
		gone = append(gone, id)
	}
	for _, id := range gone {
		p := filepath.Join(ld, id+".conf")
		if err := sys.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r := fileError(err, p)
			r.Body["removed"] = removed
			return r
		}
		removed = append(removed, id)
	}
	return done(map[string]any{"removed": removed, "absent": absent})
}

// --- agent-hook.conf: the app's changes of keys ---------------------------------------------

// ConfSet changes keys of agent-hook.conf (if/hook-conf-file#writing): {"set": {"<key>": "<value>",
// ...}}, a value as the app writes it, null or "" back to the key's default. Under the writers'
// lock it edits the file as it is now: each key's line, in the order of the keys of the file,
// every other byte kept (comments in another code page, CRLF, keys it does not know). All or
// nothing: a key it cannot change (invalid-key, invalid-value, window) leaves the file as it was.
// A symbolic link is followed and stays; a file that is there keeps its mode, a new one is 600.
func ConfSet(in io.Reader) Reply {
	var req struct {
		Set map[string]json.RawMessage `json:"set"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	if len(req.Set) == 0 {
		return refuse("bad-request", "field", "set")
	}
	// A key the file does not have before a value of another form (a number), each in the order of
	// the keys' names: one request, one answer.
	set, other := map[string]*string{}, ""
	for _, k := range slices.Sorted(maps.Keys(req.Set)) {
		var v *string
		if json.Unmarshal(req.Set[k], &v) != nil && other == "" {
			other = k
		}
		if v != nil && *v == "" {
			v = nil
		}
		set[k] = v
	}
	if e := hook.CheckConf(set); e != nil {
		return refuse(e.Code, "key", e.Key)
	}
	if other != "" {
		return refuse("invalid-value", "key", other)
	}
	d, r, ok := setUp()
	if !ok {
		return r
	}
	unlock, r, ok := lock(d)
	defer unlock()
	if !ok {
		return r
	}
	p := filepath.Join(d, "agent-hook.conf")
	target, st, err := sys.Target(p, true)
	if err != nil {
		return fileError(err, p)
	}
	var cur []byte
	if st != nil {
		if cur, err = readAll(target, maxConf); err != nil {
			return fileError(err, p)
		}
		if len(cur) > maxConf {
			return refuse("too-large", "path", tilde(p))
		}
	}
	text, e := hook.EditConf(string(cur), set)
	switch {
	case e != nil:
		return refuse(e.Code, "key", e.Key)
	case len(text) > maxConf:
		return refuse("too-large", "path", tilde(p))
	}
	changed := text != string(cur)
	if changed {
		if _, err := sys.Save(p, []byte(text), sys.SaveOpts{Mode: 0o600, Keep: true, Follow: true}); err != nil {
			return fileError(err, p)
		}
	}
	f, b := readFile(p, maxConf)
	if changed && (f.Cut || f.Error != "" || string(b) != text) {
		return refuse("verify-failed", "path", tilde(p))
	}
	return done(map[string]any{"changed": changed, "file": f, "values": hook.ConfValues(string(b)), "settings": hook.Settings()})
}

// --- reinstall: the app's bytes, compared and replaced ------------------------------------------

// ReinstallSet replaces the reinstall mark (if/link-files#reinstall-mark) with the bytes the app
// sends, base64 in "data", when the file holds what it read: "expect" is the sha256 of the file
// as state gave it, "" for none. Otherwise nothing is written and the answer is conflict, with
// the file as it is now. No data deletes the file (a symbolic link there goes itself). A symbolic
// link is followed and stays; a file that is there keeps its mode, a new one is 600.
func ReinstallSet(in io.Reader) Reply {
	var req struct {
		Data   *string `json:"data"`
		Expect *string `json:"expect"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	if req.Data == nil {
		return refuse("bad-request", "field", "data")
	}
	if req.Expect == nil || (*req.Expect != "" && !wire.IsHex(*req.Expect, 64)) {
		return refuse("bad-request", "field", "expect")
	}
	data, err := base64.StdEncoding.DecodeString(*req.Data)
	if err != nil {
		return refuse("bad-request", "field", "data")
	}
	if len(data) > maxMarks {
		return refuse("too-large", "field", "data")
	}
	d, r, ok := setUp()
	if !ok {
		return r
	}
	unlock, r, ok := lock(d)
	defer unlock()
	if !ok {
		return r
	}
	p := filepath.Join(d, "reinstall")
	target, st, err := sys.Target(p, true)
	if err != nil {
		return fileError(err, p)
	}
	var cur []byte
	if st != nil {
		if cur, err = readAll(target, maxMarks); err != nil {
			return fileError(err, p)
		}
		if len(cur) > maxMarks {
			return refuse("too-large", "path", tilde(p))
		}
	}
	now := ""
	if st != nil {
		now = digest(cur)
	}
	if now != *req.Expect {
		f, _ := readFile(p, maxMarks)
		return refuse("conflict", "file", f)
	}
	switch {
	case len(data) == 0 && st == nil:
		return done(map[string]any{"changed": false})
	case len(data) == 0:
		if err := sys.Remove(p); err != nil {
			return fileError(err, p)
		}
		return done(map[string]any{"changed": true, "file": File{}})
	case st != nil && bytes.Equal(cur, data):
		f, _ := readFile(p, maxMarks)
		return done(map[string]any{"changed": false, "file": f})
	}
	if _, err := sys.Save(p, data, sys.SaveOpts{Mode: 0o600, Keep: true, Follow: true}); err != nil {
		return fileError(err, p)
	}
	f, b := readFile(p, maxMarks)
	if f.Cut || !bytes.Equal(b, data) {
		return refuse("verify-failed", "path", tilde(p))
	}
	return done(map[string]any{"changed": true, "file": f})
}

// --- session-alerts ---------------------------------------------------------------------------

// AlertsSet makes the app's write of session-alerts (if/session-alerts-file#writing-app):
// {"agents": [...], "set": {"agent", "sid", "marker", "level", "at"}}, each optional. It edits
// the file as it is under the lock the hooks' rewrites take too, so neither loses the other's
// change; at is the line's time (default: now). A symbolic link is followed and stays; the file
// is mode 600 (as the hooks write it), a new one has the header first.
func AlertsSet(in io.Reader) Reply {
	var req struct {
		Agents []string `json:"agents"`
		Set    *struct {
			Agent  string `json:"agent"`
			Sid    string `json:"sid"`
			Marker string `json:"marker"`
			Level  string `json:"level"`
			At     *int64 `json:"at"`
		} `json:"set"`
	}
	if r, ok := request(in, &req); !ok {
		return r
	}
	e := hook.AlertEdit{Agents: req.Agents}
	if s := req.Set; s != nil {
		at := time.Now().Unix()
		if s.At != nil {
			if *s.At < 0 || *s.At > 999999999999 {
				return refuse("bad-request", "field", "at")
			}
			at = *s.At
		}
		e.Set = &hook.AlertSet{Agent: s.Agent, Sid: s.Sid, Marker: s.Marker, Level: s.Level, At: at}
	}
	if len(e.Agents) == 0 && e.Set == nil {
		return refuse("bad-request", "field", "set")
	}
	if err := e.Check(); err != nil {
		return refuse(err.Error())
	}
	d, r, ok := setUp()
	if !ok {
		return r
	}
	unlock, r, ok := lock(d)
	defer unlock()
	if !ok {
		return r
	}
	p := filepath.Join(d, "session-alerts")
	target, st, err := sys.Target(p, true)
	if err != nil {
		return fileError(err, p)
	}
	var cur []byte
	if st != nil {
		if cur, err = readAll(target, maxConf); err != nil {
			return fileError(err, p)
		}
		if len(cur) > maxConf {
			return refuse("too-large", "path", tilde(p))
		}
	}
	text, changed, err := hook.EditAlerts(string(cur), e)
	if err != nil {
		return refuse(err.Error())
	}
	if len(text) > maxConf {
		// Only agent lines and the written one are left: the hooks would never write it again.
		return refuse("too-large", "path", tilde(p))
	}
	if changed {
		if _, err := sys.Save(p, []byte(text), sys.SaveOpts{Mode: 0o600, Follow: true}); err != nil {
			return fileError(err, p)
		}
	}
	f, b := readFile(p, maxConf)
	if changed && string(b) != text {
		return refuse("verify-failed", "path", tilde(p))
	}
	return done(map[string]any{"changed": changed, "file": f})
}
