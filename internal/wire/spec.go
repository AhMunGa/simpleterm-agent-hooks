package wire

import (
	"slices"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

// Param is a value the hook adds to the event's facts (strings JSON-escaped).
type Param struct{ K, V string }

// Spec is the v2 fields of an event (SimpleTerm if/event-v2#fields), in the
// order they are written: common fields, the request, the end of a turn, a
// state or a result. Smap: the agent's own index of each Claude scope.
type Spec struct {
	Lines []jsonx.Line
	Smap  []int
}

// S is the value of string field p.
func (s *Spec) S(p string) string {
	for _, l := range s.Lines {
		if l.P == p && l.T == 's' {
			return l.V
		}
	}
	return ""
}

// Has tells whether field p has value v.
func (s *Spec) Has(p, v string) bool {
	for _, l := range s.Lines {
		if l.P == p && l.V == v && (l.T == 's' || l.T == 'r') {
			return true
		}
	}
	return false
}

type scope struct {
	label, kind, dest string
	orig              int
}

type specer struct {
	f      map[string]jsonx.Line
	p      map[string]string
	out    []jsonx.Line
	scopes []scope
	ms, mt string // the MCP server and tool of mcpSplit
	vague  bool   // what is asked is told in the agent's words alone (askSaid)
}

// IsID is the id format of SimpleTerm if/event-v2#fields.
func IsID(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '.' && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}

func isTaskID(v string) bool {
	return IsID(v) && len(v) <= 64 && !strings.ContainsAny(v, ".:")
}

func (x *specer) fs(p string) string {
	if l, ok := x.f[p]; ok && l.T != 'r' {
		return l.V
	}
	return ""
}
func (x *specer) fr(p string) string {
	if l, ok := x.f[p]; ok && l.T == 'r' && l.V != "null" {
		return l.V
	}
	return ""
}
func (x *specer) has(p string) bool { _, ok := x.f[p]; return ok }
func (x *specer) first(ps ...string) string {
	for _, p := range ps {
		if v := x.fs(p); v != "" {
			return v
		}
	}
	return ""
}

func (x *specer) put(p string, t byte, v string) { x.out = append(x.out, jsonx.Line{P: p, T: t, V: v}) }

// s1 writes a one-line text, sk one that keeps its line breaks.
func (x *specer) s1(p, v string) {
	if v != "" {
		x.put(p, 's', jsonx.Norm(v, false))
	}
}
func (x *specer) sk(p, v string) {
	if v != "" {
		x.put(p, 's', jsonx.Norm(v, true))
	}
}
func (x *specer) r(p, v string) {
	if v != "" {
		x.put(p, 'r', v)
	}
}
func (x *specer) b(p, v string) {
	if v == "true" || v == "false" {
		x.put(p, 'r', v)
	}
}
func (x *specer) o(p string) { x.put(p, 'o', "") }
func (x *specer) a(p string) { x.put(p, 'a', "") }
func (x *specer) ids(p string, list []string) {
	if len(list) == 0 {
		return
	}
	x.a(p)
	for k, v := range list {
		x.put(p+"."+strconv.Itoa(k), 's', v)
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// --- what is asked --------------------------------------------------------------

func (x *specer) askShell(cmd, desc string) {
	x.o("req.ask")
	x.sk("req.ask.cmd", cmd)
	x.sk("req.ask.desc", desc)
}
func (x *specer) askPath(p string) { x.o("req.ask"); x.sk("req.ask.path", p) }
func (x *specer) askWeb(url, prompt string) {
	x.o("req.ask")
	x.sk("req.ask.url", url)
	x.sk("req.ask.prompt", prompt)
}
func (x *specer) askMcp(server, tool, args string) {
	x.o("req.ask")
	x.sk("req.ask.server", server)
	x.sk("req.ask.tool", tool)
	x.s1("req.ask.args", args)
}
func (x *specer) askText(t string) {
	if t != "" {
		x.o("req.ask")
		x.sk("req.ask.text", t)
	}
}

// each is what p has under name, or that of every one of its Edits, which are told together.
func (x *specer) each(p, name string) string {
	var all []string
	for k := 0; ; k++ {
		e := p + ".Edits." + strconv.Itoa(k) + "."
		if !x.has(e+"Target") && !x.has(e+"Replacement") {
			break
		}
		all = append(all, x.fs(e+name))
	}
	if len(all) == 0 {
		return x.fs(p + "." + name)
	}
	return strings.Join(all, "\\n…\\n")
}

// askSaid is the agent's own sentence for a request whose content it does not tell ("Tool permission requested").
func (x *specer) askSaid(t string) { x.askText(t); x.vague = true }

// askAll tells of a tool that has no form here by all of its input under prefix, a line for each value; false: there is none.
func (x *specer) askAll(prefix string, but ...string) bool {
	var ks []string
	for p, l := range x.f {
		k, ok := strings.CutPrefix(p, prefix)
		if top, _, _ := strings.Cut(k, "."); ok && l.T != 'j' && l.V != "" && l.V != "null" && !slices.Contains(but, top) {
			ks = append(ks, k)
		}
	}
	slices.Sort(ks)
	for n, k := range ks {
		ks[n] = k + ": " + x.f[prefix+k].V
	}
	x.askText(strings.Join(ks, "\\n"))
	return len(ks) > 0
}

// shows tells whether what is asked, as it was written (asked), says what an answer would let happen. The tool of a server
// is nothing without what goes into it.
func (x *specer) shows(asked []jsonx.Line) bool {
	return !x.vague && slices.ContainsFunc(asked, func(l jsonx.Line) bool {
		switch l.P {
		case "req.ask.cmd", "req.ask.path", "req.ask.url", "req.ask.args", "req.ask.text", "req.ask.qs.0.q":
			return l.V != ""
		}
		return false
	})
}

// mcpSplit reads mcp__<server>__<tool> (Claude, Codex) or <server>__<tool>
// (Grok) into ms and mt.
func (x *specer) mcpSplit(name, pre string) bool {
	x.ms, x.mt = "", ""
	r, ok := strings.CutPrefix(name, pre)
	if !ok {
		return false
	}
	s, t, ok := strings.Cut(r, "__")
	if !ok {
		return false
	}
	x.ms, x.mt = s, t
	return s != "" && t != ""
}

type qFields struct{ q, h, multi, opts, label, desc, multiWord string }

// askQs writes the questions under prefix qp, with the agent's field names.
func (x *specer) askQs(qp string, f qFields, free bool) {
	x.o("req.ask")
	x.a("req.ask.qs")
	for k := 0; k < 64; k++ {
		b := qp + "." + strconv.Itoa(k)
		if !x.has(b+"."+f.q) && !x.has(b+"."+f.h) && !x.has(b+"."+f.opts+".0."+f.label) && !x.has(b+"."+f.opts+".0") {
			break
		}
		q := "req.ask.qs." + strconv.Itoa(k)
		x.o(q)
		x.sk(q+".q", x.fs(b+"."+f.q))
		x.sk(q+".h", x.fs(b+"."+f.h))
		m := x.fr(b+"."+f.multi) == "true" ||
			(x.fr(b+"."+f.multi) == "" && f.multiWord != "" && x.fs(b+"."+f.multi) == f.multiWord)
		x.put(q+".multi", 'r', boolStr(m))
		x.put(q+".free", 'r', boolStr(free || x.fr(b+".custom") == "true"))
		x.a(q + ".opts")
		for m := 0; m < 64; m++ {
			ob := b + "." + f.opts + "." + strconv.Itoa(m)
			var l string
			if x.has(ob + "." + f.label) {
				l = x.fs(ob + "." + f.label)
			} else if x.has(ob) {
				l = x.fs(ob)
			} else {
				break
			}
			op := q + ".opts." + strconv.Itoa(m)
			x.o(op)
			x.sk(op+".l", l)
			x.sk(op+".d", x.fs(ob+"."+f.desc))
		}
	}
}

// askCodexPatch: the files an apply_patch touches, lines added and removed.
func (x *specer) askCodexPatch(t string) {
	x.o("req.ask")
	var files []string
	add, del := 0, 0
	for _, l := range strings.Split(t, "\\n") {
		named := false
		for _, w := range [...]string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if f, ok := strings.CutPrefix(l, w); ok {
				files, named = append(files, f), true
				break
			}
		}
		switch {
		case named:
		case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
			add++
		case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
			del++
		}
	}
	for _, f := range files {
		if f != "" {
			x.sk("req.ask.path", f)
			break
		}
	}
	if len(files) > 1 {
		x.a("req.ask.files")
		for k, f := range files {
			x.sk("req.ask.files."+strconv.Itoa(k), f)
		}
	}
	x.o("req.ask.change")
	x.put("req.ask.change.form", 's', "patch")
	x.put("req.ask.change.fmt", 's', "codex")
	x.sk("req.ask.change.text", t)
	x.put("req.ask.add", 'r', strconv.Itoa(add))
	x.put("req.ask.del", 'r', strconv.Itoa(del))
}

func (x *specer) changeReplace(old, new, all string) {
	x.o("req.ask.change")
	x.put("req.ask.change.form", 's', "replace")
	x.sk("req.ask.change.old", old)
	x.sk("req.ask.change.new", new)
	x.b("req.ask.change.all", all)
}
func (x *specer) changeWrite(content string) {
	x.o("req.ask.change")
	x.put("req.ask.change.form", 's', "write")
	x.sk("req.ask.change.content", content)
}
func (x *specer) changePatch(text string) {
	if text == "" {
		return
	}
	x.o("req.ask.change")
	x.put("req.ask.change.form", 's', "patch")
	x.put("req.ask.change.fmt", 's', "unified")
	x.sk("req.ask.change.text", text)
}

// claudeScopes: permission_suggestions as scopes. addDirectories is left out:
// undoing it does not stop the next redirect from asking.
func (x *specer) claudeScopes() {
	for k := 0; k < 16; k++ {
		b := "permission_suggestions." + strconv.Itoa(k)
		if !x.has(b + ".type") {
			break
		}
		t, beh := x.fs(b+".type"), x.fs(b+".behavior")
		if t == "addDirectories" || t == "removeDirectories" {
			continue
		}
		rules := t == "addRules" || t == "replaceRules"
		if rules && beh != "" && beh != "allow" {
			continue
		}
		sc := scope{dest: x.fs(b + ".destination"), orig: k}
		switch {
		case rules:
			sc.kind = "rule"
			for j := 0; j < 16; j++ {
				rb := b + ".rules." + strconv.Itoa(j)
				n := x.fs(rb + ".toolName")
				if n == "" {
					break
				}
				if c := x.fs(rb + ".ruleContent"); c != "" {
					n += "(" + c + ")"
				}
				if sc.label != "" {
					sc.label += ", "
				}
				sc.label += n
			}
		case t == "setMode":
			sc.label, sc.kind = x.fs(b+".mode"), "mode"
		default:
			sc.label, sc.kind = t, "other"
		}
		if sc.label != "" {
			x.scopes = append(x.scopes, sc)
		}
	}
}

// --- requests -------------------------------------------------------------------

// CopilotAsk is where Copilot CLI's permission.requested event has what is asked.
const CopilotAsk = "data.permissionRequest."

func (x *specer) req(rk string) []int {
	var can []string
	id, win, tool, wait := "", "other", "", "shared"
	others := 0
	asID := func(v string) {
		if IsID(v) {
			id = v
		}
	}
	tn := x.fs("tool_name")
	switch rk {
	case "claude_perm", "claude_askpre", "claude_seen":
		tool = tn
		switch {
		case tool == "Bash":
			win = "shell"
		case tool == "Edit" || tool == "Write" || tool == "MultiEdit":
			win = "edit"
		case tool == "WebFetch":
			win = "web"
		case x.mcpSplit(tool, "mcp__"):
			win = "mcp"
		case tool == "AskUserQuestion":
			win = "question"
		case tool == "ExitPlanMode":
			win = "plan"
		}
		switch win {
		case "question":
			can = []string{"answer", "deny", "deny_reason"}
		case "plan":
			can = []string{"plan_approve", "plan_refine", "deny"}
		default:
			x.claudeScopes()
			can = []string{"allow"}
			if len(x.scopes) > 0 {
				can = append(can, "allow_scope")
			}
			can = append(can, "deny", "deny_reason")
		}
		if rk == "claude_seen" {
			// A subagent's: its window is open, answered there alone.
			wait, can, x.scopes = "none", nil, nil
		}
	case "claude_card":
		// The call was stopped, and the turn is over: it may be allowed for the next time.
		win, tool, wait = "blocked", tn, "none"
	case "claude_notif":
		wait = "none"
		switch x.p["ntype"] {
		case "elicitation_dialog":
			win = "form"
		case "elicitation_url_dialog":
			win = "login"
		}
	case "codex_perm":
		tool, wait = tn, "hidden"
		switch {
		case tool == "Bash":
			win = "shell"
		case tool == "apply_patch":
			win = "edit"
		case x.mcpSplit(tool, "mcp__"):
			win = "mcp"
		}
		can = []string{"allow", "deny", "deny_reason"}
	case "codex_plan":
		win, wait = "plan", "none"
	case "oc_perm":
		tool = tn
		asID(x.fs("request_id"))
		switch tool {
		case "bash", "shell":
			win = "shell"
		case "edit", "write":
			win = "edit"
		case "webfetch":
			win = "web"
		default:
			// The call of an MCP server's tool, "<server>_<tool>" in one word [measured 2.6.7].
			if x.has("metadata.input") {
				win = "mcp"
			}
		}
		for others < 64 && x.has("others."+strconv.Itoa(others)) {
			others++
		}
		var save []string
		for k := 0; k < 64; k++ {
			t := x.fs("save." + strconv.Itoa(k))
			if t == "" {
				break
			}
			save = append(save, t)
		}
		can = []string{"allow"}
		if len(save) > 0 {
			x.scopes = []scope{{label: strings.Join(save, " "), kind: "pattern", dest: "project", orig: -1}}
			can = append(can, "allow_scope")
		}
		can = append(can, "deny", "deny_reason")
	case "oc_form":
		win, tool, wait = "question", "question", "none"
		asID(x.fs("request_id"))
	case "agy_seen":
		// agy's own window is open (its hook looked).
		tool, wait = x.fs("toolCall.name"), "none"
		switch tool {
		case "run_command":
			win = "shell"
		case "write_file", "edit_file":
			win = "edit"
		case "read_file":
			win = "read"
		case "call_mcp_tool":
			win = "mcp"
		case "ask_question":
			win = "question"
		}
	case "agy_plan":
		win, tool, wait = "plan", x.fs("plan.toolCall.name"), "none"
	case "cop_notif":
		// The kind is in the request's own event (copilotOpen). Without one it is any other window, with the
		// notification's text.
		wait = "none"
		asID(x.fs("data.requestId")) // (not the call's: one call may ask twice)
		switch x.fs(CopilotAsk + "kind") {
		case "shell":
			win = "shell"
		case "write":
			win = "edit"
		case "read":
			win = "read"
		case "url":
			win = "web"
		case "mcp":
			win = "mcp"
		}
		if x.fs("notification_type") == "elicitation_dialog" {
			win = "question"
		}
	case "cop_plan":
		win, tool, wait = "plan", x.fs("toolName"), "none"
	case "script_ask":
		// simpleterm ask (AhMunGa/simple-term#934): a script's yes or no, or one question with
		// its choices. The title, when there is one, is what the card names as the tool.
		tool = x.fs("title")
		win, can = "other", []string{"allow", "deny"}
		if x.has("questions.0.options.0.label") {
			win, can = "question", []string{"answer", "deny"}
		}
	case "grok_notif":
		wait, tool = "none", x.fs("pre.toolName")
		asID(x.fs("pre.toolUseId"))
		asID(x.fs("pre.interactionId")) // (one call may ask twice)
		t := x.p["ntype"]
		switch {
		case t == "plan" || tool == "exit_plan_mode":
			win = "plan"
		case t == "elicitation_dialog" || tool == "ask_user_question":
			win = "question"
		case tool == "run_terminal_command" || tool == "run_terminal_cmd" || tool == "Bash":
			win = "shell"
		case tool == "write" || tool == "search_replace" || tool == "edit_file":
			win = "edit"
		case tool == "web_fetch":
			win = "web"
		case tool == "delete_file" || tool == "web_search":
			// (win "other": its tool and what it is for say it)
		case tool == "read_file":
			win = "read"
		case tool != "" && x.mcpSplit(tool, ""):
			win = "mcp"
		}
	}
	// What it asks for comes first: nobody is offered an answer to what the request cannot show.
	mark := len(x.out)
	x.ask(rk, win, tool)
	asked := slices.Clone(x.out[mark:])
	x.out = x.out[:mark]
	// The agent's own window stands and a decision can be handed to it beside that: what it takes, by its way
	// (if/event-decision#ways).
	if v := x.p["can"]; v != "" && x.shows(asked) {
		can, wait = strings.Fields(v), "shared"
	}
	if id == "" {
		id = "st-" + x.p["rid"]
	}
	x.o("req")
	x.put("req.id", 's', id)
	nid := ""
	switch rk {
	case "agy_seen":
		nid = x.fr("stepIdx")
	case "agy_plan":
		nid = x.fr("plan.stepIdx")
	}
	if IsID(nid) {
		x.put("req.nid", 's', nid)
	}
	x.put("req.win", 's', win)
	x.sk("req.tool", tool)
	x.put("req.wait", 's', wait)
	x.out = append(x.out, asked...)
	// What may be decided: the full list; Build narrows it per link.
	x.ids("req.can", can)
	if len(x.scopes) > 0 {
		x.a("req.scopes")
		for k, s := range x.scopes {
			p := "req.scopes." + strconv.Itoa(k)
			x.o(p)
			x.sk(p+".label", s.label)
			x.put(p+".kind", 's', s.kind)
			x.sk(p+".dest", s.dest)
		}
	}
	if win == "plan" && rk == "claude_perm" {
		x.ids("req.modes", []string{"default", "accept_edits"})
	}
	// OpenCode settles the session's other open requests with always and
	// reject: named always, also with none open now, as one may open before the
	// decision comes (SimpleTerm if/event-v2-request#affects).
	if rk == "oc_perm" {
		var aff []string
		if len(x.scopes) > 0 {
			aff = append(aff, "allow_scope")
		}
		x.ids("req.affects", append(aff, "deny", "deny_reason"))
		x.a("req.others")
		for k := 0; k < others; k++ {
			if v := x.fs("others." + strconv.Itoa(k)); IsID(v) {
				x.put("req.others."+strconv.Itoa(k), 's', v)
			}
		}
	}
	var smap []int
	for _, s := range x.scopes {
		if s.orig >= 0 {
			smap = append(smap, s.orig)
		}
	}
	return smap
}

var claudeQ = qFields{"question", "header", "multiSelect", "options", "label", "description", ""}

// grokQ: Grok Build's ask_user_question names its several-choices field multi_select (AhMunGa/simpleterm-agent-hooks#40).
var grokQ = qFields{"question", "header", "multi_select", "options", "label", "description", ""}

func (x *specer) ask(rk, win, tool string) {
	switch rk {
	case "claude_perm", "claude_askpre", "claude_seen":
		switch win {
		case "shell":
			x.askShell(x.fs("tool_input.command"), x.fs("tool_input.description"))
		case "edit":
			x.askPath(x.fs("tool_input.file_path"))
			if tool == "Edit" {
				x.changeReplace(x.fs("tool_input.old_string"), x.fs("tool_input.new_string"), x.fr("tool_input.replace_all"))
			} else if tool == "Write" {
				x.changeWrite(x.fs("tool_input.content"))
			}
		case "web":
			x.askWeb(x.fs("tool_input.url"), x.fs("tool_input.prompt"))
		case "mcp":
			x.askMcp(x.ms, x.mt, x.fs("tool_input"))
		case "question":
			x.askQs("tool_input.questions", claudeQ, true)
		case "plan":
			x.o("req.ask")
			x.sk("req.ask.text", x.fs("tool_input.plan"))
			x.sk("req.ask.file", x.fs("tool_input.planFilePath"))
		default:
			// What it is to do before what its model says of it.
			if t := x.first("tool_input.command", "tool_input.file_path", "tool_input.url", "tool_input.prompt", "tool_input.description"); t != "" || rk != "claude_seen" {
				x.askText(t)
			} else {
				x.askText(x.fs("message")) // (whose call the window is about is not certain)
			}
		}
	case "claude_card":
		x.o("req.ask")
		x.sk("req.ask.msg", x.fs("message"))
		x.sk("req.ask.cmd", x.fs("tool_input.command"))
		x.sk("req.ask.desc", x.fs("tool_input.description"))
		x.sk("req.ask.path", x.fs("tool_input.file_path"))
		x.sk("req.ask.url", x.fs("tool_input.url"))
		if x.has("blocked.0") {
			x.a("req.ask.hosts")
			for k := 0; x.has("blocked." + strconv.Itoa(k)); k++ {
				n := strconv.Itoa(k)
				x.sk("req.ask.hosts."+n, x.fs("blocked."+n))
			}
		}
	case "claude_notif":
		if t := x.fs("message"); win == "other" {
			x.askText(t)
		} else if t != "" {
			x.o("req.ask")
			x.sk("req.ask.msg", t)
		}
	case "codex_perm":
		switch win {
		case "shell":
			x.askShell(x.fs("tool_input.command"), x.fs("tool_input.description"))
		case "edit":
			x.askCodexPatch(x.fs("tool_input.command"))
		case "mcp":
			x.askMcp(x.ms, x.mt, x.fs("tool_input"))
		default:
			x.askText(x.first("tool_input.command", "tool_input.description"))
		}
	case "codex_plan":
		x.askText(x.p["plan"])
	case "oc_perm":
		switch win {
		case "shell":
			x.askShell(x.first("metadata.command", "tool_input.command"), "")
		case "edit":
			x.o("req.ask")
			x.sk("req.ask.path", x.first("metadata.filepath", "metadata.files.0.file", "patterns.0", "resources.0"))
			if x.has("metadata.files.1.file") {
				x.a("req.ask.files")
				for k := 0; k < 64; k++ {
					f := "metadata.files." + strconv.Itoa(k) + ".file"
					if !x.has(f) {
						break
					}
					x.sk("req.ask.files."+strconv.Itoa(k), x.fs(f))
				}
			}
			x.changePatch(x.first("metadata.diff", "metadata.files.0.patch"))
		case "web":
			x.askWeb(x.first("metadata.url", "resources.0", "patterns.0", "tool_input.command"), "")
		case "mcp":
			x.askMcp("", tool, x.fs("metadata.input"))
		default:
			x.askText(x.fs("tool_input.command"))
		}
	case "oc_form":
		x.askQs("form.fields", qFields{"description", "title", "type", "options", "label", "description", "multiselect"}, false)
	case "agy_seen":
		switch win {
		case "shell":
			x.askShell(x.fs("toolCall.args.CommandLine"), x.fs("asks.action"))
		case "edit":
			x.askPath(x.fs("toolCall.args.Path"))
			if tool == "edit_file" {
				x.changeReplace(x.each("toolCall.args", "Target"), x.each("toolCall.args", "Replacement"), "")
			} else {
				x.changeWrite(x.fs("toolCall.args.Content"))
			}
		case "read":
			x.askPath(x.fs("toolCall.args.Path"))
		case "mcp":
			args := x.fs("toolCall.args.Arguments")
			if args == "" {
				args = "{}" // (the call is here whole: it has none)
			}
			x.askMcp(x.fs("toolCall.args.ServerName"), x.fs("toolCall.args.ToolName"), args)
		case "question":
			x.askQs("toolCall.args.questions", qFields{"question", "header", "is_multi_select", "options", "label", "description", ""}, x.p["can"] != "")
		default:
			x.askAll("toolCall.args.", "toolSummary", "WaitMsBeforeAsync")
		}
	case "agy_plan":
		x.o("req.ask")
		x.sk("req.ask.text", x.first("plan.toolCall.args.Content", "plan.toolCall.args.ArtifactMetadata.Summary"))
		x.sk("req.ask.file", x.fs("plan.toolCall.args.Path"))
	case "cop_notif":
		t := x.fs("message")
		switch win {
		case "shell":
			x.askShell(x.fs(CopilotAsk+"fullCommandText"), x.fs(CopilotAsk+"intention"))
		case "edit":
			x.askPath(x.fs(CopilotAsk + "fileName"))
			x.changePatch(x.fs(CopilotAsk + "diff"))
		case "read":
			x.askPath(x.fs(CopilotAsk + "path"))
		case "web":
			x.askWeb(x.fs(CopilotAsk+"url"), "")
		case "mcp":
			// (permissionRequest's name has the server before it, "db-put", promptRequest's has not.)
			x.askMcp(x.fs(CopilotAsk+"serverName"), x.first("data.promptRequest.toolName", CopilotAsk+"toolName"), x.fs(CopilotAsk+"args"))
		case "question":
			if v := x.fs("pre.toolArgs.message"); v != "" {
				t = v
			}
			x.o("req.ask")
			x.a("req.ask.qs")
			x.o("req.ask.qs.0")
			x.sk("req.ask.qs.0.q", t)
			x.put("req.ask.qs.0.multi", 'r', "false")
			x.put("req.ask.qs.0.free", 'r', "false")
			x.a("req.ask.qs.0.opts")
		default:
			if !x.askAll(CopilotAsk, "toolCallId", "canOfferSessionApproval") {
				x.askSaid(t)
			}
		}
	case "cop_plan":
		x.askText(x.fs("toolArgs.summary"))
	case "script_ask":
		if win == "question" {
			x.askQs("questions", claudeQ, false)
		} else {
			x.askText(x.fs("question"))
		}
	case "grok_notif":
		switch {
		case win == "shell":
			x.askShell(x.fs("pre.toolInput.command"), x.fs("pre.toolInput.description"))
		case win == "edit" || win == "read":
			x.askPath(x.first("pre.toolInput.file_path", "pre.toolInput.path", "pre.toolInput.target_file"))
			if old, new := x.fs("pre.toolInput.before"), x.fs("pre.toolInput.after"); old != "" {
				x.changeReplace(old, new, "")
			} else if new != "" {
				x.changeWrite(new)
			}
		case win == "web":
			x.askWeb(x.fs("pre.toolInput.url"), x.fs("pre.toolInput.prompt"))
		case win == "mcp":
			x.askMcp(x.ms, x.mt, x.fs("pre.toolInput"))
		case win == "question" && x.has("pre.toolInput.questions.0.question"):
			x.askQs("pre.toolInput.questions", grokQ, x.p["can"] != "")
		case x.p["can"] != "" && x.first("pre.toolInput.path", "pre.toolInput.query", "pre.toolInput.title") != "":
			x.askText(x.first("pre.toolInput.path", "pre.toolInput.query", "pre.toolInput.title"))
		default:
			x.askSaid(x.fs("message"))
		}
	}
}

// --- the end of a turn ------------------------------------------------------------

func bgKind(t string) string {
	switch t {
	case "subagent", "shell", "monitor", "workflow", "teammate":
		return t
	case "cloud session":
		return "cloud"
	case "MCP task":
		return "mcp_task"
	}
	return "other"
}

// Housekeeping tells the labels of Claude Code's own work, which never wakes it.
func Housekeeping(t string) bool {
	return t == "dream" || t == "auto-mode scan" || t == "memory import" || t == "memory save"
}

func inList(list, v string) bool { return strings.Contains(" "+list+" ", " "+v+" ") }

func (x *specer) turn() {
	x.o("turn")
	x.s1("turn.end", x.p["end"])
	x.s1("turn.by", x.p["by"])
	if k := x.p["ekind"]; k != "" {
		x.o("turn.err")
		x.s1("turn.err.kind", k)
		x.r("turn.err.http", x.p["ehttp"])
		x.r("turn.err.reset", x.p["ereset"])
		x.b("turn.err.again", x.p["eagain"])
	}
	x.b("turn.asks", x.p["asks"])
	x.sk("turn.last", x.p["last"])
	x.b("turn.late", x.p["late"])
	x.b("turn.hook", x.p["hook"])
	if bp := x.p["bgp"]; bp != "" && (x.has(bp+".0.type") || x.has(bp+".0.id")) {
		x.a("turn.bg")
		n := 0
		for k := 0; k < 64; k++ {
			b := bp + "." + strconv.Itoa(k)
			if !x.has(b+".type") && !x.has(b+".id") {
				break
			}
			t := x.fs(b + ".type")
			if Housekeeping(t) || inList(x.p["resting"], strconv.Itoa(k)) {
				continue
			}
			p := "turn.bg." + strconv.Itoa(n)
			x.o(p)
			id := x.fs(b + ".id")
			if isTaskID(id) {
				x.put(p+".id", 's', id)
			} else {
				id = ""
			}
			x.put(p+".kind", 's', bgKind(t))
			x.sk(p+".name", x.first(b+".agent_type", b+".agentType"))
			x.sk(p+".desc", x.fs(b+".description"))
			x.sk(p+".cmd", x.fs(b+".command"))
			if id != "" {
				x.put(p+".new", 'r', boolStr(!inList(x.p["prev"], id)))
			}
			if t == "shell" {
				x.put(p+".svc", 'r', boolStr(inList(x.p["svc"], strconv.Itoa(k))))
			}
			x.sk(p+".st", x.fs(b+".status"))
			n++
		}
	}
	if cp := x.p["cronp"]; cp != "" && x.has(cp+".0.schedule") {
		x.a("turn.crons")
		for k := 0; k < 64 && x.has(cp+"."+strconv.Itoa(k)+".schedule"); k++ {
			b, p := cp+"."+strconv.Itoa(k), "turn.crons."+strconv.Itoa(k)
			x.o(p)
			x.sk(p+".sched", x.fs(b+".schedule"))
			x.sk(p+".prompt", x.fs(b+".prompt"))
			// The next run (epoch seconds), where the hook can tell it
			// (AhMunGa/simple-term#381 item 5).
			if v := x.p["next."+strconv.Itoa(k)]; jsonx.IsDigits(v) {
				x.put(p+".next", 'r', v)
			}
		}
		// The server's time zone: the crons' fields are its local time.
		x.s1("turn.tz", x.p["tz"])
		if v := x.p["tzoff"]; v != "" {
			x.put("turn.tzoff", 'r', v)
		}
	}
	x.s1("turn.goal", x.p["goal"])
}

// MakeSpec builds the spec from the event's facts and the hook's parameters (the
// first value of a key counts).
func MakeSpec(facts []jsonx.Line, params ...[]Param) Spec {
	x := &specer{f: jsonx.Map(facts), p: map[string]string{}}
	for _, ps := range params {
		for _, p := range ps {
			if _, ok := x.p[p.K]; !ok {
				x.p[p.K] = p.V
			}
		}
	}
	P := x.p
	x.put("fmt", 'r', "2")
	for _, k := range [...]string{"pv", "av", "avs", "sid", "tid"} {
		x.s1(k, P[k])
	}
	if P["sub.id"] != "" {
		x.o("sub")
		x.s1("sub.id", P["sub.id"])
		x.sk("sub.type", P["sub.type"])
		x.sk("sub.name", P["sub.name"])
		x.s1("sub.parent", P["sub.parent"])
		x.b("sub.bg", P["sub.bg"])
	}
	x.s1("dir", P["dir"])
	if P["cfg.var"] != "" && P["cfg.path"] != "" {
		x.o("cfg")
		x.s1("cfg.var", P["cfg.var"])
		x.s1("cfg.path", P["cfg.path"])
	}
	for _, k := range [...]string{"pm", "mdl", "eff", "mux", "pane", "msess", "msock", "began", "role"} {
		x.s1(k, P[k])
	}
	if P["tab.st"] != "" {
		x.o("tab")
		x.s1("tab.st", P["tab.st"])
		x.s1("tab.tm", P["tab.tm"])
		x.s1("tab.why", P["tab.why"])
		if P["tab.n"] != "" {
			x.r("tab.n", P["tab.n"])
			x.a("tab.cl")
			if P["tab.cl"] != "" {
				for k, m := range strings.Split(P["tab.cl"], ",") {
					x.s1("tab.cl."+strconv.Itoa(k), m)
				}
			}
		}
	}
	if P["bg"] == "1" {
		x.r("bg", "1")
	}
	x.r("tms", P["tms"])
	x.s1("basis", P["basis"])
	var sp Spec
	if P["rkind"] != "" {
		sp.Smap = x.req(P["rkind"])
	}
	if P["turn"] == "1" {
		x.turn()
	}
	x.s1("st", P["st"])
	x.r("try", P["try"])
	x.s1("alerts", P["alerts"])
	x.s1("seat", P["seat"])
	x.r("chosen", P["chosen"])
	if P["bells"] != "" {
		x.ids("bells", strings.Split(P["bells"], "\n"))
	}
	if n := strings.Fields(P["askip"]); len(n) == 3 {
		x.o("alerts_skipped")
		x.r("alerts_skipped.done", n[0])
		x.r("alerts_skipped.error", n[1])
		x.r("alerts_skipped.info", n[2])
	}
	if P["res.scope"] != "" {
		x.o("res")
		for _, k := range [...]string{"scope", "req", "rrid", "out", "act", "win"} {
			x.s1("res."+k, P["res."+k])
		}
	}
	sp.Lines = x.out
	return sp
}
