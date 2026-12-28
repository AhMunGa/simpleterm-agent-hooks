package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

func TestParseAsk(t *testing.T) {
	for _, c := range []struct {
		args []string
		want AskOpts
		err  string
	}{
		{[]string{"Deploy?"}, AskOpts{Question: "Deploy?", Timeout: 120}, ""},
		{[]string{"--title", "deploy.sh", "Deploy  to\tstaging?\n", "--timeout=30", "--json"},
			AskOpts{Question: "Deploy to staging?", Title: "deploy.sh", Timeout: 30, JSON: true}, ""},
		{[]string{"Which?", "--choices", " staging , prod,skip ", "--require-remote"},
			AskOpts{Question: "Which?", Timeout: 120, Choices: []string{"staging", "prod", "skip"}, RequireRemote: true}, ""},
		{[]string{"--choices=a,b", "--", "-1 left, go on?"}, AskOpts{Question: "-1 left, go on?", Timeout: 120, Choices: []string{"a", "b"}}, ""},
		{[]string{"x", "--title", ""}, AskOpts{Question: "x", Timeout: 120}, ""},
		{[]string{"--timeout", "3600", "x"}, AskOpts{Question: "x", Timeout: 3600}, ""},
		{[]string{"--help"}, AskOpts{Timeout: 120, Help: true}, ""},
		{nil, AskOpts{}, "no question"},
		{[]string{"a", "b"}, AskOpts{}, "one question"},
		{[]string{" \t\n"}, AskOpts{}, "empty"},
		{[]string{strings.Repeat("q", 501)}, AskOpts{}, "longer than 500"},
		{[]string{"x", "--title", strings.Repeat("t", 65)}, AskOpts{}, "title is longer"},
		{[]string{"x", "--timeout", "0"}, AskOpts{}, "--timeout is 1 to 3600"},
		{[]string{"x", "--timeout", "3601"}, AskOpts{}, "--timeout is 1 to 3600"},
		{[]string{"x", "--timeout", "1.5"}, AskOpts{}, "--timeout is 1 to 3600"},
		{[]string{"x", "--timeout"}, AskOpts{}, "needs a value"},
		{[]string{"x", "--choices", "a"}, AskOpts{}, "2 or 3"},
		{[]string{"x", "--choices", "a,b,c,d"}, AskOpts{}, "2 or 3"},
		{[]string{"x", "--choices", "a,,b"}, AskOpts{}, "empty"},
		{[]string{"x", "--choices", "Yes,yes"}, AskOpts{}, "twice"},
		{[]string{"x", "--choices", "a," + strings.Repeat("c", 65)}, AskOpts{}, "choice is longer"},
		{[]string{"x", "--json=1"}, AskOpts{}, "takes no value"},
		{[]string{"x", "--json", "--json"}, AskOpts{}, "given twice"},
		{[]string{"x", "-y"}, AskOpts{}, "unknown option -y"},
		{[]string{"x", "--yes"}, AskOpts{}, "unknown option --yes"},
		// --option: one choice each, commas and all.
		{[]string{"--option", "Yes, proceed", "--option=No, wait", "Continue?"},
			AskOpts{Question: "Continue?", Timeout: 120, Choices: []string{"Yes, proceed", "No, wait"}}, ""},
		{[]string{"계속할까요?", "--option", " 네, 진행 ", "--option", "아니요,  잠시만요", "--option", "a,b,c"},
			AskOpts{Question: "계속할까요?", Timeout: 120, Choices: []string{"네, 진행", "아니요, 잠시만요", "a,b,c"}}, ""},
		{[]string{"x", "--option", "a"}, AskOpts{}, "--option is given 2 or 3 times"},
		{[]string{"x", "--option", "a", "--option", "b", "--option", "c", "--option", "d"}, AskOpts{}, "--option is given 2 or 3 times"},
		{[]string{"x", "--option", "a", "--choices", "b,c"}, AskOpts{}, "--choices and --option do not go together"},
		{[]string{"x", "--choices", "b,c", "--option", "a", "--option", "d"}, AskOpts{}, "do not go together"},
		{[]string{"x", "--option", "Yes", "--option", "yes"}, AskOpts{}, "twice"},
		{[]string{"x", "--option", "a", "--option", " \t"}, AskOpts{}, "empty"},
		{[]string{"x", "--option", "a", "--option", strings.Repeat("c", 65)}, AskOpts{}, "choice is longer"},
		{[]string{"x", "--option"}, AskOpts{}, "--option needs a value"},
	} {
		got, err := ParseAsk(c.args)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: %v, want an error with %q", c.args, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(c.want)
		if !bytes.Equal(g, w) {
			t.Errorf("%q: %s, want %s", c.args, g, w)
		}
	}
}

