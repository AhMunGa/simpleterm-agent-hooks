package wire

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

// The field limits of 0.15.0 (if/event-v2-limits#field-limits): a Hangul syllable or a CJK
// character is 3 bytes, so the relay's question holds 120 of them, an option and a scope 42.
func TestCJKFieldLimits(t *testing.T) {
	for p, w := range map[string]lim{
		"req.ask.qs.#.q": {600, 360}, "req.ask.qs.#.h": {96, 64}, "req.ask.qs.#.opts.#.l": {300, 128},
		"req.scopes.#.label": {300, 128},
		"req.ask.desc":       {1024, 200}, "req.ask.msg": {1024, 200},
	} {
		if strLim[p] != w {
			t.Errorf("%s: %v, want %v", p, strLim[p], w)
		}
	}
	for p, l := range strLim {
		if l.relay > 0 && l.tunnel > 0 && l.relay > l.tunnel {
			t.Errorf("%s: a relay may carry more than a tunnel: %v", p, l)
		}
	}
}

// claudeQuestion is the request of Claude Code's AskUserQuestion with one question.
func claudeQuestion(q, h string, opts ...string) Spec {
	var os []string
	for _, o := range opts {
		os = append(os, "{§label§:§"+o+"§,§description§:§설명 "+o+"§}")
	}
	in := strings.ReplaceAll("{§session_id§:§872e63d5-f55f-46fa-93db-a0062d1259fb§,§hook_event_name§:§PermissionRequest§,"+
		"§tool_name§:§AskUserQuestion§,§tool_input§:{§questions§:[{§question§:§"+q+"§,§header§:§"+h+"§,§multiSelect§:false,"+
		"§options§:["+strings.Join(os, ",")+"]}]}}", "§", "\"")
	return MakeSpec(jsonx.Facts(in), []Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"},
		{K: "sid", V: "872e63d5-f55f-46fa-93db-a0062d1259fb"}, {K: "pv", V: "0.15.0"}, {K: "mux", V: "tmux"}, {K: "pane", V: "%12"}})
}

// build makes a decidable copy, with the longest wait_sec there is (simpleterm ask --timeout 3600) and, as every event of a
// session, with its number and when its bell was turned: every budget below holds with them.
func build(t *testing.T, sp Spec, ev, msg string, tunnel bool) (string, map[string]any) {
	t.Helper()
	sp.Lines = append(slices.Clone(sp.Lines), jsonx.Line{P: "seat", T: 's', V: "0123456789abcdef"}, jsonx.Line{P: "chosen", T: 'r', V: "1793232000"})
	p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: ev, App: "claude-code", Host: "dev-box", Cwd: "my-project", HasMsg: true,
		Msg: msg, TS: "1793232000", Spec: &sp, Tunnel: tunnel, Decide: true, Nonce: "ffeeddccbbaa99887766554433221100", WaitSec: maxWaitSec})
	var j map[string]any
	if err := json.Unmarshal([]byte(p), &j); err != nil || !utf8.ValidString(p) {
		t.Fatalf("not JSON: %v: %s", err, p)
	}
	if j["wait_sec"] != float64(maxWaitSec) {
		t.Errorf("wait_sec %v: %s", j["wait_sec"], p[max(0, len(p)-120):])
	}
	return p, j
}

// maxWaitSec is the longest wait a decidable copy names: simpleterm ask --timeout 3600 (the agents'
// waits are 540 s at most).
const maxWaitSec = 3600

