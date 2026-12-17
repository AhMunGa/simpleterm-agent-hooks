package ctl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The OpenCode versions whose service API ctl speaks: the 2.x line from 2.4 on, where the
// inbox, the prompt's delivery and form replies are what if/ext-opencode-service names.
const (
	minMajor = 2
	minMinor = 4
	maxMajor = 2
)

// callTimeout bounds one request; the service is on this host.
var callTimeout = 10 * time.Second

// service is the OpenCode background service of this user, found through its
// registration file.
type service struct {
	base    string // http://127.0.0.1:<port>
	pw      string // never printed, never in an error
	version string
	pid     int // the service's own process (GET /api/info)
	hc      *http.Client
}

// dirs are OpenCode's own: XDG_* when set, else ~/.local/state and ~/.config, on every system.
func stateDir() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "opencode")
	}
	return filepath.Join(sys.Home(), ".local", "state", "opencode")
}

func configDir() string {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "opencode")
	}
	return filepath.Join(sys.Home(), ".config", "opencode")
}

// readPrivate reads a small file that must be a plain file of this user's, closed to others.
// missing: there is none.
func readPrivate(path string) (b []byte, missing bool, err error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, err
	}
	if err != nil {
		return nil, false, err
	}
	if !st.Mode().IsRegular() || st.Size() > 64<<10 || !sys.Private(st) {
		return nil, false, errors.New("not private")
	}
	b, err = os.ReadFile(path)
	return b, false, err
}

// loopback is the address to dial for a registration's URL: http, a loopback host and a port,
// nothing else. "localhost" is dialled as 127.0.0.1, never looked up.
func loopback(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	host, port := u.Hostname(), u.Port()
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return "", false
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", false
	}
	return "http://" + net.JoinHostPort(ip.String(), port), true
}

// client sends to the given loopback address only: no proxy, no redirect, short limits.
func client() *http.Client {
	d := &net.Dialer{Timeout: 2 * time.Second}
	t := &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		ResponseHeaderTimeout:  callTimeout,
		MaxResponseHeaderBytes: 64 << 10,
		IdleConnTimeout:        30 * time.Second,
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// discover finds the service and checks its version (GET /api/info). The failure is a reason
// for ExitUnavailable, or a result to hand on.
func discover(ctx context.Context) (*service, result) {
	if b, missing, _ := readPrivate(filepath.Join(configDir(), "service.json")); !missing && b != nil {
		var c struct {
			Disabled bool `json:"disabled"`
		}
		if json.Unmarshal(b, &c) == nil && c.Disabled {
			return nil, unavailable(Disabled)
		}
	}
	b, missing, err := readPrivate(filepath.Join(stateDir(), "service.json"))
	switch {
	case missing:
		return nil, unavailable(NoService)
	case err != nil:
		return nil, unavailable(UnsafeFile)
	}
	var reg struct {
		URL      string `json:"url"`
		Password string `json:"password"`
	}
	if json.Unmarshal(b, &reg) != nil || reg.URL == "" || reg.Password == "" {
		return nil, unavailable(Schema)
	}
	base, local := loopback(reg.URL)
	if !local {
		return nil, unavailable(NotLocal)
	}
	s := &service{base: base, pw: reg.Password, hc: client()}
	var info struct {
		Version string `json:"version"`
		Pid     int    `json:"pid"`
	}
	if r := s.call(ctx, "GET", "/api/info", nil, &info); r.code != ExitOK {
		return nil, r
	}
	if !supported(info.Version) {
		return nil, unavailable(Version)
	}
	s.version, s.pid = info.Version, info.Pid
	return s, ok(nil)
}

// supported: 2.4 or later on the 2.x line. A pre-release counts as its version.
func supported(v string) bool {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	p := strings.Split(v, ".")
	if len(p) < 2 {
		return false
	}
	major, e1 := strconv.Atoi(p[0])
	minor, e2 := strconv.Atoi(p[1])
	if e1 != nil || e2 != nil {
		return false
	}
	return major >= minMajor && major <= maxMajor && (major > minMajor || minor >= minMinor)
}

// apiError is the service's error body ({"_tag": ..., "kind": ...}).
type apiError struct {
	Tag  string `json:"_tag"`
	Kind string `json:"kind"`
}

func (s *service) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("opencode:"+s.pw)))
	return req, nil
}

