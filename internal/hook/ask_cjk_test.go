package hook

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// relayPlain is the plaintext of simpleterm ask's request for link l, decidable.
func relayPlain(t *testing.T, o AskOpts, l *links.Link) (string, map[string]any) {
	t.Helper()
	a, ev, _, _ := askPlain(t, o, l)
	e := a.h.newEvent(ev, a.h.Rid)
	e.Nonce = newNonce()
	p, _ := a.h.plain(l, e)
	var j map[string]any
	if err := json.Unmarshal([]byte(p), &j); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return p, j
}

// firstQ is the first question of a plaintext's request.
func firstQ(j map[string]any) map[string]any {
	return j["req"].(map[string]any)["ask"].(map[string]any)["qs"].([]any)[0].(map[string]any)
}

// A Korean question of 60 to 110 syllables and its options reach a relay whole: no cut, so a
// phone may show it as a quick question (if/relay-push-buttons#choices), within the 2048 bytes.
func TestAskKoreanOnARelay(t *testing.T) {
	askHome(t)
	relay := askLink(false, true)
	syllables := []rune(strings.Repeat("배포를계속할까요지금바로", 12))
	for _, n := range []int{60, 80, 100, 110} {
		q := string(syllables[:n])
		for _, opts := range [][]string{
			{"네, 진행합니다", "아니요, 잠시만요"},
			{strings.Repeat("가", 42), strings.Repeat("나", 42), "건너뛰기, 다음에"},
		} {
			o := AskOpts{Question: q, Timeout: 120, Choices: opts}
			p, j := relayPlain(t, o, relay)
			if len(p) > wire.RelayMax {
				t.Errorf("%d syllables: %d bytes", n, len(p))
			}
			if _, cut := j["cut"]; cut {
				t.Errorf("%d syllables, %d options: cut %v", n, len(opts), j["cut"])
			}
			q0 := firstQ(j)
			if q0["q"] != q || utf8.RuneCountInString(q) != n {
				t.Errorf("%d syllables: q %q", n, q0["q"])
			}
			for k, o := range q0["opts"].([]any) {
				if o.(map[string]any)["l"] != opts[k] {
					t.Errorf("%d syllables: option %d %q", n, k, o)
				}
			}
			if can, _ := json.Marshal(j["req"].(map[string]any)["can"]); string(can) != "[\"answer\",\"deny\"]" {
				t.Errorf("%d syllables: can %s", n, can)
			}
			// Before 0.15.0 a relay kept 160 bytes of a question and 64 of an option.
			if len(q) <= 160 {
				t.Errorf("%d syllables in %d bytes", n, len(q))
			}
		}
	}
}

// An option of 43 syllables is cut on a relay between syllables (129 bytes: 42 kept and the
// cut recorded), and goes whole to a tunnel.
func TestAskKoreanOptionCut(t *testing.T) {
	askHome(t)
	o := AskOpts{Question: "고를까요?", Timeout: 120, Choices: []string{strings.Repeat("다", 43), "아니요"}}
	for _, c := range []struct {
		l    *links.Link
		want string
	}{{askLink(false, true), strings.Repeat("다", 42)}, {askLink(true, true), strings.Repeat("다", 43)}} {
		_, j := relayPlain(t, o, c.l)
		if got := firstQ(j)["opts"].([]any)[0].(map[string]any)["l"]; got != c.want {
			t.Errorf("tunnel %v: %q", c.l.Tunnel, got)
		}
		cut, _ := j["cut"].(map[string]any)
		if !c.l.Tunnel && (cut == nil || cut["req.ask.qs.0.opts.0.l"] != float64(129)) {
			t.Errorf("relay cut %v", j["cut"])
		}
		if c.l.Tunnel && j["cut"] != nil {
			t.Errorf("tunnel cut %v", j["cut"])
		}
	}
}