// A Korean question of 60 to 120 syllables with up to 4 options of up to 42 syllables reaches a
// relay whole: nothing under req.ask.qs is cut, so a phone may show its options as buttons
// (if/relay-push-buttons#choices). Before 0.15.0 a relay cut such a question at 160 bytes.
func TestCJKQuestionOnARelay(t *testing.T) {
	syl := []rune(strings.Repeat("데이터베이스를어느쪽으로옮길까요", 10))
	for _, n := range []int{60, 80, 100, 110, 120} {
		for _, opts := range [][]string{
			{"네", "아니요"},
			{"PostgreSQL로 옮기기", "SQLite 그대로 두기", "나중에 다시 묻기"},
			{strings.Repeat("가", 42), strings.Repeat("나", 42), strings.Repeat("다", 42), strings.Repeat("라", 42)},
		} {
			q, h := string(syl[:n]), strings.Repeat("헤", 21)
			sp := claudeQuestion(q, h, opts...)
			for _, tunnel := range []bool{false, true} {
				p, j := build(t, sp, "question", q, tunnel)
				if budget := map[bool]int{false: RelayMax, true: TunnelMax}[tunnel]; len(p) > budget {
					t.Errorf("%d syllables, %d options, tunnel %v: %d bytes", n, len(opts), tunnel, len(p))
				}
				cut, _ := j["cut"].(map[string]any)
				for k := range cut {
					if strings.HasPrefix(k, "req.ask.qs") {
						t.Errorf("%d syllables, %d options, tunnel %v: %s cut (%v)", n, len(opts), tunnel, k, cut)
					}
				}
				qs := j["req"].(map[string]any)["ask"].(map[string]any)["qs"].([]any)
				q0 := qs[0].(map[string]any)
				if len(qs) != 1 || q0["q"] != q || q0["h"] != h || len(q0["opts"].([]any)) != len(opts) {
					t.Errorf("%d syllables, tunnel %v: %v", n, tunnel, q0)
				}
				for k, o := range q0["opts"].([]any) {
					if o.(map[string]any)["l"] != opts[k] {
						t.Errorf("%d syllables, tunnel %v: option %d %v", n, tunnel, k, o)
					}
				}
			}
		}
	}
}

