package hook

import (
	"path/filepath"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

type codex struct{}

// Every request names who asks.
func (codex) asks(*Hook) []subAsker { return nil }

func (codex) watch(h *Hook) Watch {
	pid, _ := agentPid()
	w := Watch{Pid: pid, At: h.Start, File: inputFile(h.TPath), Blind: true}
	w.Off = max(sys.Size(w.File), 0)
	return w
}

// window: Esc in it ends the sub-agent's turn and runs no hook; its rollout says so [measured 0.177.4, 0.180.0].
// A call that was allowed there is not to be seen (Watch.Blind): its own hook tells, 10 s later at most
// for one that goes on.
func (codex) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) bool {
		return strings.Contains(s, "\"type\":\"turn_aborted\"") || strings.Contains(s, "\"type\":\"task_complete\"")
	})
}

func (codex) ends(h *Hook) ending {
	if h.titleReply() {
		return ending{}
	}
	return endsUsual(h)
}

func (codex) handed(*Hook) string { return "t" }

// doing: Esc ends a turn, and closes its window, with no hook; the session's rollout says so.
func (codex) doing(h *Hook, id string, _ int) (string, int64) {
	rec, _ := sys.Head(filepath.Join(h.StDir, "sessions", "codex", recName(id)+".json"), 4096)
	s, _, _ := sys.Tail(inputFile(jsonx.GetMap(rec, "tpath")["tpath"]), 256<<10)
	at := func(kind string) int { return strings.LastIndex(s, "\"type\":\""+kind+"\"") }
	if at("turn_aborted") > max(at("task_started"), at("task_complete")) {
		return "idle", 0
	}
	return "", 0
}
