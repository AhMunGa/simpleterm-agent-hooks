package hook

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

const maxInput = 262144

// eventFields are values of the event that only its handler reads.
type eventFields struct {
	Detail, Desc, Question, Err string
	// What a failed turn's event says beside Err: the server's answer (Claude Code, Grok Build),
	// and as fields its code, HTTP status and the time a limit ends (OpenCode, our plugin's).
	ErrText, ErrCode, ErrStatus, ErrReset string
	Kind, FirstInput                      string // Codex notify
	CtxTok, Model, Effort                 string
	Interrupt                             bool
	Status                                string // Codex PostModelRequest
	TurnBy, View                          string // OpenCode
	Feedback, Path, Server, MTool         string // Antigravity
	Workspaces                            []string
	LastInput, Invocation, Steps, Root    string
	FullyIdle, Ended                      string
	Recoverable, ErrContext               string // Copilot
	Stamp, Key                            string
}

// inputQuiet is how long nothing more comes before an event that is whole counts as all there is.
const inputQuiet = time.Second

// readInput reads the event (256 KiB at most). The rest of a larger one is read and
// dropped: an agent still writing to a hook that ended gets a broken pipe. One that is whole is
// taken though the agent leaves standard input open.
func readInput(r io.Reader) string {
	got := make(chan []byte)
	go func() {
		defer close(got)
		for n := 0; n < maxInput; {
			b := make([]byte, min(65536, maxInput-n))
			k, err := r.Read(b)
			got <- b[:k]
			if n += k; err != nil {
				return
			}
		}
		_, _ = io.Copy(io.Discard, r)
	}()
	var b []byte
	quiet := time.NewTimer(inputQuiet)
	defer quiet.Stop()
	for {
		select {
		case p, more := <-got:
			if b = append(b, p...); more {
				quiet.Reset(inputQuiet)
				continue
			}
		case <-quiet.C:
			if len(b) == maxInput || !json.Valid(b) {
				continue
			}
		}
		return strings.ReplaceAll(string(b), "\x00", "")
	}
}

func lists(name string, n int, fields ...string) (out []string) {
	for k := range n {
		for _, f := range fields {
			out = append(out, name+"."+strconv.Itoa(k)+"."+f)
		}
	}
	return out
}

// wanted are the fields read of an agent's event. Agents name the same things
// differently (Grok sends camelCase and snake_case, Antigravity camelCase).
func wanted(agent string) []string {
	f := func(s string) []string { return strings.Fields(s) }
	switch agent {
	case "claude", "opencode":
		w := f("hook_event_name notification_type tool_name tool_input.command tool_input.file_path tool_input.url tool_input.description " +
			"tool_input.questions.0.question session_id cwd message last_assistant_message error error_details error_code error_status error_reset transcript_path context_tokens model " +
			"to_model effort prompt source stop_hook_active is_interrupt agent_id tool_use_id prompt_id permission_mode agent_type agent_name " +
			"agent_background parent_agent_id reason request_id parent_session_id message_id title turn_by oc_tab.bind oc_tab.bg oc_tab.st oc_tab.n oc_tab.pid view_state")
		for k := range 8 {
			w = append(w, "oc_tab.cl."+strconv.Itoa(k))
		}
		return w
	case "codex":
		return f("hook_event_name tool_name tool_input.command tool_input.file_path tool_input.description session_id cwd " +
			"last_assistant_message transcript_path stop_hook_active turn_id permission_mode prompt source status tool_use_id agent_id agent_type model")
	case "codex-notify":
		return f("type cwd last-assistant-message input-messages.0")
	case "agy":
		w := f("conversationId toolCall.name toolCall.args.CommandLine toolCall.args.questions.0.question toolCall.args.Path " +
			"toolCall.args.ServerName toolCall.args.ToolName toolCall.args.ArtifactMetadata.RequestFeedback terminationReason error fullyIdle " +
			"executionNum transcriptPath lastUserInput invocationNum initialNumSteps modelName rootConversationId")
		for k := range 8 {
			w = append(w, "workspacePaths."+strconv.Itoa(k))
		}
		return w
	case "grok":
		return f("hook_event_name hookEventName notificationType sessionId cwd message lastAssistantMessage error errorDetails reason promptId timestamp " +
			"prompt stop_hook_active permissionMode agentId agent_id subagentId agentType subagentType description toolName toolUseId transcriptPath transcript_path")
	case "copilot":
		return f("hookName hook_event_name hookEventName sessionId session_id cwd transcriptPath transcript_path message notification_type " +
			"toolName tool_name agentId agent_id agentType agent_type agentDisplayName parentAgentId parent_agent_id stopReason prompt reason " +
			"error.message error.name error stop_hook_active timestamp recoverable errorContext error_context toolCallId")
	}
	return nil
}