// Over the new limits a string is cut between characters (never inside a syllable), and the cut
// records the size before it.
func TestCJKCuts(t *testing.T) {
	q := strings.Repeat("가", 125) // 375 bytes
	sp := claudeQuestion(q, strings.Repeat("헤", 22), strings.Repeat("나", 43), "아니요")
	_, j := build(t, sp, "question", "q", false)
	q0 := j["req"].(map[string]any)["ask"].(map[string]any)["qs"].([]any)[0].(map[string]any)
	cut := j["cut"].(map[string]any)
	if q0["q"] != strings.Repeat("가", 120) || q0["h"] != strings.Repeat("헤", 21) ||
		q0["opts"].([]any)[0].(map[string]any)["l"] != strings.Repeat("나", 42) {
		t.Errorf("cut to %v", q0)
	}
	for k, n := range map[string]float64{"req.ask.qs.0.q": 375, "req.ask.qs.0.h": 66, "req.ask.qs.0.opts.0.l": 129} {
		if cut[k] != n {
			t.Errorf("cut %s: %v, want %v (%v)", k, cut[k], n, cut)
		}
	}
	// A scope's label: 42 syllables on a relay.
	in := "{§tool_name§:§Bash§,§tool_input§:{§command§:§npm test§},§permission_suggestions§:[{§type§:§addRules§," +
		"§rules§:[{§toolName§:§Bash§,§ruleContent§:§" + strings.Repeat("규", 40) + "§}],§behavior§:§allow§,§destination§:§localSettings§}]}"
	sp = MakeSpec(jsonx.Facts(strings.ReplaceAll(in, "§", "\"")), []Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"}})
	_, j = build(t, sp, "permission", "approve Bash: npm test", false)
	s := j["req"].(map[string]any)["scopes"].([]any)[0].(map[string]any)
	if want := "Bash(" + strings.Repeat("규", 40) + ")"; s["label"] != want || j["cut"] != nil {
		t.Errorf("scope %v, cut %v", s, j["cut"])
	}
}

// What a tool approval approves is cut in its middle, never at its end, and says how much is left
// out; a relay carries at least 1200 bytes of it beside all else a session sends.
func TestApprovedText(t *testing.T) {
	start, end := "cd app && npm ci && ", " && git push origin main --force-with-lease"
	command := func(n int) string { return start + strings.Repeat("x", n-len(start)-len(end)) + end }
	spec := func(tool, input string) Spec {
		return MakeSpec(jsonx.Facts(`{"tool_name":"`+tool+`","tool_input":`+input+`,"permission_suggestions":[{"type":"addRules",`+
			`"rules":[{"toolName":"Bash","ruleContent":"npm ci *"}],"behavior":"allow","destination":"localSettings"}]}`),
			[]Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"}, {K: "pv", V: "0.20.0"}, {K: "av", V: "2.1.353"},
				{K: "sid", V: "872e63d5-f55f-46fa-93db-a0062d1259fb"}, {K: "mux", V: "herdr"}, {K: "pane", V: "w1:p3"}, {K: "msess", V: "work"}})
	}
	for _, n := range []int{100, 1200, 1300, 2000, 9000, 60000} {
		cmd := command(n)
		in := `{"command":"` + cmd + `","description":"` + strings.Repeat("설명", 60) + `"}`
		for _, tunnel := range []bool{false, true} {
			p, j := build(t, spec("Bash", in), "permission", "approve Bash: "+cmd, tunnel)
			got := j["req"].(map[string]any)["ask"].(map[string]any)["cmd"].(string)
			whole := 1200
			if tunnel {
				whole = 8192
			}
			if env := (len(p)/16+1)*16*4/3 + 4 + 128; !tunnel && env > 3072 {
				t.Errorf("%d bytes: an envelope of %d", n, env)
			}
			if n <= whole {
				if got != cmd {
					t.Errorf("%d bytes, tunnel %v: cut to %d", n, tunnel, len(got))
				}
				continue
			}
			cut, _ := j["cut"].(map[string]any)
			if got == cmd {
				if cut["req.ask.cmd"] != nil {
					t.Errorf("%d bytes, tunnel %v: whole, and recorded as cut", n, tunnel)
				}
				continue
			}
			at := strings.Index(got, " … ")
			var left int
			if _, err := fmt.Sscanf(got[max(at, 0):], " … %d characters … ", &left); err != nil || !strings.HasPrefix(got, start) ||
				!strings.HasSuffix(got, end) || len(got)-len(jsonx.Gap(left))+left != n || len(got) < whole-60 || cut["req.ask.cmd"] != float64(n) {
				t.Errorf("%d bytes, tunnel %v: %q … %q, %d left out, cut %v (%v)", n, tunnel, got[:30], got[len(got)-50:], left, cut, err)
			}
		}
	}
	// A long command costs nothing else its place on a relay: with 401 bytes and with 60000 the
	// same scopes, other requests, buttons and description are there, up to the largest of each.
	seat := []Param{{K: "rid", V: "0123456789abcdef"}, {K: "pv", V: "0.20.0"}, {K: "av", V: "2.1.353"},
		{K: "sid", V: "872e63d5-f55f-46fa-93db-a0062d1259fb"}, {K: "mux", V: "herdr"}, {K: "pane", V: "w1:p3"}, {K: "msess", V: "work"}}
	list := func(n int, item string) string {
		var l []string
		for i := range n {
			l = append(l, strings.ReplaceAll(item, "#", strconv.Itoa(i)))
		}
		return "[" + strings.Join(l, ",") + "]"
	}
	rule := `{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"# ` + strings.Repeat("설", 90) + ` *"}],"behavior":"allow","destination":"localSettings"}`
	claude := func(n, scopes int) string {
		return `{"tool_name":"Bash","tool_input":{"command":"` + command(n) + `","description":"` + strings.Repeat("설명", 60) + `"},"permission_suggestions":` + list(scopes, rule) + `}`
	}
	openCode := func(id string) func(n, others int) string {
		return func(n, others int) string {
			return `{"tool_name":"bash","tool_input":{"command":"` + command(n) + `"},"request_id":"per_9","save":["npm *"],"others":` + list(others, id) + `}`
		}
	}
	for _, c := range []struct {
		name, kind string
		most       int
		in         func(n, items int) string
	}{
		{"claude scopes", "claude_perm", 4, claude},
		{"opencode others", "oc_perm", 8, openCode(`"per_01JDX2ABCDEFGHJKMNPQRSTVW#"`)},
		{"opencode long others", "oc_perm", 8, openCode(`"per_#_` + strings.Repeat("B", 120) + `"`)},
	} {
		for items := 0; items <= c.most; items++ {
			of := func(n int) (map[string]any, map[string]any) {
				sp := MakeSpec(jsonx.Facts(c.in(n, items)), append([]Param{{K: "rkind", V: c.kind}}, seat...))
				p, j := build(t, sp, "permission", "approve Bash: "+command(n), false)
				if len(p) > RelayMax {
					t.Errorf("%s %d, %d bytes: an event of %d", c.name, items, n, len(p))
				}
				return j, j["req"].(map[string]any)
			}
			sj, sr := of(401)
			lj, lr := of(60000)
			for _, k := range []string{"can", "scopes", "affects", "others"} {
				if fmt.Sprint(sr[k]) != fmt.Sprint(lr[k]) {
					t.Errorf("%s %d: %s %v, with a short command %v", c.name, items, k, lr[k], sr[k])
				}
			}
			la, sa := lr["ask"].(map[string]any), sr["ask"].(map[string]any)
			if la["desc"] != sa["desc"] || lj["msess"] != sj["msess"] {
				t.Errorf("%s %d: the description or the session is gone", c.name, items)
			}
			if cmd := la["cmd"].(string); len(cmd) < 380 || !strings.HasSuffix(cmd, end) {
				t.Errorf("%s %d: %d bytes of the command", c.name, items, len(cmd))
			}
		}
	}
	// What "always" would allow says where it was cut, too.
	sp := MakeSpec(jsonx.Facts(claude(100, 1)), append([]Param{{K: "rkind", V: "claude_perm"}}, seat...))
	_, j := build(t, sp, "permission", "approve Bash: x", false)
	if l := j["req"].(map[string]any)["scopes"].([]any)[0].(map[string]any)["label"].(string); !strings.Contains(l, " characters … ") || !strings.HasSuffix(l, " *)") {
		t.Errorf("scope %q", l)
	}
	// The message by the same rule, within its own limit.
	_, j = build(t, spec("Bash", `{"command":"make"}`), "permission", "approve Bash: "+command(400), true)
	if msg := j["msg"].(string); !strings.HasPrefix(msg, "approve Bash: cd app") || !strings.HasSuffix(msg, "--force-with-lease") ||
		!strings.Contains(msg, " characters … ") || utf8.RuneCountInString(msg) > 200 {
		t.Errorf("msg %q", msg)
	}
	// What a tool is to do goes before what its model says of it.
	_, j = build(t, spec("PowerShell", `{"description":"Lists files","command":"dir"}`), "permission", "approve PowerShell: dir", true)
	if ask := j["req"].(map[string]any)["ask"].(map[string]any); ask["text"] != "dir" {
		t.Errorf("ask %v", ask)
	}
}

