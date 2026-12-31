package ways

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Antigravity CLI answers its own windows through the server that each of its processes has on 127.0.0.1, which its web
// page and its Remote Control use as well [measured 1.6.6]. daemon/cli_<port>.json, a file of the user's alone, has the
// port, the process and the token that every call must carry. A request is a step of a conversation: an answer names both,
// and one for a step that does not wait is refused ("input not registered"). The window then says "Answered from another
// device." It is the same in a plain tab, in every multiplexer and on every system.

const agyService = "/exa.language_server_pb.LanguageServerService/"

// Agy is the server that has a conversation.
type Agy struct {
	conv string
	at   agyServer
	c    *http.Client
}

type agyServer struct {
	Port  int    `json:"httpPort"`
	Token string `json:"csrfToken"` // never printed, never in an error
	Pid   int    `json:"pid"`
}

// AgyAsk is what a step asks now.
type AgyAsk struct {
	Waits bool
	Kind  Kind
	// Asked is a digest of what is asked: a step can ask more than once, for something else each time.
	Asked string
	// Action is what it is asked for, by agy's own word: "command", and "unsandboxed" for one outside its sandbox.
	Action     string
	trajectory string
	step       int64
	questions  []agyQuestion
}

type agyQuestion struct {
	Question    string `json:"question"`
	MultiSelect bool   `json:"isMultiSelect,omitempty"`
	Options     []struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	} `json:"options"`
	Selected []string `json:"selectedOptionIds,omitempty"`
	Written  string   `json:"writeInResponse,omitempty"`
	Skipped  bool     `json:"skipped,omitempty"`
}

// FindAgy is the server of process pid, or of any other that runs (one shared by several windows), that has conversation
// conv. app is agy's own folder.
func FindAgy(ctx context.Context, app string, pid int, conv string, step int64) (*Agy, AgyAsk, error) {
	files, _ := filepath.Glob(filepath.Join(app, "daemon", "*.json"))
	var own, others []agyServer
	for _, f := range files {
		var s agyServer
		b, err := readPrivate(f)
		if err != nil || json.Unmarshal(b, &s) != nil || s.Port <= 0 || s.Port > 65535 || s.Token == "" || !sys.Alive(s.Pid) {
			continue
		}
		if s.Pid == pid {
			own = append(own, s)
		} else {
			others = append(others, s)
		}
	}
	err := errors.New("no server")
	for _, s := range append(own, others...) {
		a := &Agy{conv: conv, at: s, c: direct(&http.Transport{DisableKeepAlives: true})}
		var ask AgyAsk
		if ask, err = a.Ask(ctx, step); err == nil {
			return a, ask, nil
		}
	}
	return nil, AgyAsk{}, err
}

func (a *Agy) call(ctx context.Context, method string, in any) (int, []byte, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return 0, nil, err
	}
	r, err := http.NewRequest("POST", "http://127.0.0.1:"+strconv.Itoa(a.at.Port)+agyService+method, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Codeium-Csrf-Token", a.at.Token)
	return call(ctx, a.c, r)
}

// Ask is what step asks now.
func (a *Agy) Ask(ctx context.Context, step int64) (ask AgyAsk, err error) {
	code, b, err := a.call(ctx, "GetCascadeTrajectorySteps", map[string]any{"cascadeId": a.conv, "stepOffset": step})
	if err != nil {
		return ask, err
	}
	var got struct {
		Steps []struct {
			Status   string `json:"status"`
			Metadata struct {
				Source struct {
					Trajectory string `json:"trajectoryId"`
					Step       int64  `json:"stepIndex"`
				} `json:"sourceTrajectoryStepInfo"`
			} `json:"metadata"`
			Asked json.RawMessage `json:"requestedInteraction"`
		} `json:"steps"`
	}
	if code != http.StatusOK {
		return ask, errors.New("http " + strconv.Itoa(code))
	}
	if json.Unmarshal(b, &got) != nil || len(got.Steps) == 0 {
		return ask, ErrGone
	}
	s := got.Steps[0]
	// (A field that is 0 is left out of the answer.)
	if s.Metadata.Source.Step != step || s.Metadata.Source.Trajectory == "" {
		return ask, errors.New("not the step")
	}
	ask = AgyAsk{Waits: s.Status == "CORTEX_STEP_STATUS_WAITING", trajectory: s.Metadata.Source.Trajectory, step: step}
	var what struct {
		Permission *struct {
			Resource struct {
				Action string `json:"action"`
			} `json:"resource"`
		} `json:"permission"`
		Question *struct {
			Questions []agyQuestion `json:"questions"`
		} `json:"askQuestion"`
	}
	if !ask.Waits || json.Unmarshal(s.Asked, &what) != nil {
		return ask, nil
	}
	var flat bytes.Buffer
	if json.Compact(&flat, s.Asked) != nil {
		return ask, nil
	}
	sum := sha256.Sum256(flat.Bytes())
	ask.Asked = hex.EncodeToString(sum[:8])
	switch {
	case what.Permission != nil:
		ask.Kind, ask.Action = Permission, what.Permission.Resource.Action
	case what.Question != nil && len(what.Question.Questions) > 0:
		ask.Kind, ask.questions = Question, what.Question.Questions
	}
	return ask, nil
}

// Hand gives the step its answer, where it still asks what the person saw (was).
func (a *Agy) Hand(ctx context.Context, was AgyAsk, c Choice) Outcome {
	now, err := a.Ask(ctx, was.step)
	switch {
	case errors.Is(err, ErrGone):
		return Late
	case err != nil:
		return Not
	case !now.Waits || now.Asked != was.Asked || now.trajectory != was.trajectory:
		return Late
	}
	in := map[string]any{"trajectoryId": now.trajectory, "stepIndex": now.step}
	switch now.Kind {
	case Permission:
		p := map[string]any{"allow": c.Allow}
		if c.Allow {
			p["scope"] = "PERMISSION_SCOPE_ONCE"
		} else if c.Reason != "" {
			p["userDenyInstruction"] = c.Reason
		}
		in["permission"] = p
	case Question:
		q, ok := now.fill(c)
		if !ok {
			return Not
		}
		in["askQuestion"] = q
	default:
		return Not
	}
	code, _, err := a.call(ctx, "HandleCascadeUserInteraction", map[string]any{"cascadeId": a.conv, "interaction": in})
	if err == nil && code == http.StatusOK {
		return Took
	}
	// Refused, or cut off: the step tells which. (Its state, never the words of the refusal.)
	after, look := a.Ask(ctx, was.step)
	switch {
	case look != nil || (after.Waits && after.Asked == was.Asked):
		return Not
	case err != nil:
		return Took // it went on, and nothing says that the call did not come through
	}
	return Late
}

// fill writes the answers into the questions as they were asked; a refusal cancels them.
func (k AgyAsk) fill(c Choice) (map[string]any, bool) {
	if !c.Allow {
		return map[string]any{"cancelled": true}, true
	}
	if len(c.Answers) != len(k.questions) {
		return nil, false
	}
	out := make([]agyQuestion, len(k.questions))
	for n, q := range k.questions {
		for _, p := range c.Answers[n].Picks {
			if p < 0 || p >= len(q.Options) {
				return nil, false
			}
			q.Selected = append(q.Selected, q.Options[p].ID)
		}
		if q.Written = c.Answers[n].Text; (len(q.Selected) == 0 && q.Written == "") || (len(q.Selected) > 1 && !q.MultiSelect) {
			return nil, false
		}
		out[n] = q
	}
	return map[string]any{"responses": out}, true
}
