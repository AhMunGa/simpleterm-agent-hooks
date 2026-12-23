package hook

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What a sub-agent's request raises (if/session-alerts-hook#sub): no alert of its own. But while a
// window of one stands, its session waits for a person, and the session alerts, once whatever the
// number of them and at its own level: a question that has nothing of the request in it. It is
// taken back a moment after the last of them is gone, so that a window behind another is the same
// wait.
//
// run/sw.<rid>: a sub-agent's request that waits for the person: line 1 its session, 2 the process
// that follows it, or 0 where the wait that writeWait kept tells its end.
// run/sh.<session>: the session's alert: line 1 its rid. Its own kept wait is the session's of
// "s", so no hook of the session or of a sub-agent ends it, but the session's end.

// sessionKey is the session this event is of, the parent's for an OpenCode sub-agent's.
func (h *Hook) sessionKey() string {
	if wire.IsID(h.SubParSession) {
		return sidKey(h.SubParSession)
	}
	return h.Sid
}

// subStands: the sub-agent's request rid waits for the person now, followed by pid.
func (h *Hook) subStands(rid string, pid int) {
	key := h.sessionKey()
	if h.SubID == "" || key == "" || sys.Write(h.run("sw."+rid), key+"\n"+itoa(int64(pid))+"\n") != nil {
		return
	}
	f, mine := h.run("sh."+key), wire.RandHex(8)
	if !firstOf(f, mine+"\n") {
		// Told, unless what told it was killed: then nothing of it is left.
		if a, ok := sys.Age(f); len(h.subsWaiting(key)) > 1 || !ok || a < 10*time.Second {
			return
		}
		h.subsOver(key)
		if !firstOf(f, mine+"\n") {
			return
		}
	}
	c := h.asSession(key)
	c.Rid = mine
	c.prep(nil)
	c.log("sub-agent waits rid="+mine, "session alert")
	c.keepAlert(mine, "n")
	c.alert("question")
	h.jobs = append(h.jobs, c.jobs...)
	h.flush()
}

// firstOf makes file f, false where it is there already.
func firstOf(f, text string) bool {
	w, err := os.OpenFile(f, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_, err = w.WriteString(text)
	return w.Close() == nil && err == nil
}

// asSession is this run as its session itself, with nothing of the sub-agent or its request.
func (h *Hook) asSession(key string) *Hook {
	c := *h
	if wire.IsID(h.SubParSession) {
		c.RawSid = h.SubParSession
	}
	c.Sid, c.AwSid, c.AwWho, c.SubParSession = key, key, "s", ""
	c.AgentID, c.SubID, c.SubType, c.SubName, c.SubPar, c.SubBg = "", "", "", "", "", ""
	c.Tool, c.ToolUseID, c.ReqIn, c.MsgF, c.TitleF, c.Tid = "", "", "", "", "", ""
	c.Common, c.AT, c.X, c.Spec, c.Facts, c.jobs = false, nil, nil, nil, []jsonx.Line{}, nil
	c.Now = time.Now().Unix()
	c.TS = c.Now
	return &c
}

// subsWaiting are the requests of sub-agents that session key waits on, without those whose
// follower was killed or whose kept wait is gone.
func (h *Hook) subsWaiting(key string) (rids []string) {
	fs, _ := filepath.Glob(h.run("sw.*"))
	for _, f := range fs {
		s, _ := sys.Head(f, 1024)
		if sys.LineOf(s, 1) != key {
			continue
		}
		rid := strings.TrimPrefix(filepath.Base(f), "sw.")
		pid, _ := sys.Uint(sys.LineOf(s, 2))
		kept, _ := filepath.Glob(h.run("aw.*." + rid))
		if (pid > 0 && !sys.Alive(int(pid))) || (pid == 0 && len(kept) == 0) {
			_ = os.Remove(f)
			continue
		}
		rids = append(rids, rid)
	}
	return rids
}

// subGone: the request rid waits no more. With the last one of its session the session's alert goes.
func (h *Hook) subGone(rid string) {
	f := h.run("sw." + rid)
	key := sys.Line(f, 1)
	if key == "" {
		return
	}
	_ = os.Remove(f)
	if sh := sys.Line(h.run("sh."+key), 1); sh != "" && len(h.subsWaiting(key)) == 0 {
		// Its age says from when nothing waits (subStands).
		_ = sys.Write(h.run("sh."+key), sh+"\n")
		h.later(Job{Kind: "subgone", A: []string{key, sh}})
	}
}

// subsGone is subGone's moment: another window may have come up in the place of the last.
func (h *Hook) subsGone(key, rid string) {
	time.Sleep(testSeconds("SUB_GRACE", 2))
	if sys.Line(h.run("sh."+key), 1) == rid && len(h.subsWaiting(key)) == 0 {
		h.subsOver(key)
	}
}

// subsEnd: the session ended, and with it what its sub-agents ask.
func (h *Hook) subsEnd() {
	key := h.sessionKey()
	for _, rid := range h.subsWaiting(key) {
		fs, _ := filepath.Glob(h.run("aw." + h.Agent + ".*." + rid))
		for _, f := range fs {
			who := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "aw."+h.Agent+"."), "."+rid)
			if k := strings.LastIndexByte(who, '.'); k > 0 {
				c := *h
				c.AwSid, c.AwWho, c.jobs = who[:k], who[k+1:], nil
				c.endWaits("gone", false, "")
				h.jobs = append(h.jobs, c.jobs...)
			}
		}
		_ = os.Remove(h.run("sw." + rid))
	}
	_ = os.Remove(h.run("sh." + key))
}

