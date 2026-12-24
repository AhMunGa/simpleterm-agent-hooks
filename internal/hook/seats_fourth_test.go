package hook

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Three picked sessions live; s1, a new conversation, asks in a pane whose line was picked before them all, or after.
// Whichever way that line is found, and also where the file cannot be written, three ring and no fourth: s1 counts the
// others, and each of them counts s1.
func TestFourthIsSilent(t *testing.T) {
	const seen = "\t1793231000\t" // (one of long ago, whose session has no record, goes when the file is written)
	line := func(sid, mk, level string, at int) string {
		return "claude-code\t" + sid + "\t" + mk + "\t" + level + seen + strconv.Itoa(at) + "\n"
	}
	const pane = "tmux %1 work"
	for _, c := range []struct {
		how   string
		lines func(at int) string
	}{
		{"the line moves to it", func(at int) string { return line("old", pane, "needs-reply", at) }},
		{"the lock is held", func(at int) string { return line("old", pane, "needs-reply", at) }},
		{"a link to the file", func(at int) string { return line("old", pane, "needs-reply", at) }},
		{"the file is too large", func(at int) string { return line("old", pane, "needs-reply", at) }},
		{"its session ended, and a hook of it comes late", func(at int) string { return line("old", pane, "needs-reply", at) }},
		{"a line of its own", func(at int) string { return line("s1", pane, "needs-reply", at) }},
		// It was off in the pane it left; here the user turned it on.
		{"a link to the file, and a line of each pane", func(at int) string {
			return line("s1", "tmux %7 work", "none", at) + line("-", pane, "needs-reply", at)
		}},
		{"a link to the file, and another session in its pane", func(at int) string { return line("old", pane, "needs-reply", at) }},
	} {
		for _, first := range []bool{false, true} {
			t.Run(c.how+map[bool]string{false: ", picked first of all", true: ", picked last"}[first], func(t *testing.T) {
				h := seatRun(t)
				seatProcs(t, func(pid int) string { return map[bool]string{false: "codex", true: "claude-code"}[pid == 9] }, func() int { return 0 })
				at := 1
				if first {
					at = 900
				}
				text := "v=1\n" + c.lines(at)
				for i := range 3 {
					sid := "c" + strconv.Itoa(i)
					text += "codex\t" + sid + "\t-\tneeds-reply" + seen + strconv.Itoa(100+i) + "\n"
					putSeat(h, seat{agent: "codex", sid: sid, pid: i + 2, marker: "-", seen: h.Now})
				}
				// (Another agent is heard in its pane: it lives there still where its process does.)
				putSeat(h, seat{agent: "claude-code", sid: "s1", pid: 9, marker: pane, seen: h.Now})
				if strings.HasSuffix(c.how, "too large") {
					text += strings.Repeat("agent\tx\tv=9 "+strings.Repeat("padding ", 20)+"\n", alertsMax/160)
				}
				costAlerts(t, h, text)
				if strings.HasPrefix(c.how, "a link") {
					f, real := h.alertFile(), filepath.Join(t.TempDir(), "alerts")
					if err := sys.Write(real, text); err != nil {
						t.Fatal(err)
					}
					_ = sys.Remove(f)
					if err := os.Symlink(real, f); err != nil {
						t.Skip(err)
					}
				}
				if strings.HasPrefix(c.how, "the lock") {
					unlock, err := sys.Lock(WriteLock(h.StDir), alertLockWait)
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
				}
				if strings.HasSuffix(c.how, "in its pane") {
					putSeat(h, seat{agent: "opencode", sid: "o1", marker: pane, seen: h.Now + 1})
				}
				ask := func(app, sid, mk string, move bool) (level string, seat bool) {
					h.App, h.Al.Sid, h.Al.Mk = app, sid, mk
					h.alertLevel(move, false, false)
					level = h.level()
					s := h.seatsOf(&Event{Ev: "permission"})
					own := h.seatID(seatName(app, sid))
					if s == nil || s.Seat != own {
						t.Errorf("%s does not say whose it is: %+v", sid, s)
						return level, false
					}
					return level, slices.ContainsFunc(s.Seats, func(x relay.Seat) bool { return x.ID == own })
				}
				// (c0 was picked first of the three: it is the fourth where s1 was picked after them.)
				want := map[string]bool{"s1": first, "c0": !first, "c1": true, "c2": true}
				for _, sid := range []string{"s1", "c0", "c1", "c2"} {
					app, mk := "codex", "-"
					if sid == "s1" {
						app, mk = "claude-code", pane
					}
					level, seat := ask(app, sid, mk, sid == "s1" && !strings.HasPrefix(c.how, "its session ended"))
					if (level != "none") != want[sid] || seat != want[sid] {
						t.Errorf("%s at %s, a seat told to the relay %v, want %v: %q", sid, level, seat, want[sid], bellTexts(h.bells()))
					}
				}
			})
		}
	}
}
