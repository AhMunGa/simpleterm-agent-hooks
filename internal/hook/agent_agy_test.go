package hook

import (
	"os"
	"os/exec"
	"path/filepath"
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