// subsOver takes the session's alert back.
func (h *Hook) subsOver(key string) {
	_ = os.Remove(h.run("sh." + key))
	c := h.asSession(key)
	c.endWaits("terminal", false, "")
	h.jobs = append(h.jobs, c.jobs...)
}

// copilotAsks tells which sub-agent a prompt of this session is of. The notification names the
// session alone (Copilot CLI 1.0.118); the session's events.jsonl has the request with the
// sub-agent's id, written up to 0.2 s after the notification [measured]. Where it does not come
// the prompt is the session's own.
func (h *Hook) copilotAsks() {
	if h.NType != "permission_prompt" || !h.hasSubs() {
		return
	}
	rec := h.copilotRecord()
	pid, _ := agentPid()
	for end := time.Now().Add(1500 * time.Millisecond); rec != ""; time.Sleep(50 * time.Millisecond) {
		s, cut, _ := sys.Tail(rec, tailMax)
		if cut {
			_, s, _ = strings.Cut(s, "\n")
		}
		if id, asked, ok := copilotOpen(s, h.Last, time.Now()); ok {
			if wire.IsID(id) {
				h.SubID, h.SubType = id, sys.Line(h.run(sidKey(id)+".subof"), 3)
				// Its hooks come under its own id: they end the wait, not the session's.
				h.AwSid = sidKey(id)
				h.later(Job{Kind: "copwatch", A: []string{rec, asked}, N: int64(pid)})
			}
			return
		}
		if time.Now().After(end) {
			return
		}
	}
}

// copilotWatch ends a sub-agent's prompt once the session's record says it was answered: its own
// hooks tell of nothing before it ends.
func (h *Hook) copilotWatch(rec, asked string, pid int) {
	every, life := testSeconds("PW_EVERY", 1), testSeconds("PW_LIFE", 3600)
	for start := time.Now(); time.Since(start) < life; {
		time.Sleep(every)
		if s, _, _ := sys.Tail(rec, tailMax); copilotDone(s, asked) {
			h.endWaits("terminal", false, "")
			return
		}
		if pid > 0 && !sys.Alive(pid) {
			h.endWaits("gone", false, "")
			return
		}
	}
	h.endWaits("terminal", false, "")
}

func copilotDone(s, asked string) (done bool) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"permission.completed\"") {
			g := jsonx.GetMap(l, "type", "data.requestId")
			done = done || (g["type"] == "permission.completed" && g["data.requestId"] == asked)
		}
	})
	return done
}

