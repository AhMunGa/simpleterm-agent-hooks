package hook

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
)

// What six agents really told of a failed turn, each sorted by the names and codes in it.
func TestMeasuredFailures(t *testing.T) {
	b, err := os.ReadFile("../../tests/fixtures/errors/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Now   int64 `json:"now"`
		Cases []struct {
			Agent, Case, Text, Kind string
			Names                   []string
			Status, HTTP            int
			Reset, At               int64
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) < 64 {
		t.Fatalf("%d cases", len(f.Cases))
	}
	codes := map[string][]*regexp.Regexp{"claude-code": claudeCodes, "grok": {grokCodes}, "antigravity": agyCodes}
	for _, c := range f.Cases {
		got := fault.Of(fault.Told{Names: c.Names, Status: c.Status, Text: c.Text, Reset: c.Reset, Forms: codes[c.Agent]}, time.Unix(f.Now, 0))
		if want := (fault.Fault{Kind: c.Kind, Status: c.HTTP, Reset: c.At}); got != want {
			t.Errorf("%s %s: %+v, want %+v: %s", c.Agent, c.Case, got, want, c.Text)
		}
	}
}