func TestAskLine(t *testing.T) {
	u := func(r rune) string { return string(r) }
	for in, want := range map[string]string{
		"  a \t b\r\n c  ":                                 "a b c",
		"x\x00\x1b[31my\x7f":                               "x[31my",
		"a" + u(0x2028) + "b" + u(0x85) + "c":              "a b c",
		u(0x202e) + "evil" + u(0x2066) + " ok" + u(0xfeff): "evil ok",
		"caf\xe9 \xc3\xa9":                                 "caf " + u(0xe9),
		"한국어  질문":                                          "한국어 질문",
		"\"quoted\" \\ back":                               "\"quoted\" \\ back",
		"":                                                 "",
	} {
		if got := askLine(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestAskTyped(t *testing.T) {
	yes, no := askAnswer{yes: true, pick: -1}, askAnswer{pick: -1}
	for _, c := range []struct {
		line    string
		choices []string
		want    askAnswer
		ok      bool
	}{
		{"y\n", nil, yes, true}, {" YES \r\n", nil, yes, true}, {"n\n", nil, no, true}, {"No", nil, no, true},
		{"\n", nil, no, true}, {"", nil, no, true}, {"maybe\n", nil, askAnswer{}, false}, {"1\n", nil, askAnswer{}, false},
		{"2\n", []string{"a", "b", "c"}, askAnswer{yes: true, pick: 1}, true},
		{" PROD\n", []string{"staging", "prod"}, askAnswer{yes: true, pick: 1}, true},
		{"4\n", []string{"a", "b", "c"}, askAnswer{}, false},
		{"0\n", []string{"a", "b"}, askAnswer{}, false},
		{"\n", []string{"a", "b"}, askAnswer{}, false},
		{"y\n", []string{"a", "b"}, askAnswer{}, false},
	} {
		got, ok := askTyped(c.line, c.choices)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%q %q: %+v %v, want %+v %v", c.line, c.choices, got, ok, c.want, c.ok)
		}
	}
}

func TestAskOut(t *testing.T) {
	ch := AskOpts{Choices: []string{"staging", "prod \"x\""}}
	for _, c := range []struct {
		a      askAnswer
		o      AskOpts
		source string
		code   int
		out    string
	}{
		{askAnswer{yes: true, pick: -1}, AskOpts{}, "remote", 0, ""},
		{askAnswer{pick: -1}, AskOpts{}, "tty", 1, ""},
		{askAnswer{yes: true, pick: 1}, ch, "remote", 0, "prod \"x\"\n"},
		{askAnswer{pick: -1}, ch, "remote", 1, ""},
		{askAnswer{yes: true, pick: -1}, AskOpts{JSON: true}, "remote", 0, "{\"decision\":\"allow\",\"choice\":null,\"source\":\"remote\"}\n"},
		{askAnswer{pick: -1}, AskOpts{JSON: true}, "tty", 1, "{\"decision\":\"deny\",\"choice\":null,\"source\":\"tty\"}\n"},
		{askAnswer{yes: true, pick: 1}, AskOpts{JSON: true, Choices: ch.Choices}, "tty", 0, "{\"decision\":\"allow\",\"choice\":\"prod \\\"x\\\"\",\"source\":\"tty\"}\n"},
	} {
		var b bytes.Buffer
		if code := askOut(c.a, c.o, c.source, &b); code != c.code || b.String() != c.out {
			t.Errorf("%+v %+v: %d %q, want %d %q", c.a, c.o, code, b.String(), c.code, c.out)
		}
	}
}

// askHome is a home folder with the program's test overrides on.
func askHome(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("USERPROFILE", d)
	old := sys.Testing
	sys.Testing = true
	t.Cleanup(func() { sys.Testing = old })
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	// A test's temp HOME has no macOS login keychain; tests of locked sessions override this.
	t.Setenv("SIMPLETERM_HOOK_TEST_KEYCHAIN", "open")
	// The tests may be run by an agent that is another's worker: theirs are not (subordinate).
	t.Setenv("SIMPLETERM_SUBAGENT", "")
	t.Setenv("SIMPLETERM_TEAM", "")
	// No session of a test was spoken to; the tests of the levels clear it.
	t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "needs-reply")
	t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", "none")
	t.Setenv("SIMPLETERM_HOOK_TEST_RID", "0123456789abcdef")
	t.Setenv("SIMPLETERM_HOOK_TEST_NONCE", "ffeeddccbbaa99887766554433221100")
	// An alert goes to the relays at once.
	t.Setenv("SIMPLETERM_HOOK_TEST_SEEN", "0")
	t.Setenv("SIMPLETERM_HOOK_TEST_SEATS_WAIT", "0.001")
	t.Setenv("SIMPLETERM_HOOK_TEST_TS", "1793232000")
	t.Setenv("SIMPLETERM_HOOK_TEST_TMS", "1793232000123")
	placeEnv(t)
	return d
}

// placeEnv sets the variables the tab detection reads (if/hook-tab-identity) to kv, pairs of a
// name and its value, and empties the rest: the terminal that runs the tests names none.
func placeEnv(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{"TMUX", "TMUX_PANE", "STY", "HERDR_ENV", "HERDR_PANE_ID", "HERDR_SESSION", "LC_SIMPLETERM_TAB", "SIMPLETERM"} {
		t.Setenv(k, "")
	}
	for k := 0; k+1 < len(kv); k += 2 {
		t.Setenv(kv[k], kv[k+1])
	}
}

func askLink(tunnel bool) *links.Link {
	return &links.Link{File: "x", URL: "http://127.0.0.1:1", ID: strings.Repeat("a1", 16), Secret: strings.Repeat("b2", 32),
		Enc: strings.Repeat("c3", 32), Mac: strings.Repeat("d4", 32), Label: "dev-box", Tunnel: tunnel}
}

// askPlain is the request's plaintext for a link, and what a decision through it is judged by.
func askPlain(t *testing.T, o AskOpts, l *links.Link) (*asker, string, map[string]any, wire.Meta) {
	t.Helper()
	a := &asker{h: New("ask", ""), o: o}
	ev := a.prep()
	e := a.h.newEvent(ev, a.h.Rid)
	e.Nonce = newNonce()
	p, m := a.h.plain(l, e)
	var j map[string]any
	if err := json.Unmarshal([]byte(p), &j); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return a, ev, j, m
}

func TestAskRequest(t *testing.T) {
	askHome(t)
	// Asked in a tmux pane: the request says where (if/event-v2#script), each field on its own paths.
	placeEnv(t, "TMUX", "/tmp/tmux-501/default,4242,0", "TMUX_PANE", "%7")
	wd, _ := os.Getwd()
	tunnel, relay := askLink(true), askLink(false)
	// A yes or no: a permission whose window is other, approve and deny everywhere.
	for _, l := range []*links.Link{tunnel, relay} {
		a, ev, j, m := askPlain(t, AskOpts{Question: "Deploy to \"staging\"?", Title: "deploy.sh", Timeout: 120}, l)
		req, _ := j["req"].(map[string]any)
		if ev != "permission" || j["ev"] != "permission" || j["app"] != "script" || j["msg"] != "deploy.sh: Deploy to \"staging\"?" ||
			j["nonce"] != "ffeeddccbbaa99887766554433221100" || j["fmt"] != float64(2) || j["host"] != "dev-box" {
			t.Errorf("tunnel %v: %v", l.Tunnel, j)
		}
		// No field of an agent session: it is no agent's.
		for _, k := range []string{"sid", "tid", "sub", "turn", "st", "alerts", "alerts_skipped", "title", "cut", "av", "msess"} {
			if _, has := j[k]; has {
				t.Errorf("tunnel %v: %s is sent: %v", l.Tunnel, k, j)
			}
		}
		tab, _ := json.Marshal(j["tab"])
		if j["mux"] != "tmux" || j["pane"] != "%7" || j["cwd"] != filepath.Base(wd) {
			t.Errorf("tunnel %v: no place: %v", l.Tunnel, j)
		}
		if l.Tunnel && (j["dir"] != wd || j["msock"] != "/tmp/tmux-501/default" || string(tab) != "{\"st\":\"c\",\"why\":\"mux\"}" || j["tms"] == nil) {
			t.Errorf("tunnel: %v", j)
		}
		if !l.Tunnel && (j["dir"] != nil || j["msock"] != nil || j["tab"] != nil || j["tms"] != nil) {
			t.Errorf("relay: a tunnel's field: %v", j)
		}
		ask, _ := req["ask"].(map[string]any)
		can, _ := json.Marshal(req["can"])
		if req["id"] != "st-0123456789abcdef" || req["win"] != "other" || req["tool"] != "deploy.sh" || req["wait"] != "shared" ||
			ask["text"] != "Deploy to \"staging\"?" || string(can) != "[\"allow\",\"deny\"]" {
			t.Errorf("tunnel %v: req %v", l.Tunnel, req)
		}
		if m.Req != "st-0123456789abcdef" || strings.Join(m.Can, ",") != "allow,deny" || m.Win != "other" {
			t.Errorf("meta %+v", m)
		}
		if a.title != "deploy.sh" {
			t.Errorf("title %q", a.title)
		}
	}
	// Choices: one question, decidable on every link.
	o := AskOpts{Question: "Which environment?", Title: "deploy.sh", Timeout: 120, Choices: []string{"staging", "prod", "skip"}}
	for _, l := range []*links.Link{tunnel, relay} {
		_, ev, j, m := askPlain(t, o, l)
		req, _ := j["req"].(map[string]any)
		qs, _ := json.Marshal(req["ask"])
		can, _ := json.Marshal(req["can"])
		if ev != "question" || j["ev"] != "question" || j["nonce"] == nil || req["win"] != "question" || req["tool"] != "deploy.sh" ||
			req["wait"] != "shared" || string(can) != "[\"answer\",\"deny\"]" {
			t.Errorf("tunnel %v: %v", l.Tunnel, j)
		}
		want := "{\"qs\":[{\"q\":\"Which environment?\",\"h\":\"deploy.sh\",\"multi\":false,\"free\":false,\"opts\":[{\"l\":\"staging\"},{\"l\":\"prod\"},{\"l\":\"skip\"}]}]}"
		var w any
		_ = json.Unmarshal([]byte(want), &w)
		if wb, _ := json.Marshal(w); string(qs) != string(wb) {
			t.Errorf("tunnel %v: ask %s, want %s", l.Tunnel, qs, want)
		}
		if m.Qs != 1 || strings.Join(m.Can, ",") != "answer,deny" || m.Win != "question" {
			t.Errorf("meta %+v", m)
		}
	}
	// The longest request fits a relay's budget with every choice left, with the longest place a
	// relay carries too (a herdr pane and session of 64 characters each).
	placeEnv(t, "HERDR_ENV", "1", "HERDR_PANE_ID", strings.Repeat("w3:p152-", 8), "HERDR_SESSION", strings.Repeat("main_", 12)+"work")
	long := AskOpts{Question: strings.Repeat("긴 질문 ", 62), Title: strings.Repeat("제", 64), Timeout: 120,
		Choices: []string{strings.Repeat("가", 64), strings.Repeat("나", 64), strings.Repeat("다", 64)}}
	a, _, _, m := askPlain(t, long, relay)
	e := a.h.newEvent("question", a.h.Rid)
	e.Nonce = newNonce()
	p, _ := a.h.plain(relay, e)
	var j map[string]any
	_ = json.Unmarshal([]byte(p), &j)
	opts := j["req"].(map[string]any)["ask"].(map[string]any)["qs"].([]any)[0].(map[string]any)["opts"].([]any)
	if len(p) > wire.RelayMax || len(opts) != 3 || strings.Join(m.Can, ",") != "answer,deny" {
		t.Errorf("long on a relay: %d bytes, %d options, can %v: %s", len(p), len(opts), m.Can, p)
	}
	if cut, _ := j["cut"].(map[string]any); j["mux"] != "herdr" || j["pane"] != strings.Repeat("w3:p152-", 8) || j["msess"] != strings.Repeat("main_", 12)+"work" || cut["msess"] != nil {
		t.Errorf("long on a relay: place %v %v %v, cut %v", j["mux"], j["pane"], j["msess"], j["cut"])
	}
	// A question a relay shows whole (120 syllables, if/relay-push-buttons#choices) keeps every
	// choice there with the longest title and choices, asked in a tmux or a herdr pane: the place
	// costs no choice (a longer question is cut there anyway).
	for _, place := range [][]string{
		{"TMUX", "/tmp/tmux-501/default,4242,0", "TMUX_PANE", "%12"},
		{"HERDR_ENV", "1", "HERDR_PANE_ID", "w3:p152", "HERDR_SESSION", "main"},
	} {
		placeEnv(t, place...)
		o := AskOpts{Question: string([]rune(strings.Repeat("배포를계속할까요", 15))), Title: strings.Repeat("제", 64), Timeout: 120,
			Choices: []string{strings.Repeat("가", 64), strings.Repeat("나", 64), strings.Repeat("다", 64)}}
		p, j := relayPlain(t, o, relay)
		q0 := firstQ(j)
		if len(p) > wire.RelayMax || len(q0["opts"].([]any)) != 3 || q0["q"] != o.Question || j["mux"] == nil || j["pane"] == nil ||
			(place[0] == "HERDR_ENV" && j["msess"] != "main") {
			t.Errorf("%s: %d bytes: %s", place[0], len(p), p)
		}
	}
}

// dext is a decision extension's plaintext (if/event-decision#dext-plaintext).
func dext(rid, nonce, decision, req, act string, more string) string {
	return "{\"v\":1,\"fmt\":2,\"rid\":\"" + rid + "\",\"nonce\":\"" + nonce + "\",\"decision\":\"" + decision + "\",\"req\":\"" + req +
		"\",\"act\":\"" + act + "\"" + more + ",\"ts\":1793232000}"
}

func TestAskDecisions(t *testing.T) {
	askHome(t)
	const rid, nonce, id = "0123456789abcdef", "ffeeddccbbaa99887766554433221100", "st-0123456789abcdef"
	judge := func(o AskOpts, l *links.Link, v verdict) (askAnswer, string) {
		a, _, _, m := askPlain(t, o, l)
		k := &reqLink{l: l, meta: m, rid: rid, nonce: nonce}
		r := &request{h: a.h, id: id, ctx: context.Background(), links: []*reqLink{k}, w: untold{}}
		c, res := r.judge(k, v)
		if res != "apply" {
			return askAnswer{}, res
		}
		ans, ok := askDecided(c, a.h.Facts, len(o.Choices))
		if !ok {
			return askAnswer{}, "not-a-choice"
		}
		return ans, res
	}
	yn, ch := AskOpts{Question: "Deploy?", Timeout: 120}, AskOpts{Question: "Which?", Timeout: 120, Choices: []string{"a", "b \"q\"", "c"}}
	tunnel, relay := askLink(true), askLink(false)
	pick := func(n string) string { return ",\"answers\":[{\"q\":0,\"pick\":[" + n + "]}]" }
	for _, c := range []struct {
		name string
		o    AskOpts
		l    *links.Link
		v    verdict
		want askAnswer
		res  string
	}{
		{"approve (a notification's button: no extension)", yn, relay, verdict{r: "allow", x: "none"}, askAnswer{yes: true, pick: -1}, "apply"},
		{"deny", yn, relay, verdict{r: "deny", x: "none"}, askAnswer{pick: -1}, "apply"},
		{"approve with its extension", yn, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "allow", "")}, askAnswer{yes: true, pick: -1}, "apply"},
		{"deny with its extension", yn, tunnel, verdict{r: "deny", x: "ok", p: dext(rid, nonce, "deny", id, "deny", "")}, askAnswer{pick: -1}, "apply"},
		{"a scope this request has not", yn, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "allow_scope", ",\"scope\":0")}, askAnswer{}, "bad"},
		{"another request", yn, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id+"0", "allow", "")}, askAnswer{}, "changed"},
		{"another nonce", yn, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, strings.Repeat("0", 32), "allow", id, "allow", "")}, askAnswer{}, "bad"},
		{"a signature that does not match", yn, tunnel, verdict{r: "invalid", x: "none"}, askAnswer{}, "bad"},
		{"the second choice", ch, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", pick("1"))}, askAnswer{yes: true, pick: 1}, "apply"},
		{"the third choice from a relay", ch, relay, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", pick("2"))}, askAnswer{yes: true, pick: 2}, "apply"},
		{"no choice: deny", ch, relay, verdict{r: "deny", x: "none"}, askAnswer{pick: -1}, "apply"},
		{"an allow without the choice", ch, relay, verdict{r: "allow", x: "none"}, askAnswer{}, "window"},
		{"a choice that is not there", ch, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", pick("3"))}, askAnswer{}, "bad"},
		{"two choices", ch, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", pick("0,1"))}, askAnswer{}, "not-a-choice"},
		{"typed text", ch, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", ",\"answers\":[{\"q\":0,\"text\":\"d\"}]")}, askAnswer{}, "not-a-choice"},
		{"an answer to a yes or no", yn, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "answer", pick("0"))}, askAnswer{}, "bad"},
		{"allow for choices", ch, tunnel, verdict{r: "allow", x: "ok", p: dext(rid, nonce, "allow", id, "allow", "")}, askAnswer{}, "bad"},
		{"no decision", yn, tunnel, verdict{r: "none", x: "none"}, askAnswer{}, "none"},
	} {
		got, res := judge(c.o, c.l, c.v)
		if res != c.res || got != c.want {
			t.Errorf("%s: %+v %s, want %+v %s", c.name, got, res, c.want, c.res)
		}
	}
}