// A relay carries no arguments of an MCP tool: the event says that there are some, and how many
// characters. A tunnel carries them.
func TestMCPArguments(t *testing.T) {
	spec := func(args, scopes string) Spec {
		return MakeSpec(jsonx.Facts(`{"tool_name":"mcp__github__create_issue","tool_input":`+args+`,"permission_suggestions":[`+scopes+`]}`),
			[]Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"}, {K: "pv", V: "0.20.0"}, {K: "av", V: "2.1.353"},
				{K: "sid", V: "872e63d5-f55f-46fa-93db-a0062d1259fb"}, {K: "mux", V: "herdr"}, {K: "pane", V: "w1:p3"}, {K: "msess", V: "work"}})
	}
	for _, c := range []struct {
		args, relay string
		bytes       any
	}{
		{`{"title":"x"}`, "… 13 characters …", 17.0},
		{`{"title":"이슈 \"둘\""}`, "… 20 characters …", 34.0},
		{`{"body":"` + strings.Repeat("x", 9000) + `"}`, "… 9011 characters …", 9015.0},
		{`{}`, "", nil},
		{`{ }`, "", nil},
	} {
		for _, tunnel := range []bool{false, true} {
			_, j := build(t, spec(c.args, ""), "permission", "approve mcp__github__create_issue: ", tunnel)
			got, _ := j["req"].(map[string]any)["ask"].(map[string]any)["args"].(string)
			cut, _ := j["cut"].(map[string]any)
			if !tunnel && (got != c.relay || cut["req.ask.args"] != c.bytes) {
				t.Errorf("%.30s: a relay gets %.60q, cut %v", c.args, got, cut)
			}
			if tunnel && len(c.args) < 4096 && (got != c.args || cut != nil) {
				t.Errorf("%.30s: a tunnel gets %.60q, cut %v", c.args, got, cut)
			}
		}
	}
	// It costs a full event no scope and no button.
	rule := `{"type":"addRules","rules":[{"toolName":"mcp__github__create_issue","ruleContent":"` + strings.Repeat("설", 90) + `"}],"behavior":"allow","destination":"localSettings"}`
	var with, without []any
	for args, to := range map[string]*[]any{`{}`: &without, `{"description":"` + strings.Repeat("설명", 200) + `"}`: &with} {
		p, j := build(t, spec(args, strings.Join([]string{rule, rule, rule, rule}, ",")), "permission", strings.Repeat("설", 200), false)
		req := j["req"].(map[string]any)
		if *to = append(*to, req["can"], req["scopes"], j["msess"]); len(p) > RelayMax {
			t.Errorf("an event of %d bytes", len(p))
		}
	}
	if fmt.Sprint(with) != fmt.Sprint(without) {
		t.Errorf("with arguments %v\nwithout %v", with, without)
	}
}

