package ctl

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const pw = "s3cret-Password-of-the-service-0123456789"

const sid = "ses_d9011ab4cffe84JWpFg4AVnRRd"

// fake is OpenCode's background service as far as ctl uses it (measured on 2.4.5, if/ext-opencode-service).
type fake struct {
	mu       sync.Mutex
	pw       string
	version  string
	noDoc    bool
	dropOp   string
	inbox    []map[string]any
	running  bool
	perms    []map[string]any
	forms    []map[string]any
	got      []string // "METHOD path body"
	events   chan string
	srv      *httptest.Server
	sessions map[string]bool
	// promptAnswer, when set, is the 200 body of a prompt the service took; cutPrompt takes
	// it and closes the connection with no answer.
	promptAnswer any
	cutPrompt    bool
	// models is GET /api/model's data; coldModels answers that many calls with none first, as a
	// folder the service has not loaded yet does. model is the session's Model.Ref, dir its folder.
	models      []map[string]any
	coldModels  int
	model       map[string]any
	dir         string
	modelReply  int // the status of a model switch (0: 204)
	cutModelSet bool
}

func newFake(t *testing.T) *fake {
	f := &fake{pw: pw, version: "2.4.5", events: make(chan string, 64), sessions: map[string]bool{sid: true},
		inbox: []map[string]any{}, perms: []map[string]any{}, forms: []map[string]any{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) send(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func apiErr(tag string) map[string]any { return map[string]any{"_tag": tag, "message": tag} }

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	u, p, okAuth := r.BasicAuth()
	f.mu.Lock()
	want := f.pw
	f.mu.Unlock()
	if !okAuth || u != "opencode" || p != want {
		f.send(w, 401, apiErr("UnauthorizedError"))
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.got = append(f.got, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	f.mu.Unlock()
	path := r.URL.Path
	switch {
	case path == "/api/info":
		f.send(w, 200, map[string]any{"version": f.version, "pid": 1, "urls": []string{f.srv.URL}, "paths": map[string]any{"tmp": "/tmp"}})
	case path == "/openapi.json":
		if f.noDoc {
			http.NotFound(w, r)
			return
		}
		paths := map[string]any{}
		for _, ops := range []map[string][2]string{required, modelOps} {
			for id, at := range ops {
				if id == f.dropOp {
					continue
				}
				m, _ := paths[at[1]].(map[string]any)
				if m == nil {
					m = map[string]any{}
					paths[at[1]] = m
				}
				m[at[0]] = map[string]any{"operationId": id}
			}
		}
		f.send(w, 200, map[string]any{"openapi": "3.1.0", "paths": paths})
	case path == "/api/model" && r.Method == "GET":
		f.mu.Lock()
		data := f.models
		if f.coldModels > 0 {
			f.coldModels--
			data = []map[string]any{}
		}
		if data == nil {
			data = []map[string]any{}
		}
		dir := r.URL.Query().Get("location[directory]")
		f.mu.Unlock()
		f.send(w, 200, map[string]any{"location": map[string]any{"directory": dir}, "data": data})
	case path == "/api/session/active":
		f.mu.Lock()
		d := map[string]any{}
		if f.running {
			d[sid] = map[string]any{"type": "running"}
		}
		f.mu.Unlock()
		f.send(w, 200, map[string]any{"data": d})
	case path == "/api/event":
		f.sse(w, r)
	case strings.HasPrefix(path, "/api/session/"):
		f.session(w, r, strings.Split(strings.TrimPrefix(path, "/api/session/"), "/"), body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) session(w http.ResponseWriter, r *http.Request, parts []string, body []byte) {
	if !strings.HasPrefix(parts[0], "ses") {
		f.send(w, 400, map[string]any{"_tag": "InvalidRequestError", "kind": "Params"})
		return
	}
	if !f.sessions[parts[0]] {
		f.send(w, 404, map[string]any{"_tag": "SessionNotFoundError", "sessionID": parts[0]})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rest := strings.Join(parts[1:], "/")
	switch {
	case rest == "" && r.Method == "GET":
		d := map[string]any{"id": parts[0], "title": "t", "location": map[string]any{"directory": f.dir}}
		if f.model != nil {
			d["model"] = f.model
		}
		f.send(w, 200, map[string]any{"data": d})
	case rest == "model" && r.Method == "POST":
		// Any id is taken [measured 2.4.5]; only a body without model.id or model.providerID is not.
		var in struct {
			Model map[string]any `json:"model"`
		}
		_ = json.Unmarshal(body, &in)
		switch {
		case f.cutModelSet:
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.Close()
			}
		case in.Model["id"] == nil || in.Model["providerID"] == nil || f.modelReply == 400:
			f.send(w, 400, map[string]any{"_tag": "InvalidRequestError", "message": "Missing key", "kind": "Payload"})
		case f.modelReply != 0:
			f.send(w, f.modelReply, apiErr("InternalError"))
		default:
			f.model = in.Model
			if f.model["variant"] == nil {
				f.model["variant"] = "default"
			}
			w.WriteHeader(204)
		}
	case rest == "inbox" && r.Method == "GET":
		f.send(w, 200, map[string]any{"data": f.inbox})
	case rest == "prompt" && r.Method == "POST":
		var in map[string]any
		if json.Unmarshal(body, &in) != nil {
			f.send(w, 400, map[string]any{"_tag": "InvalidRequestError", "kind": "Payload"})
			return
		}
		// The same id again is the same item [measured 2.4.5].
		for _, it := range f.inbox {
			if it["id"] == in["id"] {
				f.send(w, 200, map[string]any{"data": it})
				return
			}
		}
		it := map[string]any{"id": in["id"], "sessionID": parts[0], "time": map[string]any{"created": 1797174229364},
			"type": "user", "payload": map[string]any{"text": in["text"]}, "delivery": in["delivery"]}
		f.inbox = append(f.inbox, it)
		switch {
		case f.cutPrompt:
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.Close()
			}
		case f.promptAnswer != nil:
			f.send(w, 200, f.promptAnswer)
		default:
			f.send(w, 200, map[string]any{"data": it})
		}
	case strings.HasPrefix(rest, "inbox/") && r.Method == "DELETE":
		for i, it := range f.inbox {
			if it["id"] == parts[2] {
				f.inbox = append(f.inbox[:i], f.inbox[i+1:]...)
				break
			}
		}
		w.WriteHeader(204)
	case strings.HasPrefix(rest, "inbox/") && r.Method == "PATCH":
		var in map[string]any
		_ = json.Unmarshal(body, &in)
		if in["delivery"] != "steer" && in["delivery"] != "queue" {
			f.send(w, 400, map[string]any{"_tag": "InvalidRequestError", "kind": "Payload"})
			return
		}
		for _, it := range f.inbox {
			if it["id"] == parts[2] {
				it["delivery"] = in["delivery"]
				w.WriteHeader(204)
				return
			}
		}
		f.send(w, 409, map[string]any{"_tag": "ConflictError", "message": "Pending input cannot change"})
	case rest == "interrupt" && r.Method == "POST":
		was := f.running
		f.running = false
		f.send(w, 200, map[string]any{"interrupted": was})
	case rest == "permission" && r.Method == "GET":
		f.send(w, 200, map[string]any{"data": f.perms})
	case strings.HasPrefix(rest, "permission/") && strings.HasSuffix(rest, "/reply"):
		for i, p := range f.perms {
			if p["id"] == parts[2] {
				f.perms = append(f.perms[:i], f.perms[i+1:]...)
				w.WriteHeader(204)
				return
			}
		}
		f.send(w, 404, apiErr("PermissionNotFoundError"))
	case rest == "form" && r.Method == "GET":
		f.send(w, 200, map[string]any{"data": f.forms})
	case strings.HasPrefix(rest, "form/"):
		for i, p := range f.forms {
			if p["id"] == parts[2] {
				f.forms = append(f.forms[:i], f.forms[i+1:]...)
				w.WriteHeader(204)
				return
			}
		}
		f.send(w, 409, apiErr("FormAlreadySettledError"))
	default:
		http.NotFound(w, r)
	}
}

// sse sends the greeting, then each line put on f.events; "close" ends the stream.
func (f *fake) sse(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Query()["types"]) == 0 {
		f.send(w, 400, nil)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	fl := w.(http.Flusher)
	_, _ = io.WriteString(w, "data: {\"id\":\"evt_1\",\"type\":\"server.connected\",\"data\":{\"stream\":\"x\"}}\n\n: heartbeat\n\n")
	fl.Flush()
	for {
		select {
		case l := <-f.events:
			if l == "close" {
				return
			}
			_, _ = io.WriteString(w, l+"\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// home sets up this user's OpenCode folders with the service's registration.
func home(t *testing.T, url string, mode os.FileMode) string {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("USERPROFILE", d)
	t.Setenv("XDG_STATE_HOME", filepath.Join(d, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "config"))
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	if url != "" {
		register(t, url, pw, mode)
	}
	return d
}

func register(t *testing.T, url, password string, mode os.FileMode) {
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"id": "x", "version": "2.4.5", "url": url, "pid": 1, "password": password})
	p := filepath.Join(dir, "service.json")
	if err := os.WriteFile(p+".tmp", b, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p+".tmp", mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		t.Fatal(err)
	}
}

type run struct {
	code int
	out  map[string]any
	raw  string
	err  string
}

func call(t *testing.T, cmd string, req map[string]any, extra ...string) run {
	t.Helper()
	b, _ := json.Marshal(req)
	args := append([]string{cmd, "--agent", "opencode", "--b64", base64.RawURLEncoding.EncodeToString(b)}, extra...)
	var o, e bytes.Buffer
	code := Run(args, strings.NewReader(""), &o, &e)
	r := run{code: code, raw: o.String(), err: e.String()}
	if strings.Contains(o.String()+e.String(), pw) || strings.Contains(o.String()+e.String(), "czNjcmV0") {
		t.Fatalf("the password got out: %q %q", o.String(), e.String())
	}
	if code != ExitMisuse {
		if err := json.Unmarshal(o.Bytes(), &r.out); err != nil {
			t.Fatalf("%s: answer is not one JSON line: %q (%v)", cmd, o.String(), err)
		}
		if r.out["v"] != float64(1) {
			t.Fatalf("no v:1 in %q", o.String())
		}
	}
	return r
}

func expect(t *testing.T, r run, code int, reason string) {
	t.Helper()
	if r.code != code || (reason != "" && r.out["reason"] != reason) || (code == ExitOK) != (r.out["ok"] == true) {
		t.Fatalf("got exit %d %s, want %d %q", r.code, r.raw, code, reason)
	}
}

func TestProbeFindsTheSession(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	f.running = true
	r := call(t, "probe", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	if r.out["version"] != "2.4.5" || r.out["running"] != true || r.out["agent"] != "opencode" {
		t.Fatalf("probe: %s", r.raw)
	}
}

// The fallback invariants: every way the service is not there, or not this one, is exit 3
// with its reason, so the app goes on with the terminal.
func TestFallbackReasons(t *testing.T) {
	f := newFake(t)
	cases := []struct {
		name   string
		set    func(d string)
		reason string
	}{
		{"no registration", func(string) {}, NoService},
		{"disabled", func(d string) {
			register(t, f.srv.URL, pw, 0o600)
			_ = os.MkdirAll(filepath.Join(d, "config", "opencode"), 0o700)
			_ = os.WriteFile(filepath.Join(d, "config", "opencode", "service.json"), []byte("{\"disabled\":true,\"password\":\"other\"}"), 0o600)
		}, Disabled},
		{"remote address", func(string) { register(t, "http://192.0.2.1:49374", pw, 0o600) }, NotLocal},
		{"named host", func(string) { register(t, "http://example.com:49374", pw, 0o600) }, NotLocal},
		{"https", func(string) { register(t, strings.Replace(f.srv.URL, "http:", "https:", 1), pw, 0o600) }, NotLocal},
		{"wrong password", func(string) { register(t, f.srv.URL, "not-the-password", 0o600) }, Auth},
		{"stopped", func(string) { register(t, "http://127.0.0.1:1", pw, 0o600) }, Unreachable},
		{"bad file", func(d string) {
			dir := filepath.Join(d, "state", "opencode")
			_ = os.MkdirAll(dir, 0o700)
			_ = os.WriteFile(filepath.Join(dir, "service.json"), []byte("{\"url\":1}"), 0o600)
		}, Schema},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases, struct {
			name   string
			set    func(d string)
			reason string
		}{"open to others", func(string) { register(t, f.srv.URL, pw, 0o644) }, UnsafeFile})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := home(t, "", 0)
			c.set(d)
			expect(t, call(t, "probe", map[string]any{"sid": sid}), ExitUnavailable, c.reason)
			expect(t, call(t, "send", map[string]any{"sid": sid, "text": "hi"}), ExitUnavailable, c.reason)
		})
	}
}

func TestVersionAndSchemaGate(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	for v, good := range map[string]bool{"2.4.0": true, "2.5.1": true, "v2.9.0-beta.1": true, "2.3.9": false, "1.19.6": false, "3.0.0": false, "next": false, "": false} {
		f.version = v
		r := call(t, "probe", map[string]any{})
		if good {
			expect(t, r, ExitOK, "")
		} else {
			expect(t, r, ExitUnavailable, Version)
		}
	}
	f.version = "2.4.5"
	f.dropOp = "session.inbox.update"
	expect(t, call(t, "probe", map[string]any{}), ExitUnavailable, Schema)
	f.dropOp, f.noDoc = "", true
	expect(t, call(t, "probe", map[string]any{}), ExitOK, "")
	// A session of a --standalone TUI is not in the service.
	expect(t, call(t, "probe", map[string]any{"sid": "ses_0000000000000000000000nope"}), ExitUnavailable, Session)
	expect(t, call(t, "send", map[string]any{"sid": "ses_0000000000000000000000nope", "text": "x"}), ExitUnavailable, Session)
}

func TestSendAndInbox(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	r := call(t, "send", map[string]any{"sid": sid, "text": "Q1 queued", "delivery": "queue"})
	expect(t, r, ExitOK, "")
	it := r.out["item"].(map[string]any)
	id, _ := it["id"].(string)
	if !reMsg.MatchString(id) || it["delivery"] != "queue" || it["text"] != "Q1 queued" {
		t.Fatalf("send: %s", r.raw)
	}
	// The app's own id makes a retry safe.
	r = call(t, "send", map[string]any{"sid": sid, "text": "two", "id": "msg_26fee79780018dnHMvt2zzzzzz"})
	expect(t, r, ExitOK, "")
	if r.out["item"].(map[string]any)["delivery"] != "steer" {
		t.Fatalf("steer is the default: %s", r.raw)
	}
	f.running = true
	r = call(t, "inbox-list", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	if items := r.out["items"].([]any); len(items) != 2 || r.out["running"] != true || r.out["permissions"] == nil || r.out["forms"] == nil {
		t.Fatalf("inbox-list: %s", r.raw)
	}
	expect(t, call(t, "inbox-mode", map[string]any{"sid": sid, "item": id, "delivery": "steer"}), ExitOK, "")
	if f.inbox[0]["delivery"] != "steer" {
		t.Fatal("inbox-mode did not reach the service")
	}
	expect(t, call(t, "inbox-cancel", map[string]any{"sid": sid, "item": id}), ExitOK, "")
	// An item that went (delivered or cancelled) cannot change: refused, not a fallback.
	expect(t, call(t, "inbox-mode", map[string]any{"sid": sid, "item": id, "delivery": "queue"}), ExitRefused, Conflict)
	expect(t, call(t, "interrupt", map[string]any{"sid": sid}), ExitOK, "")
	r = call(t, "interrupt", map[string]any{"sid": sid})
	if r.out["interrupted"] != false {
		t.Fatalf("interrupt: %s", r.raw)
	}
}

// Once the service may have taken a prompt, no answer says "no control here": the app would
// type the same text into the terminal as well.
func TestSendTakenIsNeverAFallback(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	again := map[string]any{"sid": sid, "text": "once", "id": "msg_26fee79780018dnHMvt2aaaaaa"}
	expect(t, call(t, "send", again), ExitOK, "")
	expect(t, call(t, "send", again), ExitOK, "")
	items := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.inbox)
	}
	if n := items(); n != 1 {
		t.Fatalf("the same id twice made %d items", n)
	}
	f.mu.Lock()
	f.promptAnswer = map[string]any{"data": "a shape of a later version"}
	f.mu.Unlock()
	expect(t, call(t, "send", map[string]any{"sid": sid, "text": "two"}), ExitFailed, Failed)
	f.mu.Lock()
	f.promptAnswer, f.cutPrompt = nil, true
	f.mu.Unlock()
	expect(t, call(t, "send", map[string]any{"sid": sid, "text": "three"}), ExitFailed, Failed)
	if n := items(); n != 3 {
		t.Fatalf("the service took %d prompts", n)
	}
}

func TestInboxLongTextIsCut(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	long := strings.Repeat("가", maxItemText)
	f.inbox = []map[string]any{{"id": "msg_26fee7973001RxUmMRHgpBW3Nl", "type": "user", "delivery": "queue",
		"time": map[string]any{"created": 1}, "payload": map[string]any{"text": long}}}
	r := call(t, "inbox-list", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	it := r.out["items"].([]any)[0].(map[string]any)
	if it["cut"] != true || len(it["text"].(string)) > maxItemText || !strings.HasPrefix(long, it["text"].(string)) {
		t.Fatal("a long item is cut on a character and says so")
	}
	f.inbox[0]["delivery"] = "later"
	expect(t, call(t, "inbox-list", map[string]any{"sid": sid}), ExitUnavailable, Schema)
}

func TestReplies(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	f.perms = []map[string]any{{"id": "per_26fee5528001Bu35IsfpeIlUsy", "sessionID": sid, "action": "shell", "resources": []string{"echo hi"}}}
	f.forms = []map[string]any{{"id": "frm_26fee67af001yjlge6HCQXYI1a", "sessionID": sid, "title": "Questions",
		"metadata": map[string]any{"kind": "question"}, "fields": []any{map[string]any{"key": "q0", "type": "string"}}}}
	p := map[string]any{"sid": sid, "request": "per_26fee5528001Bu35IsfpeIlUsy", "decision": "reject", "message": "not now"}
	expect(t, call(t, "permission-reply", p), ExitOK, "")
	if !strings.Contains(f.got[len(f.got)-1], "\"decision\":\"reject\"") || !strings.Contains(f.got[len(f.got)-1], "not now") {
		t.Fatalf("permission-reply body: %s", f.got[len(f.got)-1])
	}
	// Answered elsewhere first (the terminal, another device): the loser hears gone.
	expect(t, call(t, "permission-reply", p), ExitRefused, Gone)
	fr := map[string]any{"sid": sid, "form": "frm_26fee67af001yjlge6HCQXYI1a", "answer": map[string]any{"q0": "Alpha"}}
	expect(t, call(t, "form-reply", fr), ExitOK, "")
	if !strings.Contains(f.got[len(f.got)-1], "{\"answer\":{\"q0\":\"Alpha\"}}") {
		t.Fatalf("form-reply body: %s", f.got[len(f.got)-1])
	}
	expect(t, call(t, "form-reply", fr), ExitRefused, Gone)
}

func TestMisuse(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	for _, c := range []struct {
		cmd string
		req map[string]any
	}{
		{"send", map[string]any{"sid": "ses_../../x", "text": "x"}},
		{"send", map[string]any{"sid": sid, "text": "   "}},
		{"send", map[string]any{"sid": sid, "text": "x", "delivery": "later"}},
		{"send", map[string]any{"sid": sid, "text": strings.Repeat("x", MaxText+1)}},
		{"inbox-cancel", map[string]any{"sid": sid, "item": "msg_../x"}},
		{"permission-reply", map[string]any{"sid": sid, "request": "per_26fee5528001Bu35IsfpeIlUsy", "decision": "yes"}},
		{"form-reply", map[string]any{"sid": sid, "form": "frm_26fee67af001yjlge6HCQXYI1a", "answer": []string{"a"}}},
		{"model-list", map[string]any{"sid": "ses_../x"}},
		{"model-list", map[string]any{}},
		{"model-set", map[string]any{"sid": sid, "model": "gpt 5", "provider": "openai"}},
		{"model-set", map[string]any{"sid": sid, "model": "gpt-5\n", "provider": "openai"}},
		{"model-set", map[string]any{"sid": sid, "model": "gpt-5", "provider": ""}},
		{"model-set", map[string]any{"sid": sid, "model": "", "provider": "openai"}},
		{"model-set", map[string]any{"sid": sid, "model": "모델", "provider": "openai"}},
		{"model-set", map[string]any{"sid": sid, "model": strings.Repeat("m", 257), "provider": "openai"}},
		{"model-set", map[string]any{"sid": sid, "model": "gpt-5", "provider": "openai", "variant": "high\t"}},
		{"model-set", map[string]any{"sid": sid, "model": "gpt-5", "provider": "openai", "variant": strings.Repeat("v", 65)}},
		{"model-set", map[string]any{"sid": sid, "model": map[string]any{"id": "gpt-5"}, "provider": "openai"}},
		{"nope", map[string]any{"sid": sid}},
	} {
		if r := call(t, c.cmd, c.req); r.code != ExitMisuse || r.raw != "" {
			t.Fatalf("%s %v: exit %d %q", c.cmd, c.req, r.code, r.raw)
		}
	}
	var o, e bytes.Buffer
	if Run([]string{"probe", "--agent", "codex"}, nil, &o, &e) != ExitUnavailable || !strings.Contains(o.String(), Agent) {
		t.Fatalf("an agent ctl does not know falls back: %q", o.String())
	}
	if len(f.got) != 0 {
		t.Fatalf("a misuse reached the service: %v", f.got)
	}
}

// lines collects watch output.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
	c  chan map[string]any
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Write(p)
	for {
		s := l.b.String()
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s[:i]), &m); err != nil {
			panic(fmt.Sprintf("not JSON: %q", s[:i]))
		}
		if strings.Contains(s[:i], pw) {
			panic("the password got out")
		}
		l.c <- m
		l.b.Next(i + 1)
	}
	return len(p), nil
}

func next(t *testing.T, c chan map[string]any, typ string) map[string]any {
	t.Helper()
	for {
		select {
		case m := <-c:
			if m["type"] == typ {
				return m
			}
			if m["type"] == "end" && typ != "end" {
				t.Fatalf("watch ended: %v", m)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s line", typ)
		}
	}
}

func TestWatch(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	retryFor, pingEvery = 3*time.Second, time.Hour
	defer func() { retryFor, pingEvery = 30*time.Second, 20*time.Second }()
	out := &lines{c: make(chan map[string]any, 64)}
	stdinR, stdinW := io.Pipe()
	b, _ := json.Marshal(map[string]any{"sid": sid})
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"watch", "--agent", "opencode", "--stop-on-eof", "--b64", base64.RawURLEncoding.EncodeToString(b)}, stdinR, out, io.Discard)
	}()
	st := next(t, out.c, "state")
	if st["running"] != false || len(st["items"].([]any)) != 0 || st["version"] != "2.4.5" {
		t.Fatalf("first state: %v", st)
	}
	// An item of this session: a new state. Another session's event changes nothing.
	f.mu.Lock()
	f.inbox = append(f.inbox, map[string]any{"id": "msg_26fee7973001RxUmMRHgpBW3Nl", "type": "user", "delivery": "queue",
		"time": map[string]any{"created": 1}, "payload": map[string]any{"text": "Q1"}})
	f.running = true
	f.mu.Unlock()
	f.events <- "data: {\"type\":\"session.inbox.enqueued\",\"data\":{\"sessionID\":\"" + sid + "\",\"inboxID\":\"msg_26fee7973001RxUmMRHgpBW3Nl\"}}"
	st = next(t, out.c, "state")
	if st["running"] != true || st["items"].([]any)[0].(map[string]any)["text"] != "Q1" {
		t.Fatalf("after enqueue: %v", st)
	}
	f.mu.Lock()
	f.forms = []map[string]any{{"id": "frm_26fee67af001yjlge6HCQXYI1a", "sessionID": sid, "title": "Questions",
		"metadata": map[string]any{"kind": "question"}, "fields": []any{map[string]any{"key": "q0", "type": "string"}}}}
	f.mu.Unlock()
	f.events <- "data: {\"type\":\"form.created\",\"data\":{\"form\":{\"id\":\"frm_26fee67af001yjlge6HCQXYI1a\",\"sessionID\":\"" + sid + "\"}}}"
	st = next(t, out.c, "state")
	if fm := st["forms"].([]any); len(fm) != 1 || fm[0].(map[string]any)["kind"] != "question" {
		t.Fatalf("form: %v", st)
	}
	// The service restarts with a new password: watch waits, reads the registration again, goes on.
	f.mu.Lock()
	f.pw = "a-new-password-after-restart-000000000000"
	f.inbox = []map[string]any{}
	f.mu.Unlock()
	register(t, f.srv.URL, "a-new-password-after-restart-000000000000", 0o600)
	f.events <- "close"
	next(t, out.c, "wait")
	st = next(t, out.c, "state")
	if len(st["items"].([]any)) != 0 {
		t.Fatalf("after restart: %v", st)
	}
	// The app closes its side: watch ends at once.
	_ = stdinW.Close()
	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("stop: exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not end on end of input")
	}
}