func TestAskScript(t *testing.T) {
	askHome(t)
	proc := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PROC", proc)
	pp := strconv.Itoa(os.Getppid())
	for _, c := range []struct {
		comm string
		args []string
		want string
	}{
		{"bash", []string{"bash", "./deploy.sh"}, "deploy.sh"},
		{"sh", []string{"/bin/sh", "-e", "/opt/ci/release.sh", "x"}, "release.sh"},
		{"bash", []string{"bash", "-o", "pipefail", "/srv/run.sh"}, "run.sh"},
		{"zsh", []string{"-zsh"}, ""},
		{"bash", []string{"bash", "-c", "simpleterm ask x"}, ""},
		{"python3", []string{"python3", "job.py"}, ""},
		{"powershell", []string{"powershell", "-NoProfile", "-File", "C:\\ops\\Deploy.ps1"}, "Deploy.ps1"},
		{"pwsh", []string{"pwsh", "-Command", "x.ps1"}, ""},
		{"cmd", []string{"C:\\Windows\\system32\\cmd.exe", "/d", "/s", "/c", "simpleterm ask x"}, ""},
		{"cmd", []string{"cmd", "/q", "/k", "ops\\deploy.bat"}, ""},
	} {
		d := filepath.Join(proc, pp)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "stat"), []byte(pp+" ("+c.comm+") S 1 1 1"), 0o600)
		_ = os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.Join(c.args, "\x00")+"\x00"), 0o600)
		if got := askScript(); got != c.want {
			t.Errorf("%q: %q, want %q", c.args, got, c.want)
		}
	}
}

