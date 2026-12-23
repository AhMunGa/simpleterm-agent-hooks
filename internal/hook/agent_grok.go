package hook

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Grok Build: the notification of a prompt comes 0.1 to 0.4 s after the asking call's own hook, under
// the session, and names neither the call nor whose it is.
//
// 1.0.104: the session and each of its sub-agents have a folder side by side, and events.jsonl there says
// when a prompt came up and when it was answered (permission_requested, permission_resolved) [measured].
// 2.0.25 keeps a database instead (~/.grok/agent-host): there the hooks alone tell (grokCalls).
type grok struct{}

func (grok) asks(h *Hook) (may []subAsker) {
	rec, subs := inputFile(h.TPath), h.subIDs()
	if len(subs) == 0 {
		return nil
	}
	file := func(id string) string {
		return filepath.Join(filepath.Dir(filepath.Dir(rec)), id, "events.jsonl")
	}
	told := h.askedIDs()
	pid, _ := agentPid()
	if rec == "" || !sys.IsFile(file(h.RawSid)) {
		return h.grokCalls(subs, told, pid)
	}
	tellsSoon(func(bool) bool {
		// The one that came up last.
		who, at, off := "", "", int64(0)
		for _, id := range append([]string{h.RawSid}, subs...) {
			s, size := lastOf(file(id))
			if t := grokOpen(s); t > at && !told[cleanID(id+t)] {
				who, at, off = id, t, size
			}
		}
		if who != "" && who != h.RawSid {
			may = []subAsker{h.grokSub(who, Watch{Pid: pid, At: h.Start, File: file(who), Off: off, Asked: who + at})}
		}
		return who != ""
	})
	return may
}

func (h *Hook) grokSub(id string, w Watch) subAsker {
	s, _ := sys.Head(h.run(sidKey(id)+".subof"), 1024)
	return subAsker{id: id, name: sys.LineOf(s, 3), kind: sys.LineOf(s, 4), w: w}
}

// grokCalls are those with a call that began just now and has not ended: one of them asks, and which
// of several is not to be seen. The prompt to start a sub-agent has no hook before it [measured 2.0.25].
// Nor is it to be seen that a call was allowed: its own hook tells the end, or that of a turn that a
// refusal ended (StopCancelled).
func (h *Hook) grokCalls(subs []string, told map[string]bool, pid int) (may []subAsker) {
	for _, id := range append([]string{""}, subs...) {
		call := cleanID(jsonx.Map(h.keptFacts(grokPre(id), time.Second))["pre.toolUseId"].V)
		if call != "" && !told[call] {
			may = append(may, h.grokSub(id, Watch{Pid: pid, At: h.Start, Asked: call, Blind: true}))
		}
	}
	return may
}

// grokOpen is when the prompt that is open at the end of events s came up, "" for none.
func grokOpen(s string) (at string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"permission_re") {
			g := jsonx.GetMap(l, "type", "ts")
			if at = ""; g["type"] == "permission_requested" {
				at = g["ts"]
			}
		}
	})
	return at
}

func (grok) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

func (grok) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) bool { return strings.Contains(s, "\"permission_resolved\"") })
}

func (grok) ends(h *Hook) ending { return endsUsual(h) }

func (grok) handed(h *Hook) string {
	if h.Watch.Blind && h.Watch.Asked != "" {
		return "c " + h.Watch.Asked // (grokCalls)
	}
	return "n"
}

func (grok) doing(*Hook, string, int) (string, int64) { return "", 0 }

// grokPre is where the call that may ask next is kept: the session's (""), or one for each sub-agent.
func grokPre(sub string) string {
	if sub == "" {
		return "grokpre"
	}
	return "grokpre-" + sidKey(sub)
}