// call does one request and decodes a 2xx body into out (nil: no body wanted). Every other
// answer is a result: 401 auth, 404 of the session the session reason, anything that does not
// decode the schema reason — but for a write: once the service may have taken it, nothing says
// "no control here" (the app would then type the same text again), only "not known".
func (s *service) call(ctx context.Context, method, path string, body, out any) result {
	write := method != http.MethodGet
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := s.request(ctx, method, path, body)
	if err != nil {
		return result{code: ExitFailed, reason: Failed}
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return netResult(err, write)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return result{code: ExitFailed, reason: Failed}
	}
	if resp.StatusCode/100 == 2 {
		if out != nil && json.Unmarshal(data, out) != nil {
			if write {
				return result{code: ExitFailed, reason: Failed, status: resp.StatusCode}
			}
			return result{code: ExitUnavailable, reason: Schema, status: resp.StatusCode}
		}
		return ok(nil)
	}
	var e apiError
	_ = json.Unmarshal(data, &e)
	r := result{status: resp.StatusCode, detail: tag(e.Tag)}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		r.code, r.reason = ExitUnavailable, Auth
	case e.Tag == "SessionNotFoundError":
		r.code, r.reason = ExitUnavailable, Session
	case resp.StatusCode == http.StatusNotFound && e.Tag == "":
		// No route: this build has no such endpoint.
		r.code, r.reason = ExitUnavailable, Schema
	case resp.StatusCode == http.StatusNotFound, e.Tag == "FormAlreadySettledError":
		r.code, r.reason = ExitRefused, Gone
	case resp.StatusCode == http.StatusConflict:
		r.code, r.reason = ExitRefused, Conflict
	case resp.StatusCode == http.StatusBadRequest && e.Kind == "Payload", e.Tag == "FormInvalidAnswerError":
		r.code, r.reason = ExitRefused, Invalid
	case resp.StatusCode == http.StatusBadRequest:
		// The path or query this build no longer takes.
		r.code, r.reason = ExitUnavailable, Schema
	default:
		r.code, r.reason = ExitFailed, Failed
	}
	return r
}

// tag keeps an error tag that is a plain name.
func tag(t string) string {
	if len(t) > 64 {
		return ""
	}
	for i := 0; i < len(t); i++ {
		if c := t[i]; !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_') {
			return ""
		}
	}
	return t
}

// netResult: nobody listens (the service stopped) is unreachable; a timeout is not known, and
// so is a connection that broke after a write went out (write).
func netResult(err error, write bool) result {
	var ne net.Error
	if errors.Is(err, syscall.ECONNREFUSED) || isRefused(err) {
		return unavailable(Unreachable)
	}
	if errors.Is(err, syscall.ECONNRESET) {
		if write {
			return result{code: ExitFailed, reason: Failed}
		}
		return unavailable(Unreachable)
	}
	if errors.As(err, &ne) && ne.Timeout() {
		return result{code: ExitFailed, reason: Failed}
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return unavailable(Unreachable)
	}
	return result{code: ExitFailed, reason: Failed}
}

// isRefused covers Windows, whose refusal is WSAECONNREFUSED.
func isRefused(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "refused")
}

func sessionPath(sid string, rest ...string) string {
	p := "/api/session/" + url.PathEscape(sid)
	for _, r := range rest {
		p += "/" + url.PathEscape(r)
	}
	return p
}

// item is a pending inbox item as the app gets it.
type item struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Delivery string `json:"delivery"`
	Text     string `json:"text,omitempty"`
	Cut      bool   `json:"cut,omitempty"`
	Created  int64  `json:"created,omitempty"`
}

// maxItemText bounds an item's text in an answer; an item cut short cannot be edited.
const maxItemText = 32 << 10

type rawItem struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Delivery string `json:"delivery"`
	Time     struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Payload struct {
		Text *string `json:"text"`
	} `json:"payload"`
}

func (r rawItem) valid() bool {
	return r.ID != "" && r.Type != "" && (r.Delivery == "steer" || r.Delivery == "queue") &&
		(r.Type != "user" || r.Payload.Text != nil)
}

func (r rawItem) item() item {
	it := item{ID: r.ID, Type: r.Type, Delivery: r.Delivery, Created: r.Time.Created}
	if r.Payload.Text != nil {
		it.Text = *r.Payload.Text
		if len(it.Text) > maxItemText {
			it.Text, it.Cut = cutUTF8(it.Text, maxItemText), true
		}
	}
	return it
}

func cutUTF8(s string, n int) string {
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// permission is a pending permission request as the app gets it.
type permission struct {
	ID        string   `json:"id"`
	Action    string   `json:"action"`
	Resources []string `json:"resources"`
	Save      []string `json:"save,omitempty"`
	Message   string   `json:"message,omitempty"`
}

// form is a pending form; its fields go to the app as the service gave them.
type form struct {
	ID     string          `json:"id"`
	Title  string          `json:"title"`
	Kind   string          `json:"kind,omitempty"`
	Fields json.RawMessage `json:"fields"`
}

type rawForm struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Metadata struct {
		Kind string `json:"kind"`
	} `json:"metadata"`
	Fields json.RawMessage `json:"fields"`
}

