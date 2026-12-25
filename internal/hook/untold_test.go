package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

const untoldKept = `,"sandboxViolations":[{"kind":"network","host":"%s","port":443}]`

// untoldAt is a line of Claude Code's record, s seconds after the user's last word.
func untoldAt(s int, line string) string {
	return strings.TrimSuffix(line, "}") + `,"timestamp":"` + time.Unix(1793232000+int64(s), 1e8).UTC().Format("2006-01-02T15:04:05.000Z") + "\"}\n"
}

func untoldUse(s int, id, name, input string) string {
	return untoldAt(s, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"%s","name":"%s","input":%s}]}}`, id, name, input))
}

func untoldRun(s int, id, cmd string) string {
	return untoldUse(s, id, "Bash", `{"command":"`+cmd+`"}`)
}

func untoldRes(s int, prompt, id, more string) string {
	return untoldAt(s, fmt.Sprintf(`{"type":"user","promptId":"%s","message":{"content":[{"type":"tool_result","tool_use_id":"%s","content":"x"}]}%s}`, prompt, id, more))
}

// Which call a window or a card carries: one that can be no other. The user's last word is p2's, and a report woke p3 after it.
func TestClaudeCall(t *testing.T) {
	const day = 24 * 3600
	kept := func(host string) string { return fmt.Sprintf(untoldKept, host) }
	human := func(s int, p string) string {
		return untoldAt(s, `{"type":"user","promptId":"`+p+`","turnOrigin":"human","message":{"content":"go"}}`)
	}
	woken := untoldAt(8, `{"type":"user","promptId":"p3","turnOrigin":"task_notification","message":{"content":"done"}}`)
	own := untoldRun(1, "a", "curl own") + untoldRes(2, "p2", "a", kept("own.example"))
	for _, c := range []struct {
		name          string
		card          bool
		rec           string
		sub, meta     string
		want, id, hos string
	}{
		{"the only one that was stopped", true, own, "", "", "curl own", "", "own.example:443"},
		{"... still in a turn that a report woke", true, own + woken, "", "", "curl own", "", "own.example:443"},
		{"one that was stopped before the user's word", true, untoldRun(-5, "z", "curl old") + untoldRes(-4, "p1", "z", kept("old.example")) + human(0, "p2") + own, "", "", "curl own", "", "own.example:443"},
		{"a sub-agent's too", true, own, untoldRun(3, "s", "curl sub") + untoldRes(4, "p2", "s", kept("sub.example")), `{"finished":true}`, "", "", "own.example:443 sub.example:443"},
		{"... that was started before the user's word and is at work", true, own, untoldRun(3, "s", "curl sub") + untoldRes(4, "p1", "s", kept("sub.example")), "{}", "", "", "own.example:443 sub.example:443"},
		{"... that has just finished", true, own, untoldRun(3, "s", "curl sub") + untoldRes(4, "p1", "s", kept("sub.example")), `{"finished":true}`, "", "", "own.example:443 sub.example:443"},
		{"one that was over before the user's word", true, own, untoldRun(-9, "s", "curl sub") + untoldRes(-8, "p1", "s", kept("sub.example")), `{"finished":true}`, "curl own", "", "own.example:443"},
		{"one of before that never said that it finished", true, own, untoldRun(-9, "s", "curl sub") + untoldRes(-8, "p1", "s", kept("sub.example")), "{}", "", "", "own.example:443 sub.example:443"},
		{"one that was killed the day before", true, own, untoldRun(-day-9, "s", "curl sub") + untoldRes(-day-8, "p1", "s", kept("sub.example")), "{}", "curl own", "", "own.example:443"},
		{"a long record that was over", true, own, strings.Repeat(untoldRun(-9, "s", "ls")+untoldRes(-8, "p1", "s", ""), 6000), `{"finished":true}`, "curl own", "", "own.example:443"},
		{"a window, for the only call at work", false, untoldRun(1, "a", "make"), "", "", "make", "a", ""},
		{"... beside a sub-agent's at work", false, untoldRun(1, "a", "make"), untoldRun(3, "s", "git push"), "{}", "", "", ""},
		{"... beside one that was cut off before the user's word", false, untoldRun(1, "a", "make"), untoldRes(-9, "p1", "q", "") + untoldRun(-8, "s", "ls"), `{"finished":true}`, "make", "a", ""},
		{"... with a field that a line has, in what a call is given", false, untoldRun(1, "a", "sleep 100") + untoldUse(1, "b", "mcp__db__drop", `{"table":"users","isSidechain":true}`), "", "", "", "", ""},
		{"... beside one that has no id", false, untoldRun(1, "a", "make") + untoldRun(1, "", "ls"), "", "", "", "", ""},
		{"... for a call that has a result", false, untoldRun(1, "a", "make") + untoldRes(2, "p2", "a", ""), "", "", "", "", ""},
	} {
		// A file's time says nothing: coarse, or another machine's.
		for _, off := range []time.Duration{0, -15 * time.Minute, -48 * time.Hour, 48 * time.Hour} {
			h, d := seatRun(t), t.TempDir()
			record := filepath.Join(d, "w.jsonl")
			h.TPath, h.Tid = jsonx.Esc(record), "p2" // (as the event names it)
			rec := human(0, "p2") + c.rec
			if strings.Contains(c.rec, "human") {
				rec = c.rec
			}
			if strings.HasSuffix(c.rec, woken) {
				h.Tid = "p3"
			}
			putFile(t, record, rec)
			if c.sub != "" {
				f := filepath.Join(d, "w", "subagents", "agent-s1.jsonl")
				putFile(t, f, c.sub)
				putFile(t, strings.TrimSuffix(f, ".jsonl")+".meta.json", c.meta)
				at := time.Unix(1793232000, 0).Add(off)
				_ = os.Chtimes(f, at, at)
			}
			ls, id := h.claudeCall(c.card)
			m := jsonx.Map(ls)
			var hosts []string
			for k := 0; m["blocked."+itoa(int64(k))].P != ""; k++ {
				hosts = append(hosts, m["blocked."+itoa(int64(k))].V)
			}
			if got := m["tool_input.command"].V; got != c.want || id != c.id || strings.Join(hosts, " ") != c.hos {
				t.Errorf("%s (file %s): %q %q %q", c.name, off, got, id, hosts)
			}
		}
	}
}

// A record that ends anywhere: no command but a whole one of it.
func TestClaudeCallHalfWritten(t *testing.T) {
	h := seatRun(t)
	record := filepath.Join(t.TempDir(), "w.jsonl")
	h.TPath, h.Tid = jsonx.Esc(record), "p2"
	named := 0
	rec := untoldAt(0, `{"type":"user","promptId":"p2","turnOrigin":"human","message":{"content":"go"}}`) + untoldRun(1, "a", "first --all") +
		untoldRes(2, "p2", "a", fmt.Sprintf(untoldKept, "own.example")) + untoldRun(3, "b", "second /tmp/abc")
	for n := 0; n <= len(rec); n++ {
		putFile(t, record, rec[:n])
		for _, card := range []bool{false, true} {
			ls, _ := h.claudeCall(card)
			if got := jsonx.Map(ls)["tool_input.command"].V; got != "" && got != "first --all" && got != "second /tmp/abc" {
				t.Fatalf("cut at %d: %q", n, got)
			} else if got != "" {
				named++
			}
		}
	}
	if named == 0 {
		t.Error("it never names one")
	}
}