// The guard ends the request on every link when the program ends without a word, and does
// nothing when it said end.
func TestAskGuard(t *testing.T) {
	home := askHome(t)
	plain := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.URL.Path+" "+string(b))
		mu.Unlock()
		_, _ = io.WriteString(w, "{\"ok\":true,\"push\":\"suppressed\"}")
	}))
	defer srv.Close()
	ld := filepath.Join(home, ".simpleterm", "links")
	if err := sys.MkPrivate(ld, filepath.Join(home, ".simpleterm", "run")); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("e7", 16)
	conf := "v=1\nrelay=" + srv.URL + "\nlink=" + id + "\nsecret=" + strings.Repeat("f8", 32) + "\nenc=" + strings.Repeat("a9", 32) +
		"\nmac=" + strings.Repeat("ba", 32) + "\nlabel=dev-box\nkind=tunnel\n"
	if err := os.WriteFile(filepath.Join(ld, id+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(say string) []string {
		mu.Lock()
		got = nil
		mu.Unlock()
		a := &asker{h: New("ask", ""), o: AskOpts{Question: "Deploy?", Timeout: 60}}
		a.prep()
		to := []Addressed{{filepath.Join(ld, id+".conf"), a.h.resultEvent(noClaim, "req", "st-0123456789abcdef", a.h.Rid, "gone", "")}}
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stdin
		os.Stdin = rd
		defer func() { os.Stdin = old; _ = rd.Close() }()
		done := make(chan struct{})
		go func() {
			a.h.askGuard(&Job{To: to, N: time.Now().Add(time.Minute).Unix()})
			close(done)
		}()
		if say != "" {
			_, _ = wr.WriteString(say)
		}
		_ = wr.Close()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the guard did not end")
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
	if g := run("end\n"); len(g) != 0 {
		t.Errorf("after end: %v", g)
	}
	g := run("")
	if len(g) != 1 || !strings.HasPrefix(g[0], "/v1/ingest {\"v\":1,") || !strings.Contains(g[0], "\"ev\":\"resolved\"") {
		t.Fatalf("without a word: %v", g)
	}
	es, _ := os.ReadDir(plain)
	var p string
	for _, e := range es {
		if strings.Contains(e.Name(), ".resolved.") {
			b, _ := os.ReadFile(filepath.Join(plain, e.Name()))
			p = string(b)
		}
	}
	var j struct {
		Ev, App string
		Res     map[string]string
		TS      int64
	}
	if err := json.Unmarshal([]byte(p), &j); err != nil || j.Ev != "resolved" || j.App != "script" ||
		j.Res["scope"] != "req" || j.Res["out"] != "gone" || j.Res["rrid"] != "0123456789abcdef" || j.Res["req"] != "st-0123456789abcdef" {
		t.Errorf("the end: %s %v", p, err)
	}
	// Its time is when it went, not when the request was made.
	if n := time.Now().Unix(); j.TS < n-60 || j.TS > n+60 {
		t.Errorf("ts %d, now %d", j.TS, n)
	}
}
