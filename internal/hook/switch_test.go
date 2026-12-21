package hook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// A relay's operator switches (if/relay-http#switches): 503 service-disabled turns the link off
// for a minute; 503 status-disabled refuses that status push alone, so it is not tried again and
// the link stays on for the requests and sign-ins that still go.
func TestRelaySwitches(t *testing.T) {
	for _, c := range []struct {
		name, error string
		paused      bool
		push        string
	}{
		{"service-disabled", "service-disabled", true, "http503"},
		{"service_disabled", "service_disabled", true, "http503"},
		{"status-disabled", "status-disabled", false, "status-disabled"},
		{"another 503", "unavailable", false, "http503"},
	} {
		t.Run(c.name, func(t *testing.T) {
			waits := noWaits(t)
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				w.WriteHeader(503)
				_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\""+c.error+"\"}")
			}))
			t.Cleanup(srv.Close)
			h, l := retryHome(t, srv.URL, false)
			h.retry = true
			a := h.post(context.Background(), l, "done", "{}", 0)
			tries := int32(1)
			if !c.paused && c.push == "http503" {
				tries = 3 // any other 503 is tried again
			}
			if a.code != 503 || n.Load() != tries || int32(a.tries) != tries || a.push != c.push || (tries == 1 && len(*waits) != 0) {
				t.Errorf("%+v, %d sent, waits %v", a, n.Load(), *waits)
			}
			if sys.IsFile(h.run(l.ID+".paused")) != c.paused || h.relayIsOff(l) != c.paused {
				t.Errorf("paused %v, want %v", sys.IsFile(h.run(l.ID+".paused")), c.paused)
			}
			// The next event (a question) still finds the link, unless it is paused.
			if (h.loadLink(l.File) == nil) != c.paused {
				t.Errorf("the link for the next event: loaded %v", h.loadLink(l.File) != nil)
			}
			if b, _ := sys.Head(h.logFile(), 1<<16); c.push == "status-disabled" && !strings.Contains(b, "http=503 push=status-disabled") {
				t.Errorf("log:\n%s", b)
			}
		})
	}
}