// tree is a spec with everything a request and a turn's end can carry, each far over its limits.
func worstSpec(text string) Spec {
	var ls []jsonx.Line
	add := func(p string, t byte, v string) { ls = append(ls, jsonx.Line{P: p, T: t, V: v}) }
	add("fmt", 'r', "2")
	add("pv", 's', "0.15.0")
	add("av", 's', strings.Repeat("9", 32))
	add("sid", 's', strings.Repeat("s", 128))
	add("mux", 's', "herdr")
	add("pane", 's', strings.Repeat("p", 64))
	add("msess", 's', strings.Repeat("m", 64))
	add("sub", 'o', "")
	add("sub.id", 's', strings.Repeat("i", 64))
	add("sub.type", 's', text)
	add("sub.name", 's', text)
	add("req", 'o', "")
	add("req.id", 's', "st-0123456789abcdef")
	add("req.win", 's', "question")
	add("req.tool", 's', text)
	add("req.wait", 's', "shared")
	add("req.ask", 'o', "")
	add("req.ask.qs", 'a', "")
	for q := range 10 {
		b := "req.ask.qs." + strconv.Itoa(q)
		add(b, 'o', "")
		add(b+".q", 's', text)
		add(b+".h", 's', text)
		add(b+".multi", 'r', "false")
		add(b+".free", 'r', "true")
		add(b+".opts", 'a', "")
		for o := range 20 {
			add(b+".opts."+strconv.Itoa(o), 'o', "")
			add(b+".opts."+strconv.Itoa(o)+".l", 's', text)
			add(b+".opts."+strconv.Itoa(o)+".d", 's', text)
		}
	}
	add("req.can", 'a', "")
	for k, c := range []string{"answer", "allow_scope", "deny", "deny_reason"} {
		add("req.can."+strconv.Itoa(k), 's', c)
	}
	add("req.scopes", 'a', "")
	for k := range 10 {
		b := "req.scopes." + strconv.Itoa(k)
		add(b, 'o', "")
		add(b+".label", 's', text)
		add(b+".kind", 's', "rule")
		add(b+".dest", 's', "localSettings")
	}
	add("req.others", 'a', "")
	for k := range 40 {
		add("req.others."+strconv.Itoa(k), 's', "st-"+strings.Repeat("0", 12)+strconv.Itoa(1000+k))
	}
	add("seat", 's', strings.Repeat("a", 16))
	add("chosen", 'r', strconv.Itoa(math.MaxInt64)) // (a file's line can say any time)
	add("turn", 'o', "")
	add("turn.end", 's', "done")
	add("turn.last", 's', text)
	add("turn.bg", 'a', "")
	for k := range 20 {
		b := "turn.bg." + strconv.Itoa(k)
		add(b, 'o', "")
		add(b+".name", 's', text)
		add(b+".desc", 's', text)
		add(b+".cmd", 's', text)
	}
	return Spec{Lines: ls}
}

