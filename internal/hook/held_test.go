package hook

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// A tunnel's held answer (the app holds the request back for a wait the user is looking at) asks
// for nothing more: the request is sent once, the child that sent it ends at once and leaves no
// mark, as for any suppressed answer. Until 0.18.0 it stayed and sent it again every 5 seconds.
func TestHeldIsSentOnce(t *testing.T) {
	runJobsHere(t)
	t1 := newFake(t)
	h, _ := deliverHome(t, map[string]*fakeLink{"t1": t1})
	t1.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"suppressed\",\"held\":true}" })
	h.MsgF = "MCP server spike requests your input"
	h.ask("claude_notif", wire.Param{K: "ntype", V: "elicitation_dialog"})
	if !h.Spec.Has("req.wait", "none") {
		t.Fatalf("not an undecidable request: %+v", h.Spec)
	}
	h.alert("question")
	start := time.Now()
	h.flush()
	ms, _ := filepath.Glob(h.run("held.*"))
	if n := len(t1.got("/v1/ingest")); n != 1 || time.Since(start) > 3*time.Second || len(ms) != 0 {
		t.Errorf("%d sent in %v, marks %v", n, time.Since(start), ms)
	}
}
