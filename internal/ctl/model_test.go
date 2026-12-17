package ctl

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

const apiKey = "sk-ant-api03-a-secret-key-of-the-user-0123456789"

// info is a Model.Info as the service gives it [measured 2.4.5], with what ctl must never pass on.
func info(id, provider, name string, enabled bool, variants ...string) map[string]any {
	vs := []any{}
	for _, v := range variants {
		vs = append(vs, map[string]any{"id": v, "settings": map[string]any{"reasoningEffort": v},
			"headers": map[string]any{"x-variant-secret": "variant-header-secret"}})
	}
	return map[string]any{"id": id, "modelID": id + "-20261201", "providerID": provider, "name": name,
		"type": "chat", "family": "f", "package": "@ai-sdk/secret-package",
		"settings":     map[string]any{"apiKey": apiKey, "baseURL": "https://proxy.internal.example/v1"},
		"headers":      map[string]any{"authorization": "Bearer header-secret-token"},
		"body":         map[string]any{"metadata": "body-secret-value"},
		"capabilities": map[string]any{"tools": true}, "variants": vs, "time": map[string]any{"released": 1},
		"cost":   []any{map[string]any{"input": 31.4159}},
		"status": "active", "enabled": enabled, "limit": map[string]any{"context": 200000, "output": 64000}}
}