// Every field over its limit, in Korean, with escapes, with emoji: within the budget of each
// path after stages 0 to 2, whole JSON and UTF-8, the same bytes each time.
func TestWorstCaseBudgets(t *testing.T) {
	for name, unit := range map[string]string{
		"korean":  "한글",
		"escapes": "\\\"\\n\\u00e9\\ud83d\\ude00",
		"emoji":   "😀a",
		"longest": "\\u00e9", // six bytes a character: host, cwd and msg are as long as they can be
		"code":    "\\n```go\\nx := 1",
	} {
		text := strings.Repeat(unit, 9000)
		big := strings.Repeat(unit, 600)
		for _, tunnel := range []bool{false, true} {
			for _, decide := range []bool{true, false} {
				sp := worstSpec(text)
				e := &Event{Rid: "0123456789abcdef", Ev: "question", App: "claude-code", Host: big, Cwd: big, HasMsg: true, Msg: big,
					TS: "1793232000", Spec: &sp, Tunnel: tunnel, Decide: decide,
					Nonce: "ffeeddccbbaa99887766554433221100", WaitSec: maxWaitSec, XFlags: ",\"stop_hook_active\":true"}
				if decide && !tunnel {
					e.Bell = strings.Repeat("b", 64)
				}
				p, _ := Build(e)
				q, _ := Build(e)
				budget := RelayMax
				if tunnel {
					budget = TunnelMax
				}
				var j map[string]any
				if err := json.Unmarshal([]byte(p), &j); err != nil || !utf8.ValidString(p) || len(p) > budget || p != q {
					t.Errorf("%s, tunnel %v, decide %v: %d bytes (budget %d), %v", name, tunnel, decide, len(p), budget, err)
				}
				if _, ok := j["cut"]; !ok {
					t.Errorf("%s, tunnel %v: no cut", name, tunnel)
				}
				// Whose it is and when its bell was turned: never cut, or a phone would ring by the wrong rule.
				if j["seat"] != strings.Repeat("a", 16) || j["chosen"] == nil {
					t.Errorf("%s, tunnel %v, decide %v: seat %v, chosen %v", name, tunnel, decide, j["seat"], j["chosen"])
				}
				t.Logf("%s, tunnel %v, decide %v: %d bytes", name, tunnel, decide, len(p))
				// Never cut: on every decidable copy, on no other.
				if w, ok := j["wait_sec"]; ok != decide || (decide && w != float64(maxWaitSec)) {
					t.Errorf("%s, tunnel %v, decide %v: wait_sec %v", name, tunnel, decide, w)
				}
			}
		}
	}
}

