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
// 2.0.25 keeps a database instead (~/.grok/agent-host): there the hooks alone tell (grokLatest).
type grok struct{}

func (grok) asks(h *Hook) (by subAsker, ok bool) {
	rec, subs := inputFile(h.TPath), h.subIDs()
	if len(subs) == 0 {
		return by, false
	}
	file := func(id string) string {
		return filepath.Join(filepath.Dir(filepath.Dir(rec)), id, "events.jsonl")
	}
	told := h.askedIDs()
	pid, _ := agentPid()
	if rec == "" || !sys.IsFile(file(h.RawSid)) {
		return h.grokLatest(subs, told, pid)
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
		if ok = who != "" && who != h.RawSid; ok {
			s, _ := sys.Head(h.run(sidKey(who)+".subof"), 1024)
			by = subAsker{id: who, name: sys.LineOf(s, 3), kind: sys.LineOf(s, 4),
				w: Watch{Pid: pid, At: h.Start, File: file(who), Off: off, Asked: who + at}}
		}
		return who != ""
	})
	return by, ok
}

// grokLatest is the sub-agent whose call began last, and just now. Where that is the session's, or no
// call has, the prompt is its own: the one to start a sub-agent has no hook before it [measured
// 2.0.25]. That it was allowed is not to be seen: the call's own hook tells the end, or that of a turn
// that a refusal ended (StopCancelled).
func (h *Hook) grokLatest(subs []string, told map[string]bool, pid int) (by subAsker, ok bool) {
	newest, call := 2*time.Second, ""
	for _, id := range append([]string{""}, subs...) {
		age, found := sys.Age(h.run(h.Sid + "." + grokPre(id)))
		c := cleanID(jsonx.Map(h.keptFacts(grokPre(id), newest))["pre.toolUseId"].V)
		if found && age < newest && c != "" && !told[c] {
			newest, call, by.id = age, c, id
		}
	}
	s, _ := sys.Head(h.run(sidKey(by.id)+".subof"), 1024)
	by.name, by.kind = sys.LineOf(s, 3), sys.LineOf(s, 4)
	by.w = Watch{Pid: pid, At: h.Start, Asked: call, Blind: true}
	return by, by.id != ""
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
		return "c " + h.Watch.Asked // (grokLatest)
	}
	return "n"
}

// grokPre is where the call that may ask next is kept: the session's (""), or one for each sub-agent.
func grokPre(sub string) string {
	if sub == "" {
		return "grokpre"
	}
	return "grokpre-" + sidKey(sub)
}