func TestModelList(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	f.dir = "/home/u/my project"
	f.model = map[string]any{"id": "claude-sonnet-5-5", "providerID": "anthropic", "variant": "high"}
	long := strings.Repeat("가", 300)
	many := []string{strings.Repeat("v", 65)}
	for i := 0; i < 40; i++ {
		many = append(many, fmt.Sprintf("v%d", i))
	}
	f.models = []map[string]any{
		info("claude-sonnet-5-5", "anthropic", "Claude Sonnet 5.5", true, "low", "high"),
		info("off-model", "anthropic", "Off", false, "high"),
		info("no-provider", "", "Nobody's", true),
		info("", "openai", "No id", true),
		info("has space", "openai", "Space", true),
		info("flint-v1.1-free", "opencode", long, true),
		info("many", "opencode", "Many", true, many...),
	}
	f.models[0]["status"] = "beta"
	r := call(t, "model-list", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	for _, secret := range []string{apiKey, "sk-ant", "proxy.internal", "header-secret", "body-secret", "variant-header-secret",
		"secret-package", "31.4159", "settings", "headers", "modelID", "capabilities", "reasoningEffort"} {
		if strings.Contains(r.raw+r.err, secret) {
			t.Fatalf("%q got out: %s", secret, r.raw)
		}
	}
	models := r.out["models"].([]any)
	if len(models) != 3 {
		t.Fatalf("only enabled models with an id and a provider: %s", r.raw)
	}
	m0 := models[0].(map[string]any)
	if len(m0) != 5 || m0["id"] != "claude-sonnet-5-5" || m0["provider"] != "anthropic" || m0["name"] != "Claude Sonnet 5.5" ||
		m0["status"] != "beta" || fmt.Sprint(m0["variants"]) != "[low high]" {
		t.Fatalf("model: %v", m0)
	}
	m1 := models[1].(map[string]any)
	if n := m1["name"].(string); n != strings.Repeat("가", maxModelName) || len(m1["variants"].([]any)) != 0 {
		t.Fatalf("a long name is cut at 200 characters, no variants is []: %v", m1)
	}
	if vs := models[2].(map[string]any)["variants"].([]any); len(vs) != maxVariants || vs[0] != "v0" {
		t.Fatalf("at most 32 variants of at most 64 bytes: %v", vs)
	}
	cur := r.out["current"].(map[string]any)
	if len(cur) != 3 || cur["id"] != "claude-sonnet-5-5" || cur["provider"] != "anthropic" || cur["variant"] != "high" {
		t.Fatalf("current: %v", cur)
	}
	// The list is the session's folder's (deepObject location[directory]).
	if got := fmt.Sprint(f.got); !strings.Contains(got, "GET /api/model?location%5Bdirectory%5D=%2Fhome%2Fu%2Fmy+project ") {
		t.Fatalf("the list is not of the session's folder: %v", f.got)
	}

	// No model yet: no current; a model without a variant: no variant.
	f.model = nil
	r = call(t, "model-list", map[string]any{"sid": sid})
	if _, has := r.out["current"]; has {
		t.Fatalf("a session with no model has no current: %s", r.raw)
	}
	f.model = map[string]any{"id": "flint-v1.1-free", "providerID": "opencode"}
	r = call(t, "model-list", map[string]any{"sid": sid})
	if cur := r.out["current"].(map[string]any); len(cur) != 2 {
		t.Fatalf("no variant: %s", r.raw)
	}

	// No folder: the service's own, without the query. At most 1000 models.
	f.dir, f.models = "", nil
	for i := 0; i < maxModels+5; i++ {
		f.models = append(f.models, info(fmt.Sprintf("m%d", i), "p", "M", true))
	}
	f.got = nil
	r = call(t, "model-list", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	if len(r.out["models"].([]any)) != maxModels || !strings.Contains(fmt.Sprint(f.got), "GET /api/model ") {
		t.Fatalf("%d models, %d requests", len(r.out["models"].([]any)), len(f.got))
	}

	// A session the service does not have.
	expect(t, call(t, "model-list", map[string]any{"sid": "ses_0000000000000000000000nope"}), ExitUnavailable, Session)
}

// A folder the service has not loaded yet lists no models at first [measured 2.4.5].
func TestModelListColdFolder(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	modelPoll = 10 * time.Millisecond
	defer func() { modelPoll = 150 * time.Millisecond }()
	f.models = []map[string]any{info("a", "p", "A", true)}
	f.coldModels = 1
	r := call(t, "model-list", map[string]any{"sid": sid})
	expect(t, r, ExitOK, "")
	if len(r.out["models"].([]any)) != 1 {
		t.Fatalf("a cold folder's list: %s", r.raw)
	}
	// No model at all stays an empty list, after one more ask.
	f.models = nil
	f.got = nil
	r = call(t, "model-list", map[string]any{"sid": sid})
	if r.code != ExitOK || len(r.out["models"].([]any)) != 0 || strings.Count(fmt.Sprint(f.got), "GET /api/model") != 2 {
		t.Fatalf("empty: %s %v", r.raw, f.got)
	}
}

func TestModelSet(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	r := call(t, "model-set", map[string]any{"sid": sid, "model": "gpt-5.5", "provider": "openai", "variant": "xhigh"})
	expect(t, r, ExitOK, "")
	if r.raw != "{\"v\":1,\"ok\":true}\n" {
		t.Fatalf("answer: %q", r.raw)
	}
	last := f.got[len(f.got)-1]
	if last != "POST /api/session/"+sid+"/model {\"model\":{\"id\":\"gpt-5.5\",\"providerID\":\"openai\",\"variant\":\"xhigh\"}}" {
		t.Fatalf("body: %s", last)
	}
	expect(t, call(t, "model-set", map[string]any{"sid": sid, "model": "openai/gpt-oss:20b", "provider": "lmstudio"}), ExitOK, "")
	if last = f.got[len(f.got)-1]; !strings.HasSuffix(last, " {\"model\":{\"id\":\"openai/gpt-oss:20b\",\"providerID\":\"lmstudio\"}}") {
		t.Fatalf("no variant: %s", last)
	}
	f.modelReply = 400
	expect(t, call(t, "model-set", map[string]any{"sid": sid, "model": "a", "provider": "b"}), ExitRefused, Invalid)
	f.modelReply = 500
	expect(t, call(t, "model-set", map[string]any{"sid": sid, "model": "a", "provider": "b"}), ExitFailed, Failed)
	f.modelReply = 0
	expect(t, call(t, "model-set", map[string]any{"sid": "ses_0000000000000000000000nope", "model": "a", "provider": "b"}), ExitUnavailable, Session)
	// The connection cut after the request: not known, never "no control here".
	f.cutModelSet = true
	expect(t, call(t, "model-set", map[string]any{"sid": sid, "model": "a", "provider": "b"}), ExitFailed, Failed)
}

// The model commands need model.list and session.switchModel in the service's API document;
// a service without them still does everything else, and probe says so in caps.
func TestModelCaps(t *testing.T) {
	f := newFake(t)
	home(t, f.srv.URL, 0o600)
	caps := func() string {
		r := call(t, "probe", map[string]any{"sid": sid})
		expect(t, r, ExitOK, "")
		return fmt.Sprint(r.out["caps"])
	}
	if c := caps(); c != "[send inbox interrupt permission form watch model]" {
		t.Fatalf("caps: %s", c)
	}
	for _, op := range []string{"model.list", "session.switchModel"} {
		f.dropOp = op
		if c := caps(); c != "[send inbox interrupt permission form watch]" {
			t.Fatalf("without %s: %s", op, c)
		}
		expect(t, call(t, "model-list", map[string]any{"sid": sid}), ExitUnavailable, Schema)
		f.got = nil
		expect(t, call(t, "model-set", map[string]any{"sid": sid, "model": "a", "provider": "b"}), ExitUnavailable, Schema)
		if strings.Contains(fmt.Sprint(f.got), "POST") {
			t.Fatalf("model-set reached the service without its operation: %v", f.got)
		}
		expect(t, call(t, "send", map[string]any{"sid": sid, "text": "still"}), ExitOK, "")
		expect(t, call(t, "inbox-list", map[string]any{"sid": sid}), ExitOK, "")
		expect(t, call(t, "interrupt", map[string]any{"sid": sid}), ExitOK, "")
	}
	out := &lines{c: make(chan map[string]any, 64)}
	stdinR, stdinW := io.Pipe()
	b, _ := json.Marshal(map[string]any{"sid": sid})
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"watch", "--agent", "opencode", "--stop-on-eof", "--b64", base64.RawURLEncoding.EncodeToString(b)}, stdinR, out, io.Discard)
	}()
	next(t, out.c, "state")
	_ = stdinW.Close()
	if code := <-done; code != ExitOK {
		t.Fatalf("watch without the model operations: exit %d", code)
	}
	// No document at all: the rest is judged by its answers, the model commands are not offered.
	f.dropOp, f.noDoc = "", true
	if c := caps(); c != "[send inbox interrupt permission form watch]" {
		t.Fatalf("without a document: %s", c)
	}
	expect(t, call(t, "model-list", map[string]any{"sid": sid}), ExitUnavailable, Schema)
}