func TestCloseFence(t *testing.T) {
	const f = "```"
	nl := "\\n"
	for _, c := range []struct {
		name, in string
		limit    int
		want     string
	}{
		{"no fence", "text" + nl + "more", 100, "text" + nl + "more"},
		{"closed", f + "go" + nl + "x" + nl + f + nl + "after", 100, f + "go" + nl + "x" + nl + f + nl + "after"},
		{"open", "plan" + nl + f + "go" + nl + "x := 1", 100, "plan" + nl + f + "go" + nl + "x := 1" + nl + f},
		{"tildes", "~~~" + nl + "x", 100, "~~~" + nl + "x" + nl + "~~~"},
		{"a longer fence", "````md" + nl + f + nl + "x", 100, "````md" + nl + f + nl + "x" + nl + "````"},
		{"~~~ inside ```", f + nl + "~~~" + nl + "x", 100, f + nl + "~~~" + nl + "x" + nl + f},
		{"indented 3", "   " + f + nl + "x", 100, "   " + f + nl + "x" + nl + f},
		{"indented 4: code, no fence", "    " + f + nl + "x", 100, "    " + f + nl + "x"},
		{"not at a line's start", "a " + f + nl + "x", 100, "a " + f + nl + "x"},
		{"an escaped backslash and n", "a\\\\n" + f + nl + "x", 100, "a\\\\n" + f + nl + "x"},
		{"the long escape", "a\\u000A" + f + nl + "x", 100, "a\\u000A" + f + nl + "x" + nl + f},
		{"a backtick in the info", f + "a`b" + nl + "x", 100, f + "a`b" + nl + "x"},
		{"a closing fence with text after it", f + nl + "x" + nl + f + " no" + nl + "y", 100, f + nl + "x" + nl + f + " no" + nl + "y" + nl + f},
		{"two blocks, the second open", f + nl + "a" + nl + f + nl + f + "sh" + nl + "b", 100, f + nl + "a" + nl + f + nl + f + "sh" + nl + "b" + nl + f},
		// No room: cut shorter, between syllables, then closed.
		{"tight", f + nl + "가나다라", 18, f + nl + "가나" + nl + f},
		// No room for the end of a block that just began: the fence goes, nothing is left open.
		{"tight, the fence goes", "ab" + nl + f, 7, "ab"},
		{"tight, cut before the fence", "ab" + nl + f + "x", 9, "ab" + nl},
	} {
		got := CloseFence(c.in, c.limit)
		if got != c.want || len(got) > max(c.limit, len(c.in)) || !utf8.ValidString(got) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Build closes a block its cut left open in a plan (tunnel and relay) and a turn's last message
// (tunnel), within the field's limit; the cut records the size before it. A text that was not
// cut stays as it is.
func TestBuildClosesFence(t *testing.T) {
	nl := "\\n"
	body := "## Plan" + nl + "```go" + nl + strings.Repeat("x := 1 // 한글"+nl, 3000)
	for _, c := range []struct {
		path, win string
		tunnel    bool
		limit     int
	}{
		{"req.ask.text", "plan", false, 600},
		{"req.ask.text", "plan", true, 24576},
		{"turn.last", "", true, 4000},
	} {
		sp := Spec{Lines: []jsonx.Line{{P: "fmt", T: 'r', V: "2"}}}
		if c.path == "turn.last" {
			sp.Lines = append(sp.Lines, jsonx.Line{P: "turn", T: 'o'}, jsonx.Line{P: "turn.end", T: 's', V: "done"},
				jsonx.Line{P: "turn.last", T: 's', V: body})
		} else {
			sp.Lines = append(sp.Lines, jsonx.Line{P: "req", T: 'o'}, jsonx.Line{P: "req.id", T: 's', V: "st-ab"},
				jsonx.Line{P: "req.win", T: 's', V: c.win}, jsonx.Line{P: "req.ask", T: 'o'}, jsonx.Line{P: "req.ask.text", T: 's', V: body})
		}
		p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "permission", App: "claude-code", Host: "h", Cwd: "c", HasMsg: true, Msg: "m",
			TS: "1793232000", Spec: &sp, Tunnel: c.tunnel, Decide: true, Nonce: "n"})
		var j map[string]any
		if err := json.Unmarshal([]byte(p), &j); err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		var v string
		if c.path == "turn.last" {
			v = j["turn"].(map[string]any)["last"].(string)
		} else {
			v = j["req"].(map[string]any)["ask"].(map[string]any)["text"].(string)
		}
		esc, _ := json.Marshal(v)
		if !strings.HasSuffix(v, "\n```") || len(esc)-2 > c.limit || strings.Count(v, "```") != 2 {
			t.Errorf("%s, tunnel %v: %d bytes, ends %q", c.path, c.tunnel, len(esc)-2, v[max(0, len(v)-20):])
		}
		if j["cut"].(map[string]any)[c.path] != float64(len(body)) {
			t.Errorf("%s: cut %v, want %d", c.path, j["cut"], len(body))
		}
	}
	// Not cut: an open block stays the agent's own.
	short := "```go" + nl + "x"
	sp := Spec{Lines: []jsonx.Line{{P: "fmt", T: 'r', V: "2"}, {P: "req", T: 'o'}, {P: "req.id", T: 's', V: "st-ab"},
		{P: "req.win", T: 's', V: "plan"}, {P: "req.ask", T: 'o'}, {P: "req.ask.text", T: 's', V: short}}}
	p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "permission", App: "claude-code", Host: "h", Cwd: "c", HasMsg: true, Msg: "m",
		TS: "1793232000", Spec: &sp, Decide: true, Nonce: "n"})
	if !strings.Contains(p, "\"text\":\""+short+"\"}") || strings.Contains(p, "\"cut\"") {
		t.Errorf("not cut: %s", p)
	}
}

