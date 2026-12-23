package hook

import (
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The model and effort the session uses as far as the plugin knows them: mdl and eff of
// SimpleTerm if/event-v2#fields and if/session-record#fields. The app shows them while the
// agent's own record names none yet (a session that has not answered); that record, once it
// does, is newer. Where each agent's come from: if/hook-events-identification#model.

// mdlOK tells whether v is a model as the field takes it: an id or the name an agent shows,
// 64 characters of [A-Za-z0-9 ._:/@+()[]-] at most, no space at either end.
func mdlOK(v string) bool {
	if v == "" || len(v) > 64 || v[0] == ' ' || v[len(v)-1] == ' ' || v == "null" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte(" ._:/@+()[]-", c) < 0 {
			return false
		}
	}
	return true
}

// effOf is effort level v as the field takes it, in lower case, or "": 16 letters at most.
func effOf(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || len(v) > 16 || v == "null" {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 'a' || v[i] > 'z' {
			return ""
		}
	}
	return v
}

// pick keeps model m and effort e (JSON-escaped as read) where they are well formed.
func pick(model, eff *string, m, e string) {
	if m = jsonx.Decode(m); mdlOK(m) {
		*model = m
	}
	if e = effOf(jsonx.Decode(e)); e != "" {
		*eff = e
	}
}

// recTail is the end of the agent's own record of the session (tailMax bytes, without a
// partial first line), read once a run.
func (h *Hook) recTail() string {
	if !h.tailRead {
		h.tailRead = true
		if f := inputFile(h.TPath); f != "" {
			s, cut, _ := sys.Tail(f, tailMax)
			if cut {
				_, s, _ = strings.Cut(s, "\n")
			}
			h.tail = s
		}
	}
	return h.tail
}

// modelInfo fills Mdl and Eff, once a run.
func (h *Hook) modelInfo() {
	if h.mdlRead {
		return
	}
	h.mdlRead = true
	h.Mdl, h.Eff = h.agent().model(h)
}