func (s *service) inbox(ctx context.Context, sid string) ([]item, result) {
	var got struct {
		Data []rawItem `json:"data"`
	}
	if r := s.call(ctx, "GET", sessionPath(sid, "inbox"), nil, &got); r.code != ExitOK {
		return nil, r
	}
	if got.Data == nil {
		return nil, unavailable(Schema)
	}
	out := make([]item, 0, len(got.Data))
	for _, r := range got.Data {
		if !r.valid() {
			return nil, unavailable(Schema)
		}
		out = append(out, r.item())
	}
	return out, ok(nil)
}

func (s *service) running(ctx context.Context, sid string) (bool, result) {
	var got struct {
		Data map[string]struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if r := s.call(ctx, "GET", "/api/session/active", nil, &got); r.code != ExitOK {
		return false, r
	}
	if got.Data == nil {
		return false, unavailable(Schema)
	}
	_, on := got.Data[sid]
	return on, ok(nil)
}

func (s *service) permissions(ctx context.Context, sid string) ([]permission, result) {
	var got struct {
		Data []permission `json:"data"`
	}
	if r := s.call(ctx, "GET", sessionPath(sid, "permission"), nil, &got); r.code != ExitOK {
		return nil, r
	}
	if got.Data == nil {
		return nil, unavailable(Schema)
	}
	for _, p := range got.Data {
		if !rePer.MatchString(p.ID) || p.Action == "" {
			return nil, unavailable(Schema)
		}
	}
	return got.Data, ok(nil)
}

func (s *service) forms(ctx context.Context, sid string) ([]form, result) {
	var got struct {
		Data []rawForm `json:"data"`
	}
	if r := s.call(ctx, "GET", sessionPath(sid, "form"), nil, &got); r.code != ExitOK {
		return nil, r
	}
	if got.Data == nil {
		return nil, unavailable(Schema)
	}
	out := make([]form, 0, len(got.Data))
	for _, f := range got.Data {
		if !reForm.MatchString(f.ID) || len(f.Fields) == 0 || f.Fields[0] != '[' {
			return nil, unavailable(Schema)
		}
		out = append(out, form{ID: f.ID, Title: f.Title, Kind: f.Metadata.Kind, Fields: f.Fields})
	}
	return out, ok(nil)
}

// session: the service has it (404 SessionNotFoundError is the session reason).
func (s *service) session(ctx context.Context, sid string) result {
	var got struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if r := s.call(ctx, "GET", sessionPath(sid), nil, &got); r.code != ExitOK {
		return r
	}
	if got.Data.ID != sid {
		return unavailable(Schema)
	}
	return ok(nil)
}

// required are the operations ctl uses, as the service's OpenAPI document names them.
var required = map[string][2]string{
	"session.active":           {"get", "/api/session/active"},
	"session.get":              {"get", "/api/session/{sessionID}"},
	"session.prompt":           {"post", "/api/session/{sessionID}/prompt"},
	"session.inbox.list":       {"get", "/api/session/{sessionID}/inbox"},
	"session.inbox.cancel":     {"delete", "/api/session/{sessionID}/inbox/{inboxID}"},
	"session.inbox.update":     {"patch", "/api/session/{sessionID}/inbox/{inboxID}"},
	"session.interrupt":        {"post", "/api/session/{sessionID}/interrupt"},
	"session.permission.list":  {"get", "/api/session/{sessionID}/permission"},
	"session.permission.reply": {"post", "/api/session/{sessionID}/permission/{requestID}/reply"},
	"session.form.list":        {"get", "/api/session/{sessionID}/form"},
	"session.form.reply":       {"post", "/api/session/{sessionID}/form/{formID}/reply"},
	"session.form.cancel":      {"delete", "/api/session/{sessionID}/form/{formID}"},
	"event.subscribe":          {"get", "/api/event"},
}

// apiDoc is the part of the service's OpenAPI document ctl reads.
type apiDoc struct {
	Paths map[string]map[string]struct {
		OperationID string `json:"operationId"`
	} `json:"paths"`
}

// lists: the document has each of these operations at its method and path.
func (d *apiDoc) lists(ops map[string][2]string) bool {
	for id, at := range ops {
		if d.Paths[at[1]][at[0]].OperationID != id {
			return false
		}
	}
	return true
}

// document is the service's OpenAPI document; nil, and no failure, when the service has none.
func (s *service) document(ctx context.Context) (*apiDoc, result) {
	var doc apiDoc
	r := s.call(ctx, "GET", "/openapi.json", nil, &doc)
	if r.status == http.StatusNotFound {
		return nil, ok(nil)
	}
	if r.code != ExitOK {
		return nil, r
	}
	return &doc, ok(nil)
}

// msgID is a message id the way OpenCode makes one (ascending: time, counter, random).
var idMu sync.Mutex
var idLast, idCount int64

func msgID() string {
	idMu.Lock()
	now := time.Now().UnixMilli()
	if now != idLast {
		idLast, idCount = now, 0
	}
	idCount++
	v := now*0x1000 + idCount
	idMu.Unlock()
	const chars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 14)
	_, _ = rand.Read(b)
	var s strings.Builder
	s.WriteString("msg_")
	for i := 0; i < 6; i++ {
		s.WriteString(strconv.FormatInt(0x100|((v>>(40-8*i))&0xff), 16)[1:])
	}
	for _, c := range b {
		s.WriteByte(chars[int(c)%62])
	}
	return s.String()
}

