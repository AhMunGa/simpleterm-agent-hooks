package hook

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Copilot CLI 1.0.118: the session's events.jsonl has each request, with the sub-agent's id and an id of
// its own, and its answer.
type copilot struct{}

func (copilot) asks(h *Hook) (may []subAsker) {
	rec := h.copilotRecord()
	if h.NType != "permission_prompt" || rec == "" || len(h.subIDs()) == 0 {
		return nil
	}
	told := h.askedIDs()
	pid, _ := agentPid()
	tellsSoon(func(last bool) bool {
		s, size := lastOf(rec)
		id, req, found := copilotOpen(s, h.Last, time.Now(), told, last)
		if found && wire.IsID(id) {
			may = []subAsker{{id: id, kind: sys.Line(h.run(sidKey(id)+".subof"), 3),
				w: Watch{Pid: pid, At: h.Start, File: rec, Off: size - int64(len(s)), Asked: req}}}
		}
		return found
	})
	return may
}

func (copilot) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

func (copilot) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) (over bool) {
		sys.Lines(s, func(l string) {
			if strings.Contains(l, "\"permission.completed\"") {
				g := jsonx.GetMap(l, "type", "data.requestId")
				over = over || (g["type"] == "permission.completed" && cleanID(g["data.requestId"]) == cleanID(w.Asked))
			}
		})
		return over
	})
}

func (copilot) ends(h *Hook) ending { return endsUsual(h) }
func (copilot) handed(*Hook) string { return "n" }

// doing: Esc cancels a request and its turn with no hook; the session's events say so [measured 1.0.129].
func (copilot) doing(_ *Hook, id string, _ int) (string, int64) {
	return cutShort(filepath.Join(copilotHome(), "session-state", id, "events.jsonl"), `"type":"abort"`, `"type":"user.message"`), 0
}

// copilotOpen is who asks ("" for the session itself) and the id of the open request in events s
// that the notification's text names; else of the one asked last, within the last seconds, but one with
// another command only at last: its own may still come. One that was told already is another's.
func copilotOpen(s, text string, now time.Time, told map[string]bool, last bool) (id, rid string, ok bool) {
	type asked struct {
		rid, id string
		named   bool
	}
	var open []asked
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"permission.") {
			return
		}
		g := jsonx.GetMap(l, "type", "agentId", "timestamp", "data.requestId", "data.permissionRequest.fullCommandText")
		rid := g["data.requestId"]
		switch g["type"] {
		case "permission.completed":
			for k := range open {
				if open[k].rid == rid {
					open = append(open[:k:k], open[k+1:]...)
					break
				}
			}
		case "permission.requested":
			t, err := time.Parse(time.RFC3339Nano, g["timestamp"])
			cmd := g["data.permissionRequest.fullCommandText"]
			named := cmd != "" && strings.Contains(text, jsonx.Trim(cmd, 40, 160))
			if !told[cleanID(rid)] && (named || ((cmd == "" || last) && err == nil && now.Sub(t) < 5*time.Second)) {
				open = append(open, asked{rid, g["agentId"], named})
			}
		}
	})
	best := -1
	for k := range open {
		if best < 0 || open[k].named || !open[best].named {
			best = k
		}
	}
	if best < 0 {
		return "", "", false
	}
	return open[best].id, open[best].rid, true
}
