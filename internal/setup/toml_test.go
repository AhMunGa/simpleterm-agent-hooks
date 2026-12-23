package setup

import (
	"strings"
	"testing"
)

func TestToml(t *testing.T) {
	m := toml(`# comment
top = 1
"quoted key" = 'lit # eral'
[features]
daemon_auto_start = false # why
[marketplaces."simpleterm-agent-hooks"]
ref = "release"
source = { source = "github", repo = "a/b" }
[hooks.state."simpleterm@simpleterm-agent-hooks:x"]
trusted_hash = "sha256:1\"2"
long = """
[not.a.table]
a = 1
"""
list = ["a", # one
  "b]"]
broken = "no end
[[arr]]
x = true
`)
	for k, want := range map[string]string{
		"top": "1", "quoted key": "'lit # eral'", "features.daemon_auto_start": "false", "marketplaces.simpleterm-agent-hooks.ref": `"release"`,
		"marketplaces.simpleterm-agent-hooks.source.repo": `"a/b"`, "arr.x": "true", "not.a.table.a": "",
	} {
		if got := m[strings.ReplaceAll(k, ".", "\x00")]; got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	state := "hooks\x00state\x00simpleterm@simpleterm-agent-hooks:x\x00"
	if v := tomlStr(m[state+"trusted_hash"]); v != `sha256:1"2` {
		t.Errorf("hash %q", v)
	}
	if l := tomlList(m[state+"list"]); len(l) != 2 || l[1] != "b]" {
		t.Errorf("list %q", l)
	}
}

// FuzzToml: no config file makes the reader hang or panic.
func FuzzToml(f *testing.F) {
	for _, s := range []string{"a={b={c=1}}", "a=[", "[", "[[", `a="""`, "a.b.'c'=1", "=", "a={", `"`, "a=1,"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) {
		for _, v := range toml(s) {
			_, _ = tomlStr(v), tomlList(v)
		}
	})
}
