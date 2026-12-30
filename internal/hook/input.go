package hook

import (
	"encoding/json"
	"io"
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
	CtxTok, CtxWin, Model, Effort         string
	BgTask, BgFile                        string // Claude Code: a command left in the background, and where its output goes
	Interrupt                             bool
	Status, Try                           string // Codex PostModelRequest
	TurnBy, View                          string // OpenCode
	Feedback, Path, Server, MTool         string // Antigravity
	Workspaces                            []string
	LastInput, Invocation, Steps, Root    string
	Step                                  string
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
	for _, kv := range jsonx.Get(h.input, h.agent().reads()...) {
		v := kv.V
		switch k := kv.K; k {
		case "hook_event_name":
			h.Event = v
		case "hookEventName", "hookName":
			first(&h.Event, v)
		case "notification_type", "notificationType":
			first(&h.NType, v)
		case "tool_name", "toolCall.name":
			h.Tool = v
		case "toolName":
			first(&h.Tool, v)
		case "tool_input.command", "tool_input.file_path", "tool_input.url", "toolCall.args.CommandLine":
			first(&in.Detail, v)
		case "tool_response.backgroundTaskId":
			in.BgTask = v
		case "tool_response.backgroundOutputPath":
			in.BgFile = v
		case "tool_input.description":
			in.Desc = v
		case "tool_input.questions.0.question", "toolCall.args.questions.0.question":
			in.Question = v
		case "session_id", "sessionId", "conversationId":
			first(&sid, v)
		case "cwd":
			first(&h.Cwd, v)
		case "message", "last_assistant_message", "lastAssistantMessage", "error.message":
			h.Last = v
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
		case "context_window.context_window_size":
			in.CtxWin = v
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
		case "attempt_number":
			in.Try = v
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
		case "stepIdx":
			in.Step = v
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
	h.Ev = h.agent().event(h)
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