func TestWatchGivesUpOnAGoneService(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	retryFor, pingEvery = 1500*time.Millisecond, time.Hour
	defer func() { retryFor, pingEvery = 30*time.Second, 20*time.Second }()
	out := &lines{c: make(chan map[string]any, 64)}
	b, _ := json.Marshal(map[string]any{"sid": sid})
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"watch", "--agent", "opencode", "--b64", base64.RawURLEncoding.EncodeToString(b)}, nil, out, io.Discard)
	}()
	next(t, out.c, "state")
	f.srv.CloseClientConnections()
	f.srv.Close()
	next(t, out.c, "wait")
	end := next(t, out.c, "end")
	if end["reason"] != Unreachable || <-done != ExitUnavailable {
		t.Fatalf("end: %v", end)
	}
}

func TestWatchEndsWhenTheChannelGoes(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	pingEvery = 50 * time.Millisecond
	defer func() { pingEvery = 20 * time.Second }()
	b, _ := json.Marshal(map[string]any{"sid": sid})
	r, w := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"watch", "--agent", "opencode", "--b64", base64.RawURLEncoding.EncodeToString(b)}, nil, w, io.Discard)
	}()
	buf := make([]byte, 4096)
	if _, err := r.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = r.Close() // the reader is gone: the next ping fails
	select {
	case code := <-done:
		if code != ExitFailed {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not end when its output went")
	}
}

