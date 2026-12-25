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
		// No word asks, in no language.
		"더 필요한 것이 있으면 말씀해 주세요.": false, "진행하시겠습니까": false, "Let me know which option you prefer.": false,
		"続けますか？": true, "要继续吗？": true,
		// The last sentence alone.
		"要继续吗？ 我在等。": false, "Should I go on? The tests run meanwhile.": false, "Two ways. Which one?\\n": true, "Which one?\\n1. A\\n2. B": false,
		// What closes it is no sentence of its own; a table and code are left out.
		"“계속할까요?”": true, "(계속할까요？）": true, "「続けますか？」": true, "계속할까요? 😊": true, "**계속할까요?**": true, "\\\"Go on?\\\"": true, "계속할까요?\\n\\n---": true,
		"어느 쪽으로 할까요?\\n\\n| a | b |\\n|---|---|\\n| 1 | 2 |": true, "실행할까요?\\n\x60\x60\x60\\nrm x\\n\x60\x60\x60": true,
		"결과입니다.\\n| 될까? | 예 |": false, "계속할까요? 😊 기다리겠습니다.": false, "끝났습니다. (?)": false,
	} {
		if got := Asks(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}

// FuzzText: no text of an agent makes these panic.
func FuzzText(f *testing.F) {
	for _, s := range []string{"a?", "\x60\x60\x60\nx\n", "1. a\n2. b?", "\\x", "\xff", "$((", "\"'"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { _ = Asks(s) })
}
