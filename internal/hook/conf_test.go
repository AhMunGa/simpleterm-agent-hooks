package hook

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

// The read vectors of SimpleTerm if/hook-conf-vectors#read-vectors.
func TestConfVectors(t *testing.T) {
	b, err := os.ReadFile("../../tests/fixtures/conf/read-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			ID      string
			FileHex string `json:"file_hex"`
			Key     string
			Want    json.RawMessage
			What    string
		}
	}
	if err := json.Unmarshal(b, &f); err != nil || len(f.Vectors) == 0 {
		t.Fatal(err, len(f.Vectors))
	}
	word := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	for _, v := range f.Vectors {
		raw, err := hex.DecodeString(v.FileHex)
		if err != nil {
			t.Fatal(v.ID, err)
		}
		s := string(raw[:min(len(raw), 4096)])
		h := &Hook{conf: &s}
		want, got := "", ""
		if json.Unmarshal(v.Want, &want) != nil {
			// done_delay has a default per agent.
			var per map[string]string
			if err := json.Unmarshal(v.Want, &per); err != nil || v.Key != "done_delay" {
				t.Fatal(v.ID, string(v.Want), err)
			}
			for a, w := range per {
				h.Agent = a
				if g := itoa(h.doneDelay()); g != w {
					t.Errorf("%s done_delay of %s: %s, want %s", v.ID, a, g, w)
				}
			}
			continue
		}
		switch v.Key {
		case "claude_wait":
			got = itoa(h.waitCap("claude"))
		case "codex_wait":
			got = itoa(h.waitCap("codex"))
		case "agy_wait":
			got = itoa(h.waitCap("agy"))
		case "opencode_wait":
			got = itoa(h.waitCap("opencode"))
		case "poll_wait":
			got = itoa(h.pollWait())
		case "usage":
			got = word(h.usageOn())
		case "usage_ask", "usage_ask_codex", "usage_ask_agy":
			got = word(h.confOn(v.Key))
		case "done_delay":
			got = itoa(h.doneDelay())
		case "bg_done_after":
			got = itoa(h.confInt(v.Key, 600))
		case "codex_goal_check":
			got = itoa(h.confInt(v.Key, 5))
		case "ask_delay":
			got = itoa(h.confInt(v.Key, 2))
		default:
			t.Errorf("%s: no reader for key %s (%s)", v.ID, v.Key, v.What)
			continue
		}
		if got != want {
			t.Errorf("%s %s: %s, want %s (%s)", v.ID, v.Key, got, want, strconv.Quote(s[:min(len(s), 80)]))
		}
	}
}