// codexWatch ends a sub-agent's request that went to its window once its turn is over: Esc there
// ends that turn, and Codex runs no hook for it (0.177.4, measured). from is how long its
// rollout was as the window came up. A call that was allowed ends it with its own hook.
func (h *Hook) codexWatch(rollout string, from int64, pid int) {
	every, life := testSeconds("PW_EVERY", 1), testSeconds("PW_LIFE", 3600)
	for start := time.Now(); time.Since(start) < life; {
		time.Sleep(every)
		if fs, _ := filepath.Glob(h.run("aw.codex." + h.AwSid + "." + h.AwWho + ".*")); len(fs) == 0 {
			return
		}
		st, err := sys.Stat(rollout)
		if err == nil && st.Size() > from {
			s, _, _ := sys.Tail(rollout, min(st.Size()-from, tailMax))
			if strings.Contains(s, "\"type\":\"turn_aborted\"") || strings.Contains(s, "\"type\":\"task_complete\"") {
				break
			}
		}
		if pid > 0 && !sys.Alive(pid) {
			h.endWaits("gone", false, "")
			return
		}
	}
	h.endWaits("terminal", false, "")
}

// hasSubs tells whether a sub-agent of this session was started and has not ended.
func (h *Hook) hasSubs() bool {
	fs, _ := filepath.Glob(h.run("*.subof"))
	for _, f := range fs {
		if sys.Line(f, 1) == h.RawSid {
			return true
		}
	}
	return false
}

// copilotOpen is the sub-agent, "" for the session itself, and the id of the open request in events s that
// the notification's text names; else of the one asked last, within the last seconds.
func copilotOpen(s, text string, now time.Time) (id, rid string, ok bool) {
	type asked struct{ rid, id string }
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
			if named := cmd != "" && strings.Contains(text, jsonx.Trim(cmd, 40, 160)); named || (err == nil && now.Sub(t) < 5*time.Second) {
				open = append(open, asked{rid, g["agentId"]})
			}
		}
	})
	if len(open) == 0 {
		return "", "", false
	}
	return open[len(open)-1].id, open[len(open)-1].rid, true
}

// --- Grok Build: its prompt's notification names neither the call nor whose it is ---------------

// grokKeep keeps the call that may ask next: the session's, or one for each sub-agent.
func (h *Hook) grokKeep() {
	h.keepFacts("pre.", h.grokPre(), "toolName", "toolUseId", "toolInput")
	if h.SubID != "" {
		_ = sys.Write(h.run(h.Sid+"."+h.grokPre()+".of"), h.SubID+"\n"+h.SubType+"\n"+h.SubName+"\n")
	}
}

func (h *Hook) grokPre() string {
	if h.SubID == "" {
		return "grokpre"
	}
	return "grokpre-" + sidKey(h.SubID)
}

// grokRan: the call that was kept ran, so it asks no more.
func (h *Hook) grokRan() {
	for _, l := range h.keptFacts(h.grokPre(), 24*time.Hour) {
		if l.P == "pre.toolUseId" && l.V == h.ToolUseID && l.V != "" {
			_ = os.Remove(h.run(h.Sid + "." + h.grokPre()))
			_ = os.Remove(h.run(h.Sid + "." + h.grokPre() + ".of"))
		}
	}
}

// grokAsks is the call that a prompt of this session is of: the notification comes 0.1 s after the
// call's own hook [measured 1.0.104]. A call of the session that has not run is the one, beside
// any sub-agent's; but one that was started seconds before runs, where a sub-agent's came just now.
// What it returns ends the wait (keepAlert): a sub-agent's call, as nothing of its turn is told.
func (h *Hook) grokAsks() (match string) {
	const fresh = 3 * time.Second
	own, isOwn := sys.Age(h.run(h.Sid + ".grokpre"))
	sub, age := "", 10*time.Minute
	fs, _ := filepath.Glob(h.run(h.Sid + ".grokpre-*.of"))
	for _, f := range fs {
		if a, ok := sys.Age(f); ok && a < age {
			sub, age = f, a
		}
	}
	if sub == "" || (isOwn && (own <= fresh || age > fresh)) {
		h.addFacts(h.keptFacts("grokpre", 10*time.Minute))
		return "n"
	}
	s, _ := sys.Head(sub, 1024)
	h.SubID, h.SubType, h.SubName = sys.LineOf(s, 1), sys.LineOf(s, 2), sys.LineOf(s, 3)
	ls := h.keptFacts(h.grokPre(), 10*time.Minute)
	h.addFacts(ls)
	// Its hooks come under its own id: they end the wait, not the session's.
	h.AwSid = sidKey(h.SubID)
	return "c " + jsonx.Map(ls)["pre.toolUseId"].V
}
