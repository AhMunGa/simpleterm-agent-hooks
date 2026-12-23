package hook

import (
	"strings"
	"testing"
)

// Screens of Antigravity CLI 1.6.3 with a sub-agent's window, 45, 60 and 110 columns wide [measured].
var agyStrips = []struct{ screen, cmd string }{
	{`
  도우미에게 맡깁니다.

● Spawned 1 subagent (ctrl+o to expand)

  도우미가 끝냈습니다.

 ┃ self: 의존성 설치 needs approval for
 ┃ Bash
 ┃ ───────────────────────────────────────
 ┃
 ┃ npm install left-pad --save-dev
 ┃
 ┃ ctrl+k approve · alt+j manage
─────────────────────────────────────────────
>
─────────────────────────────────────────────
  ● Agent(self: 의존성 설치)  Blocked... · 1s
─────────────────────────────────────────────
? for shortcuts  ⚑ 1 needs you · alt+[ agents`, "npm install left-pad --save-dev"},
	{`> 도우미실행 해줘

  도우미에게 맡깁니다.

● Spawned 1 subagent (ctrl+o to expand)

  도우미가 끝냈습니다.

 ┃ self: 의존성 설치 needs approval for Bash
 ┃ ────────────────────────────────────────────────────────────────────────────────────────────────────────
 ┃
 ┃ npm install left-pad --save-dev
 ┃
 ┃ ctrl+k approve · alt+j manage
──────────────────────────────────────────────────────────────────────────────────────────────────────────────
>
──────────────────────────────────────────────────────────────────────────────────────────────────────────────
  ● Agent(self: 의존성 설치) · Gemini 4 Neon  Blocked · Bash · 1s
──────────────────────────────────────────────────────────────────────────────────────────────────────────────
? for shortcuts                     Gemini 4 Neon · high · 1 subagent · /agents · ⚑ 1 needs you · alt+[ agents`, "npm install left-pad --save-dev"},
	{`
  도우미가 끝냈습니다.

 ┃ self: 정리 needs approval for Bash
 ┃ ───────────────────────────────────────
 ┃
 ┃ for d in build dist .dart_tool coverage
 ┃ tmp; do echo "$d를 지웁니다"; rm -rf
 ┃ "$HOME/shop/$d"; done && find . -name
 ┃ "*.orig" -newer cart.py -not -path
 ┃ "./.git/*" -print -delete && npm install
 ┃ left-pad --save-dev
 ┃
 ┃ ctrl+k approve · alt+j manage
─────────────────────────────────────────────
>
─────────────────────────────────────────────
  ● Agent(self: 정리)  Blocked · Bash · 1s
─────────────────────────────────────────────
? for shortcuts  ⚑ 1 needs you · alt+[ agents`, `for d in build dist .dart_tool coverage tmp; do echo "$d를 지웁니다"; rm -rf "$HOME/shop/$d"; done && find . -name "*.orig" -newer cart.py -not -path "./.git/*" -print -delete && npm install left-pad --save-dev`},
	{`  도우미에게 맡깁니다.

● Spawned 1 subagent (ctrl+o to expand)

  도우미가 끝냈습니다.

 ┃ self: 커밋 needs approval for Bash
 ┃ ──────────────────────────────────────────────────────
 ┃
 ┃ git commit --allow-empty -m "fix: \"인용\" 처리
 ┃
 ┃ 둘째 줄 C:\\work" && echo 'install'
 ┃
 ┃ ctrl+k approve · alt+j manage
────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────
  ● Agent(self: 커밋)  Blocked · Bash · 1s
────────────────────────────────────────────────────────────
? for shortcuts			⚑ 1 needs you · alt+[ agents`, "git commit --allow-empty -m \"fix: \\\"인용\\\" 처리\n\n둘째 줄 C:\\\\work\" && echo 'install'"},
}

func TestAgyStrip(t *testing.T) {
	for k, x := range agyStrips {
		a := agyScreen(x.screen)
		if !a.ok || !a.open || !a.sub || agyKey(a.what) != agyKey(x.cmd) {
			t.Errorf("%d: %+v, want %q", k, a, noBlanks(x.cmd))
		}
		for _, other := range []string{"npm install left-pad", "--save-dev", x.cmd + " && reboot"} {
			if agyKey(a.what) == agyKey(other) {
				t.Errorf("%d is taken for %q", k, other)
			}
		}
	}
	// Answered: the strip is gone. The session's own window has none.
	if a := agyScreen(strings.Replace(agyStrips[0].screen, "⚑ 1 needs you", "", 1)); a.open {
		t.Errorf("no window: %+v", a)
	}
	if a := agyScreen("╭────╮\n│ Command │\n│ npm test │\n│ › 1. Yes │\n╰────╯\n esc to cancel   ⚑ 1 needs you\n"); !a.open || a.sub {
		t.Errorf("the session's own: %+v", a)
	}
}