// sidKey is a session id as file names have it.
func sidKey(v string) string {
	b := []byte(v[:min(len(v), 80)])
	for i, c := range b {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '_' && c != '-' {
			b[i] = '_'
		}
	}
	return string(b)
}

func first(p *string, v string) {
	if *p == "" {
		*p = v
	}
}

// parse fills the run from the event, in the order the event has its fields.
func (h *Hook) parse() {
	in, sid := &h.In, ""
	for _, kv := range jsonx.Get(h.input, wanted(h.Agent)...) {
		v := kv.V
		switch k := kv.K; k {
		case "hook_event_name":
			h.Event = v
		case "hookEventName", "hookName":
			first(&h.Event, v)
		case "notification_type", "notificationType":
			first(&h.NType, v)
		case "type":
			in.Kind = v
		case "tool_name", "toolCall.name":
			h.Tool = v
		case "toolName":
			first(&h.Tool, v)
		case "tool_input.command", "tool_input.file_path", "tool_input.url", "toolCall.args.CommandLine":
			first(&in.Detail, v)
		case "tool_input.description":
			in.Desc = v
		case "tool_input.questions.0.question", "toolCall.args.questions.0.question":
			in.Question = v
		case "session_id", "sessionId", "conversationId":
			first(&sid, v)
		case "cwd":
			first(&h.Cwd, v)
		case "message", "last_assistant_message", "lastAssistantMessage", "last-assistant-message", "error.message":
			h.Last = v
		case "input-messages.0":
			in.FirstInput = v
		case "error", "error.name":
			in.Err = v
		case "error_details", "errorDetails":
			in.ErrText = v
		case "error_code":
			in.ErrCode = v
		case "error_status":
			in.ErrStatus = v
		case "error_reset":
			in.ErrReset = v
		case "transcript_path":
			h.TPath = v
		case "transcriptPath":
			first(&h.TPath, v)
		case "context_tokens":
			in.CtxTok = v
		case "model", "modelName":
			first(&in.Model, v)
		case "to_model":
			// PostModelSwitch: the model the session runs after the switch.
			in.Model = v
		case "effort":
			in.Effort = v
		case "prompt":
			h.Prompt = v
		case "source":
			h.Src = v
		case "stop_hook_active":
			h.StopAct = v == "true"
		case "is_interrupt":
			in.Interrupt = v == "true"
		case "agent_id", "agentId", "subagentId":
			h.AgentID = v
		case "agent_type", "agentType", "subagentType":
			first(&h.SubType, v)
		case "agent_name", "agentDisplayName", "description":
			// description: Grok Build's, of the sub-agent a SubagentStart names.
			first(&h.SubName, v)
		case "agent_background":
			h.SubBg = v
		case "parentAgentId", "parent_agent_id":
			h.SubPar = v
		case "prompt_id", "turn_id", "message_id", "executionNum":
			h.Tid = v
		case "promptId":
			h.PromptID, h.Tid = v, v
			in.Key += "." + v
		case "timestamp":
			in.Stamp = v
			in.Key += "." + v
		case "permission_mode", "permissionMode":
			h.PMode = v
		case "request_id":
			h.ReqIn = v
		case "status":
			in.Status = v
		case "parent_session_id":
			h.SubParSession = v
		case "rootConversationId":
			in.Root = v
		case "title":
			h.OCTitle = v
		case "turn_by":
			in.TurnBy = v
		case "view_state":
			in.View = v
		case "oc_tab.bind":
			if v == "one" || v == "many" || v == "none" {
				h.OC.Claims = v
			}
		case "oc_tab.bg":
			h.OC.Bg = v == "1"
		case "oc_tab.st":
			h.OC.St = v == "true"
		case "oc_tab.n":
			h.OC.N = v
		case "oc_tab.pid":
			if n, ok := sys.Uint(v); ok {
				h.OC.Pid = int(n)
			}
		case "toolUseId", "tool_use_id", "toolCallId":
			h.ToolUseID = v
		case "toolCall.args.ArtifactMetadata.RequestFeedback":
			in.Feedback = v
		case "toolCall.args.Path":
			in.Path = v
		case "toolCall.args.ServerName":
			in.Server = v
		case "toolCall.args.ToolName":
			in.MTool = v
		case "lastUserInput":
			in.LastInput = v
		case "invocationNum":
			in.Invocation = v
		case "initialNumSteps":
			in.Steps = v
		case "fullyIdle":
			in.FullyIdle = v
		case "terminationReason":
			in.Ended = v
		case "reason", "stopReason":
			h.Reason = v
		case "recoverable":
			in.Recoverable = v
		case "errorContext", "error_context":
			in.ErrContext = v
		default:
			if strings.HasPrefix(k, "workspacePaths.") {
				first(&h.Cwd, v)
				in.Workspaces = append(in.Workspaces, v)
			} else if strings.HasPrefix(k, "oc_tab.cl.") && tabid.MarkOK(v) {
				if h.OC.Cl != "" {
					h.OC.Cl += ","
				}
				h.OC.Cl += v
			}
		}
	}
	switch h.Agent {
	case "codex-notify":
		h.Event = "notify"
	case "agy":
		// Its hooks name their event on the command line.
		h.Event = h.Mode
	case "grok":
		if n, ok := map[string]string{"notification": "Notification", "stop": "Stop", "stop_failure": "StopFailure",
			"stop_cancelled": "StopCancelled", "user_prompt_submit": "UserPromptSubmit"}[h.Event]; ok {
			h.Event = n
		}
	case "copilot":
		// Our Copilot hooks name the event on the command line; a Claude-format hook (the
		// Claude Code plugin given to Copilot) has it in the input.
		if h.Mode != "" {
			h.Event = h.Mode
		} else if n, ok := map[string]string{"PermissionRequest": "permissionRequest", "PreToolUse": "preToolUse",
			"PostToolUse": "postToolUse", "Notification": "notification", "Stop": "agentStop",
			"UserPromptSubmit": "userPromptSubmitted", "SessionStart": "sessionStart", "SessionEnd": "sessionEnd",
			"SubagentStart": "subagentStart", "SubagentStop": "subagentStop"}[h.Event]; ok {
			h.Event = n
		}
	}
	h.RawSid, h.Sid, h.AwWho = sid, sidKey(sid), "m"
	h.AwSid = h.Sid
	if h.Sid == "" {
		h.Sid = "nosession"
	}
	// A sub-agent under its own session id (Antigravity, Grok, Copilot): the id names it.
	if h.AgentID != "" && h.AgentID != h.RawSid {
		h.AwWho = "a" + sidKey(h.AgentID)
	}
	h.DirV = h.Cwd
	h.CwdF = jsonx.Norm(jsonx.Base(h.Cwd), false)
	if h.AgentID != "" {
		// A name that is no id (name@team) is a sub-agent's all the same.
		h.SubID = reNoID.ReplaceAllString(h.AgentID[:min(len(h.AgentID), 128)], ".")
	}
}