func TestMessageIDs(t *testing.T) {
	seen := map[string]bool{}
	prev := ""
	for i := 0; i < 200; i++ {
		id := msgID()
		if !reMsg.MatchString(id) || len(id) != 30 || seen[id] || id[:16] < prev {
			t.Fatalf("id %q after %q", id, prev)
		}
		seen[id], prev = true, id[:16]
	}
}

func TestLoopback(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:49374":  "http://127.0.0.1:49374",
		"http://localhost:49374/": "http://127.0.0.1:49374",
		"http://[::1]:28894":      "http://[::1]:28894",
		"http://0.0.0.0:49374":    "",
		"http://127.0.0.1":        "",
		"http://u:p@127.0.0.1:1":  "",
		"http://127.0.0.1:1/x":    "",
		"http://10.0.0.2:49374":   "",
		"http://localhost.evil:1": "",
	} {
		got, ok := loopback(raw)
		if got != want || ok != (want != "") {
			t.Fatalf("%s: %q %v", raw, got, ok)
		}
	}
}

// A --standalone TUI's session is in the service's database too: ctl leaves it to the terminal
// while another live server process has it.
func TestSessionOfAnotherServer(t *testing.T) {
	f := newFake(t)
	d := home(t, f.srv.URL, 0o600)
	if err := os.MkdirAll(filepath.Join(d, ".simpleterm", "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	NoteServer(sid, os.Getpid()) // a live process that is not the service (pid 1 in the fake)
	expect(t, call(t, "probe", map[string]any{"sid": sid}), ExitUnavailable, Session)
	expect(t, call(t, "send", map[string]any{"sid": sid, "text": "x"}), ExitUnavailable, Session)
	NoteServer(sid, 1<<22+12345) // that process ended: the service may take the session
	expect(t, call(t, "probe", map[string]any{"sid": sid}), ExitOK, "")
	if !strings.Contains(fmt.Sprint(f.got), "/api/session/"+sid) {
		t.Fatal("probe did not ask the service")
	}
}