// A Korean question longer than a relay keeps (120 syllables) in a tmux or a herdr pane, with
// four options of 42 syllables and a long Korean folder: before stage 1 would drop the
// question (and its choice buttons with it: answer leaves can), msg, which repeats it, is cut
// to 100 units and recorded in cut; the question, its options and answer stay
// (if/event-v2-limits#shrinking step 4).
func TestLongCJKQuestionKeepsItsChoices(t *testing.T) {
	syl := []rune(strings.Repeat("데이터베이스를어느쪽으로옮길까요", 20))
	cwd := strings.Repeat("프로젝트", 16) // 64 syllables, the v1 limit of cwd
	opts := []string{strings.Repeat("가", 42), strings.Repeat("나", 42), strings.Repeat("다", 42), strings.Repeat("라", 42)}
	for _, mux := range [][]Param{{{K: "mux", V: "tmux"}, {K: "pane", V: "%12"}},
		{{K: "mux", V: "herdr"}, {K: "pane", V: "w3-p17"}, {K: "msess", V: "work"}}} {
		for _, n := range []int{121, 150, 200, 260} {
			q := string(syl[:n])
			var os []string
			for _, o := range opts {
				os = append(os, "{§label§:§"+o+"§,§description§:§설명§}")
			}
			in := strings.ReplaceAll("{§session_id§:§872e63d5-f55f-46fa-93db-a0062d1259fb§,§hook_event_name§:§PermissionRequest§,"+
				"§tool_name§:§AskUserQuestion§,§tool_input§:{§questions§:[{§question§:§"+q+"§,§header§:§"+strings.Repeat("헤", 21)+"§,"+
				"§multiSelect§:false,§options§:["+strings.Join(os, ",")+"]}]}}", "§", "\"")
			sp := MakeSpec(jsonx.Facts(in), append([]Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"},
				{K: "sid", V: "872e63d5-f55f-46fa-93db-a0062d1259fb"}, {K: "pv", V: "0.15.0"}}, mux...))
			p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "question", App: "claude-code", Host: "dev-box", Cwd: cwd, HasMsg: true,
				Msg: q, TS: "1793232000", Spec: &sp, Decide: true, Nonce: "ffeeddccbbaa99887766554433221100", WaitSec: maxWaitSec})
			var j map[string]any
			if err := json.Unmarshal([]byte(p), &j); err != nil {
				t.Fatal(err)
			}
			name := mux[0].V + " " + strconv.Itoa(n)
			req := j["req"].(map[string]any)
			qs, _ := req["ask"].(map[string]any)["qs"].([]any)
			can, _ := json.Marshal(req["can"])
			if len(p) > RelayMax || len(qs) != 1 || !strings.Contains(string(can), "\"answer\"") {
				t.Fatalf("%s: %d bytes, %d questions, can %s, cut %v", name, len(p), len(qs), can, j["cut"])
			}
			if got := qs[0].(map[string]any)["opts"].([]any); len(got) != 4 {
				t.Errorf("%s: %d options", name, len(got))
			}
			cut, _ := j["cut"].(map[string]any)
			msg := j["msg"].(string)
			// (Without the msg cut, 200 syllables and more would lose the question here.)
			if n >= 200 && (utf8.RuneCountInString(msg) != msgQsUnits || cut["msg"] != float64(len(q))) {
				t.Errorf("%s: msg of %d syllables, cut %v", name, utf8.RuneCountInString(msg), cut)
			}
			if n < 150 && cut["msg"] != nil {
				t.Errorf("%s: msg cut though it fit: %v", name, cut)
			}
		}
	}
}

// Two long questions: msg is cut first, then the second question goes as before.
func TestMsgCutBeforeAQuestionGoes(t *testing.T) {
	q := strings.Repeat("옮길까요", 30)
	opt := "{§label§:§" + strings.Repeat("가", 42) + "§}"
	one := "{§question§:§" + q + "§,§header§:§헤더§,§multiSelect§:false,§options§:[" + strings.Repeat(opt+",", 3) + opt + "]}"
	in := strings.ReplaceAll("{§session_id§:§s1§,§hook_event_name§:§PermissionRequest§,§tool_name§:§AskUserQuestion§,"+
		"§tool_input§:{§questions§:["+one+","+one+"]}}", "§", "\"")
	sp := MakeSpec(jsonx.Facts(in), []Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: "0123456789abcdef"}, {K: "sid", V: "s1"},
		{K: "pv", V: "0.15.0"}, {K: "mux", V: "tmux"}, {K: "pane", V: "%1"}})
	p, j := build(t, sp, "question", q+q, false)
	cut, _ := j["cut"].(map[string]any)
	qs := j["req"].(map[string]any)["ask"].(map[string]any)["qs"].([]any)
	if len(p) > RelayMax || len(qs) != 1 || cut["msg"] == nil || cut["req.ask.qs"] != float64(2) {
		t.Errorf("%d bytes, %d questions, cut %v", len(p), len(qs), cut)
	}
}