var reNoID = regexp.MustCompile("[^A-Za-z0-9._:-]")

// --- sub-agents (if/event-v2-turn#sub) ----------------------------------------------------------

// liftTo makes the hook go on as its parent session's, the sub-agent in SubID.
func (h *Hook) liftTo(parent string) bool {
	if !wire.IsID(parent) {
		return false
	}
	if h.SubID == "" {
		h.SubID = h.RawSid
	}
	h.RawSid, h.Sid = parent, sidKey(parent)
	return true
}

// grokTop is the main session above a Grok id: each sub-agent's is kept in <id>.subof.
func (h *Hook) grokTop(id string) string {
	for range 9 {
		up := sys.Line(h.run(sidKey(id)+".subof"), 1)
		if !wire.IsID(up) {
			return id
		}
		id = up
	}
	return ""
}

// subAgent handles that a sub-agent's own hooks are not a session: Grok Build, Copilot CLI
// and Antigravity CLI run them under the sub-agent's own id (measured on Grok 1.0.93,
// Copilot 1.0.115, Antigravity 1.5.16). Its prompt, end and stop send no state, done or
// record; its stop is a sub_stop under the parent. false: the hook ends here.
func (h *Hook) subAgent() bool {
	switch h.Agent + ":" + h.Event {
	case "grok:SubagentStart", "grok:SubagentStop":
		if h.Event == "SubagentStop" && h.RawSid == h.SubID {
			// Its own stop: under the main session kept at its start, with the sub-agent that
			// started it when that was not the main session.
			f := h.run(h.Sid + ".subof")
			s, _ := sys.Head(f, 1024)
			_ = os.Remove(f)
			if p := sys.LineOf(s, 2); wire.IsID(p) {
				h.SubPar = p
			}
			return h.liftTo(sys.LineOf(s, 1))
		}
		if h.SubID == "" || !wire.IsID(h.RawSid) {
			return true
		}
		top := h.grokTop(h.RawSid)
		if !wire.IsID(top) {
			return false
		}
		if h.Event == "SubagentStart" {
			// Line 2: the sub-agent that started it, when that was not the main session; 3: its name;
			// 4: what it is.
			up := top + "\n"
			if top != h.RawSid {
				up += h.RawSid
			}
			up += "\n" + jsonx.Trim(h.SubName, 100, 400) + "\n" + jsonx.Trim(h.SubType, 64, 256) + "\n"
			_ = sys.Write(h.run(sidKey(h.SubID)+".subof"), up)
		}
		if top != h.RawSid {
			h.SubPar = h.RawSid
			return h.liftTo(top)
		}
	case "grok:SessionStart", "grok:UserPromptSubmit", "grok:SessionEnd", "grok:Stop", "grok:StopFailure", "grok:StopCancelled":
		// The sub-agent's own (subagentType, no subagentId).
		return h.AgentID != "" || h.SubType == ""
	case "copilot:subagentStart":
		// Its own hooks come under its id, a request without agentId: known from here (ofSubAgent).
		// Line 3: what it is (whoAsks).
		if wire.IsID(h.AgentID) && wire.IsID(h.RawSid) && h.AgentID != h.RawSid {
			_ = sys.Write(h.run(sidKey(h.AgentID)+".subof"), h.RawSid+"\n\n"+jsonx.Trim(h.SubType, 64, 256)+"\n")
		}
	case "copilot:userPromptSubmitted", "copilot:agentStop":
		if h.AgentID != "" && h.RawSid == h.AgentID {
			if h.Event == "agentStop" {
				_ = os.Remove(h.run(h.Sid + ".subof"))
			}
			return h.Event == "agentStop" && h.liftTo(h.SubPar)
		}
	case "agy:PreInvocation", "agy:Stop":
		if p := h.agyUp(); p != "" {
			if h.Event == "Stop" && h.agyLift(p) {
				h.sendState("sub_stop", nil)
			}
			return false
		}
		// A sub-agent's first model call may come before its record has a line: no steps and
		// no input (a person's first call has 1 and the prompt).
		return h.Event != "PreInvocation" || h.In.Steps != "0" || h.In.LastInput != ""
	case "agy:PreToolUse", "agy:PostToolUse":
		// A sub-agent's conversation (invoke_subagent) asks on its session's screen: a call of it
		// that agy may ask about is its session's (agyCall). Nothing else of it is kept.
		if p := h.agyUp(); p != "" {
			return h.Event == "PreToolUse" && h.Tool != "write_file" && h.agyLift(p)
		}
	case "grok:PreToolUse", "grok:PostToolUse":
		// Its prompt comes as its main session's, naming no call.
		if top := h.grokTop(h.RawSid); h.SubType != "" && wire.IsID(top) && top != h.RawSid {
			h.SubName = sys.Line(h.run(h.Sid+".subof"), 3)
			return h.liftTo(top)
		}
	case "grok:Notification":
		// Before 1.0.104 it came under the sub-agent's id. Whose it is must be known.
		if top := h.grokTop(h.RawSid); h.SubType != "" {
			return top != h.RawSid && h.liftTo(top)
		}
	case "copilot:notification", "copilot:preToolUse":
		// Its approval comes as its session's (1.0.118), before that under its own id.
		if p := sys.Line(h.run(h.Sid+".subof"), 1); wire.IsID(p) {
			return h.Event == "notification" && h.liftTo(p)
		}
	case "claude:SubagentStart", "claude:SubagentStop":
		h.claudeAgent()
	}
	return true
}