// oneShot runs every command but watch.
func oneShot(cmd string, req Request) result {
	ctx := context.Background()
	s, r := discover(ctx)
	if s == nil {
		return r
	}
	sid := req.Sid
	if sid != "" && elsewhere(sid, s.pid) {
		return unavailable(Session)
	}
	switch cmd {
	case "probe":
		// The service's API document must list every operation ctl uses; a service without the
		// document is judged by its version and by its answers alone.
		doc, r := s.document(ctx)
		if r.code != ExitOK {
			return r
		}
		if doc != nil && !doc.lists(required) {
			return unavailable(Schema)
		}
		caps := []string{"send", "inbox", "interrupt", "permission", "form", "watch"}
		if doc != nil && doc.lists(modelOps) {
			caps = append(caps, "model")
		}
		f := map[string]any{"agent": "opencode", "version": s.version, "caps": caps}
		if sid == "" {
			return ok(f)
		}
		if r := s.session(ctx, sid); r.code != ExitOK {
			return r
		}
		on, r := s.running(ctx, sid)
		if r.code != ExitOK {
			return r
		}
		f["running"] = on
		return ok(f)
	case "send":
		id := req.ID
		if id == "" {
			id = msgID()
		}
		var got struct {
			Data rawItem `json:"data"`
		}
		body := map[string]any{"id": id, "text": req.Text, "delivery": req.Delivery}
		if r := s.call(ctx, "POST", sessionPath(sid, "prompt"), body, &got); r.code != ExitOK {
			return r
		}
		if !got.Data.valid() || got.Data.ID != id {
			// Taken, in a shape this build does not know: never "no control", or the app types it too.
			return result{code: ExitFailed, reason: Failed}
		}
		return ok(map[string]any{"item": got.Data.item()})
	case "inbox-list":
		// The whole state, as watch gives it: where no watch can run (a Windows server's
		// channel) the app asks this now and then.
		st, r := s.state(ctx, sid)
		if r.code != ExitOK {
			return r
		}
		return ok(map[string]any{"running": st.Running, "items": nonNil(st.Items),
			"permissions": nonNilP(st.Permissions), "forms": nonNilF(st.Forms)})
	case "inbox-cancel":
		return s.call(ctx, "DELETE", sessionPath(sid, "inbox", req.Item), nil, nil)
	case "inbox-mode":
		return s.call(ctx, "PATCH", sessionPath(sid, "inbox", req.Item), map[string]any{"delivery": req.Delivery}, nil)
	case "interrupt":
		path := sessionPath(sid, "interrupt")
		if req.Resume {
			path += "?resume=true"
		}
		var got struct {
			Interrupted *bool `json:"interrupted"`
		}
		if r := s.call(ctx, "POST", path, nil, &got); r.code != ExitOK {
			return r
		}
		if got.Interrupted == nil {
			return result{code: ExitFailed, reason: Failed}
		}
		return ok(map[string]any{"interrupted": *got.Interrupted})
	case "permission-reply":
		body := map[string]any{"decision": req.Decision}
		if req.Message != "" {
			body["message"] = req.Message
		}
		return s.call(ctx, "POST", sessionPath(sid, "permission", req.Request, "reply"), body, nil)
	case "form-reply":
		if req.Cancel {
			path := sessionPath(sid, "form", req.Form)
			if req.Message != "" {
				path += "?message=" + url.QueryEscape(req.Message)
			}
			return s.call(ctx, "DELETE", path, nil, nil)
		}
		return s.call(ctx, "POST", sessionPath(sid, "form", req.Form, "reply"), map[string]any{"answer": req.Answer}, nil)
	case "model-list":
		return s.modelList(ctx, sid)
	case "model-set":
		return s.modelSet(ctx, req)
	}
	return result{code: ExitMisuse}
}
