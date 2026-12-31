package hook

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

func TestAgyStores(t *testing.T) {
	app := filepath.Join(string(filepath.Separator)+"home", "u", ".gemini", "antigravity-cli")
	at := func(p ...string) string { return filepath.Join(append([]string{app}, p...)...) }
	for _, c := range []struct{ tpath, steps, all, id string }{
		{at("brain", "c-1", ".system_generated", "logs", "transcript_full.jsonl"), at("conversations", "c-1.db"), at("conversation_summaries.db"), "c-1"},
		{at("brain", "c-1", ".system_generated", "logs", "transcript.jsonl"), at("conversations", "c-1.db"), at("conversation_summaries.db"), "c-1"},
		{at("elsewhere", "c-1", ".system_generated", "logs", "transcript_full.jsonl"), "", "", ""},
		{filepath.Join(string(filepath.Separator)+"x", "t.jsonl"), "", "", ""},
		{"t.jsonl", "", "", ""},
		{"", "", "", ""},
	} {
		steps, all, id := agyStores(c.tpath)
		if steps != c.steps || all != c.all || id != c.id {
			t.Errorf("%q: %q %q %q", c.tpath, steps, all, id)
		}
	}
}

// Which window is in front, as it was measured (1.6.5): steps that wait, when each asked, and what was answered before.
func TestAgyFirst(t *testing.T) {
	for _, c := range []struct {
		name string
		asks []agyAsk
		want int64
	}{
		{"none", nil, 0},
		{"answered", []agyAsk{{6, 10, 20}}, 0},
		{"one", []agyAsk{{6, 10, 0}}, 6},
		{"the first that asked", []agyAsk{{11, 957, 0}, {12, 956, 0}}, 12},
		{"the first that asked, a lower one", []agyAsk{{21, 42, 0}, {22, 618, 0}}, 21},
		{"after an answer the lowest", []agyAsk{{6, 10, 50}, {7, 13, 0}, {8, 11, 0}, {9, 14, 0}}, 7},
		{"after an answer one that asked since", []agyAsk{{6, 10, 50}, {7, 63, 0}, {8, 61, 0}}, 8},
		{"after an answer one that waited, before one that asked since", []agyAsk{{6, 10, 50}, {7, 63, 0}, {8, 11, 0}}, 8},
		{"a call that asks again", []agyAsk{{6, 10, 50}, {6, 70, 0}, {7, 12, 0}}, 7},
		{"no times", []agyAsk{{9, 0, 0}, {8, 0, 0}}, 8},
	} {
		front, ok := agyFirst(c.asks)
		if front.step != c.want || ok != (c.want != 0) {
			t.Errorf("%s: %d %v", c.name, front.step, ok)
		}
	}
}

