package fault

import (
	"strings"
	"testing"
	"time"
)

func TestTableIsWhole(t *testing.T) {
	r := read(table)
	known := map[string]bool{Limit: true, Auth: true, Billing: true, Service: true, Network: true, Context: true, Config: true}
	for _, m := range []map[string]string{r.names, r.coarse, r.status} {
		if len(m) == 0 {
			t.Error("an empty list")
		}
		for k, v := range m {
			if !known[v] || k != strings.ToLower(k) && k != "5xx" {
				t.Errorf("%s: %s", k, v)
			}
		}
	}
}

// A sentence decides nothing: neither the kind, nor the status, nor when a limit ends.
func TestWordsDecideNothing(t *testing.T) {
	now := time.Date(2026, 12, 23, 13, 20, 0, 0, time.UTC)
	for _, text := range []string{
		"You've hit your session limit · resets 3:45pm (Asia/Seoul)", "usage limit reached. Try again in 1d 2h",
		"Please log in again: 401", "The test timed out, found 404 files", "세션 한도에 도달했습니다. 오후 3시 45분에 풀립니다.",
	} {
		if got := Of(Told{Text: text}, now); got != (Fault{Kind: Unknown}) {
			t.Errorf("%s: %+v", text, got)
		}
		if got := Of(Told{Names: []string{"overloaded_error"}, Text: text}, now); got != (Fault{Kind: Service}) {
			t.Errorf("%s: %+v", text, got)
		}
	}
}

func TestReset(t *testing.T) {
	now := time.Unix(1797953122, 0)
	limit := []string{"rate_limit"}
	for _, c := range []struct {
		t    Told
		want int64
	}{
		{Told{Names: limit, Reset: now.Unix() + 60}, now.Unix() + 60},
		{Told{Names: limit, Text: `{"error":{"type":"usage_limit_reached","resets_at":1797960000}}`}, 1797960000},
		{Told{Names: limit, Text: "metadata:map[quotaResetTimeStamp:2026-12-23T00:25:22Z] reason"}, time.Date(2026, 12, 23, 0, 25, 22, 0, time.UTC).Unix()},
		{Told{Names: limit, Text: "map[@type:type.googleapis.com/google.rpc.RetryInfo retryDelay:7200s]"}, now.Unix() + 7200},
		// Told, but not believed: past, or further than any limit lasts.
		{Told{Names: limit, Reset: 1700000000}, 0},
		{Told{Names: limit, Reset: now.Unix() + 90*86400}, 0},
		// No limit, no reset.
		{Told{Status: 500, Reset: now.Unix() + 60}, 0},
	} {
		if got := Of(c.t, now).Reset; got != c.want {
			t.Errorf("%+v: %d, want %d", c.t, got, c.want)
		}
	}
}