// agyUp is the session that a sub-agent's conversation of Antigravity CLI belongs to, "" for a
// session's own: 1.6.3 names it in every hook, an older one in the sub-agent's record.
func (h *Hook) agyUp() string {
	p := h.In.Root
	if !wire.IsID(p) {
		p = agyParent(inputFile(h.TPath))
	}
	if p == h.RawSid {
		return ""
	}
	return p
}

// agyLift makes the hook its session's, the sub-agent named as the session's own record has it.
func (h *Hook) agyLift(parent string) bool {
	id := h.RawSid
	if !h.liftTo(parent) {
		return false
	}
	h.SubType = "subagent"
	if t, ok := readAgyTurn(inputFile(strings.ReplaceAll(h.TPath, id, parent))); ok && t.agents[id] != nil {
		h.SubName = t.agents[id].role
		first(&t.agents[id].kind, h.SubType)
		h.SubType = t.agents[id].kind
	}
	return true
}

// claudeAgent names a Claude Code subagent: the description its call gave, which Claude
// Code keeps beside the transcript, and whether that call put it in the background.
func (h *Hook) claudeAgent() {
	f := inputFile(h.TPath)
	dir, ok := strings.CutSuffix(f, ".jsonl")
	if !ok || h.SubID == "" {
		return
	}
	s, _ := sys.Head(filepath.Join(dir, "subagents", "agent-"+h.SubID+".meta.json"), 65536)
	g := jsonx.GetMap(s, "description", "toolUseId")
	first(&h.SubName, g["description"])
	call := g["toolUseId"]
	if !wire.IsID(call) {
		return
	}
	s, cut, _ := sys.Tail(f, tailMax)
	if cut {
		_, s, _ = strings.Cut(s, "\n")
	}
	sys.Lines(s, func(l string) {
		if k := strings.Index(l, "\"id\":\""+call+"\""); k >= 0 && strings.Contains(l, "\"type\":\"tool_use\"") {
			h.SubBg = strconv.FormatBool(strings.Contains(l[k:], "\"run_in_background\":true"))
		}
	})
}