func TestAgyAsks(t *testing.T) {
	part := func(f byte, b string) string { return string([]byte{f<<3 | 2, byte(len(b))}) + b }
	state := func(status byte, s, ns string) string {
		return part(1, string([]byte{8, status})+part(2, "\x08"+s+"\x10"+ns))
	}
	// (Measured: to come, at work, waits.)
	real := "\xd2\x01\x36" + "\n\x10\x08\x01\x12\x0c\x08\xa2\xaf\xd2\xd9\x06\x10\xf0\xda\xf1\x87\x02" + "\n\x10\x08\x02\x12\x0c\x08\xa2\xaf\xd2\xd9\x06\x10\xe0\x9f\xbe\x88\x02" +
		"\n\x10\x08\x09\x12\x0c\x08\xa2\xaf\xd2\xd9\x06\x10\xd0\x89\x84\xa3\x02"
	all := func(states string) string {
		return "\x08\x01\x0d1234" + "\xd2\x01" + string([]byte{byte(len(states))}) + states + "\xa2\x02\x01x"
	}
	for _, c := range []struct {
		name, meta string
		status     int64
		want       []agyAsk
	}{
		{"measured", real, agyWaits, []agyAsk{{3, 1798608802*1e9 + 610338000, 0}}},
		{"asked twice", all(state(2, "\x01", "\x05") + state(9, "\x02", "\x06") + state(2, "\x03", "\x07") + state(9, "\x04", "\x08")), agyWaits,
			[]agyAsk{{3, 2e9 + 6, 3e9 + 7}, {3, 4e9 + 8, 0}}},
		{"answered", all(state(9, "\x02", "\x06") + state(3, "\x03", "\x07")), agyDone, []agyAsk{{3, 2e9 + 6, 3e9 + 7}}},
		{"never asked", all(state(2, "\x01", "\x05")), agyDone, nil},
		{"no times", "", agyWaits, []agyAsk{{3, 0, 0}}},
		{"not a message", "\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff", agyWaits, []agyAsk{{3, 0, 0}}},
		{"cut", real[:20], agyWaits, []agyAsk{{3, 0, 0}}},
	} {
		if got := agyAsks(3, c.status, c.meta); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A window is told within a quarter of a second, and one that stands all night costs a look a second.
func TestAgyPace(t *testing.T) {
	var looks int
	for age := time.Duration(0); age < time.Hour; age += agyPace(age) {
		looks++
		if d := agyPace(age); d > time.Second || age < 30*time.Second && d > 250*time.Millisecond {
			t.Fatalf("%s after %s", d, age)
		}
	}
	if looks > 3800 {
		t.Errorf("%d looks an hour", looks)
	}
}

// What a session does now, for an app that connects in the middle of it: by the store, whatever the hooks heard.
func TestAgyDoing(t *testing.T) {
	py := "python3"
	if sys.Windows {
		py = "python"
	}
	if _, err := exec.LookPath(py); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("no Python")
	}
	for _, c := range []struct {
		name, store, heard string
		ago                int64
		asks               bool
		want               string
	}{
		{"a refused call ended its turn, and no hook told", "IDLE", "running", 50, false, "idle"},
		{"its turn goes on", "RUNNING", "running", 50, false, "running+50"},
		{"its turn has just begun, and the store is late", "IDLE", "running", 1, false, "running+1"},
		{"it rests", "IDLE", "idle", 50, false, "idle+50"},
		{"a sub-agent of one that rests asks", "IDLE", "idle", 50, true, "waiting+60"},
		{"it asks", "RUNNING", "running", 50, true, "waiting+60"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := seatRun(t)
			seatProcs(t, func(int) string { return "antigravity" }, func() int { return 0 })
			h.Agent, h.AwSid, h.AwWho, h.Links = "agy", "s1", "m", nil
			app := t.TempDir()
			f := filepath.Join(app, "brain", "s1", ".system_generated", "logs", "transcript_full.jsonl")
			putFile(t, f, "")
			if out, err := exec.Command(py, "-I", "-c", "import sqlite3, sys\nc = sqlite3.connect(sys.argv[1])\n"+
				"c.execute('create table conversation_summaries (conversation_id text, status text, primary key (conversation_id))')\n"+
				"c.execute('insert into conversation_summaries values (?, ?)', ('s1', 'CASCADE_RUN_STATUS_' + sys.argv[2]))\nc.commit()",
				filepath.Join(app, "conversation_summaries.db"), c.store).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			if c.asks {
				h.Tool = "run_command"
				h.ask(byForm, "agy_perm")
				h.wait("permission", "shared")
				fs, _ := filepath.Glob(h.run("aw.agy.s1.m.*"))
				if len(fs) != 1 {
					t.Fatalf("%d records of the request", len(fs))
				}
				at := time.Unix(h.Now-60, 0)
				_ = os.Chtimes(fs[0], at, at)
			}
			putFile(t, h.doingFile("s1"), c.heard+" "+itoa(h.Now-c.ago)+"\n")
			putFile(t, filepath.Join(h.StDir, "sessions", "antigravity", "s1.json"), `{"v":1,"sid":"s1","tpath":"`+jsonx.Esc(f)+`"}`)
			h.App, h.Al.Sid = "", ""
			putSeat(h, seat{agent: "antigravity", sid: "s1", pid: 7, seen: h.Now, began: "terminal", marker: "-"})
			if got, want := strings.Join(h.live(), ", "), "antigravity s1 "+c.want+" terminal -"; got != want {
				t.Errorf("%q, want %q", got, want)
			}
		})
	}
}

// A step asks for its command, then to run it outside the sandbox, then for something else: each window is told by its own word.
func TestAgyActionOfThisWindow(t *testing.T) {
	const conv = "11111111-2222-4333-8444-555555555555"
	action := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if action == "gone" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"steps":[{"status":"CORTEX_STEP_STATUS_WAITING","metadata":{"sourceTrajectoryStepInfo":{"trajectoryId":"t","stepIndex":6}},`+
			`"requestedInteraction":{"permission":{"resource":{"action":%q}}}}]}`, action)
	}))
	defer s.Close()
	app := t.TempDir()
	if err := os.Mkdir(filepath.Join(app, "daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	server := fmt.Sprintf(`{"httpPort":%s,"csrfToken":"stand-in","pid":%d}`, s.URL[strings.LastIndexByte(s.URL, ':')+1:], os.Getpid())
	if err := os.WriteFile(filepath.Join(app, "daemon", "cli_1.json"), []byte(server), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &Hook{Agent: "antigravity", StDir: t.TempDir(), Facts: jsonx.Facts(`{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`)}
	h.Watch.File, h.Watch.Asked, h.Watch.Pid = filepath.Join(app, "conversations", conv+".db"), "s6", os.Getpid()
	for _, c := range []struct{ action, told string }{
		{"command", ""}, {"unsandboxed", "unsandboxed"}, {"a \"b\"", `a \"b\"`}, {"unsandboxed", "unsandboxed"}, {"command", ""}, {"unsandboxed", "unsandboxed"}, {"gone", ""},
	} {
		action = c.action
		if by := (agy{}).way(h); (by == nil) != (action == "gone") {
			t.Errorf("%s: %v", action, by)
		}
		f := jsonx.Map(h.facts())
		if got := f["asks.action"].V; got != c.told || f["toolCall.args.CommandLine"].V != "ls" {
			t.Errorf("%s is told as %q of %v", action, got, f)
		}
	}
}
