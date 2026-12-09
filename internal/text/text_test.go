package text

import "testing"

func TestAsks(t *testing.T) {
	for s, want := range map[string]bool{
		"Which database should I use?":                  true,
		"Done. All 12 tests pass.":                      false,
		"어떤 방식으로 진행할까요?":                                true,
		"테스트를 모두 통과했습니다.":                               false,
		"Should I also update the docs, or leave them?": true,
		"": false,
	} {
		if got := Asks(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}

func TestService(t *testing.T) {
	for s, want := range map[string]bool{
		"npm run dev": true, "python3 -m http.server 8000": true, "npm test": false, "sleep 45; echo done": false, "": false,
	} {
		if got := Service(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}

// FuzzText: no text of an agent makes these panic.
func FuzzText(f *testing.F) {
	for _, s := range []string{"a?", "\x60\x60\x60\nx\n", "1. a\n2. b?", "cat <<'E'\nx\nE\nnpm run dev &", "\\x", "\xff", "$((", "\"'"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { _, _ = Asks(s), Service(s) })
}
