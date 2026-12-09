// Package text reads what an agent wrote: whether a shell command is a service, and
// whether a message asks the user something. Readings of text, not protocols.
package text

import (
	"regexp"
	"strings"
	"sync"
)

// Service tells whether a shell command (the content of a JSON string) is a service: a
// dev server, a watcher, a follower. It never ends and never wakes the agent. A wrong
// "service" ends the turn early and sends a second done later; a missed one only delays
// the done: so when in doubt it is not one, and only what is known is matched, at the
// command position:
//   - comments and heredoc bodies are dropped and the text of quotes emptied (a word is
//     left), then the command is cut into list elements; only the last one counts, and of
//     its pipeline any command may be the service;
//   - in each command leading VAR=val words, shell keywords and a few launchers are
//     skipped, and the command word with its subcommand is looked up. Between the two only
//     known options are allowed. Words after a lone -- belong to another command.
func Service(esc string) bool {
	if len(esc) > 65536 {
		return false
	}
	el := strings.Split(clean(shellText(esc)), ";")
	last := ""
	for k := len(el) - 1; k >= 0; k-- {
		if t := strings.NewReplacer(" ", "", "\t", "").Replace(el[k]); t != "" && t != "}" {
			last = el[k]
			break
		}
	}
	parts := strings.Split(last, "|")
	if len(parts) > 1 && endsEarly(parts[len(parts)-1]) {
		return false
	}
	for _, p := range parts {
		if segment(p) {
			return true
		}
	}
	return false
}

// shellText is the command itself. A long escape in the ASCII range is that character (Go
// writes & so), any other a space.
func shellText(s string) string {
	var b strings.Builder
	for {
		p := strings.IndexByte(s, '\\')
		if p < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:p])
		if p+1 >= len(s) {
			return b.String()
		}
		c := s[p+1]
		s = s[p+2:]
		switch c {
		case 'n':
			b.WriteByte('\n')
		case 'r', 't':
			b.WriteByte(' ')
		case 'u':
			if v := hex4(s); v >= 0x20 && v < 0x80 {
				b.WriteByte(byte(v))
			} else {
				b.WriteByte(' ')
			}
			s = s[min(4, len(s)):]
		default:
			b.WriteByte(c)
		}
	}
}

func hex4(s string) int {
	if len(s) < 4 {
		return -1
	}
	v := 0
	for i := 0; i < 4; i++ {
		d := strings.IndexByte("0123456789abcdef", s[i]|0x20)
		if d < 0 || (s[i] < 'A' && s[i] > '9') || s[i] < '0' {
			return -1
		}
		v = v<<4 | d
	}
	return v
}

func isVarStart(c byte) bool { return c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z') }

// heredoc reads the operator << at i: its delimiter ("" when it is none) and the index of
// its last character. The delimiter starts with a letter or _ unless it is quoted, so
// $((1<<3)) is none.
func heredoc(s string, i int) (string, int) {
	at := func(k int) byte {
		if k < len(s) {
			return s[k]
		}
		return 0
	}
	e := i + 2
	if at(e) == '-' {
		e++
	}
	for at(e) == ' ' || at(e) == '\t' {
		e++
	}
	q := at(e)
	if q == '\'' || q == '"' || q == '\\' {
		e++
	} else {
		q = 0
	}
	if q != '\'' && q != '"' && !isVarStart(at(e)) {
		return "", 0
	}
	d := e
	for d < len(s) && strings.IndexByte(" \t\n;&|()<>'\"", s[d]) < 0 {
		d++
	}
	if d <= e {
		return "", 0
	}
	if q == '\'' || q == '"' {
		return s[e:d], d
	}
	return s[e:d], d - 1
}

// skipBody: from the line break at j to the line break that ends the heredoc's body.
func skipBody(s string, j int, delim string) int {
	for j < len(s)-1 {
		l := s[j+1:]
		if k := strings.IndexByte(l, '\n'); k < 0 {
			j = len(s) - 1
		} else {
			l = l[:k]
			j += k + 1
		}
		if strings.TrimLeft(l, " \t") == delim {
			break
		}
	}
	return j
}

var (
	reDup = regexp.MustCompile("[0-9]*[<>]&[0-9-]*")
	reOut = regexp.MustCompile("&>>?")
)

func clean(s string) string {
	var b strings.Builder
	at := func(k int) byte {
		if k < len(s) {
			return s[k]
		}
		return 0
	}
	q, hd := byte(0), ""
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch q {
		case 0:
			switch {
			case c == '#' && (i == 0 || strings.IndexByte(" \t\n;&|()", s[i-1]) >= 0):
				for i+1 < len(s) && s[i+1] != '\n' {
					i++
				}
			case c == '\n':
				b.WriteByte('\n')
				if hd != "" {
					i = skipBody(s, i, hd)
					hd = ""
				}
			case c == '\\':
				if at(i+1) == '\n' {
					b.WriteByte(' ')
				} else {
					b.WriteByte('_')
				}
				i++
			case c == '\'' || c == '"':
				q = c
				b.WriteByte('_')
			case c == '$' && at(i+1) == '\'':
				q = 'a'
				b.WriteByte('_')
				i++
			case c == '<' && at(i+1) == '<' && at(i+2) == '<':
				b.WriteString("<<<")
				i += 2
			case c == '<' && at(i+1) == '<':
				if d, e := heredoc(s, i); d != "" {
					hd, i = d, e
					b.WriteByte(' ')
				} else {
					b.WriteByte(c)
				}
			default:
				b.WriteByte(c)
			}
		case '\'':
			if c == '\'' {
				q = 0
			}
		case 'a':
			if c == '\\' {
				i++
			} else if c == '\'' {
				q = 0
			}
		default:
			switch {
			case c == '\\':
				i++
			case c == '"':
				q = 0
			case c == '<' && at(i+1) == '<' && at(i+2) != '<':
				// A heredoc inside a $(...) in double quotes: its body is not part of the
				// command either.
				if d, e := heredoc(s, i); d != "" {
					j := e + 1
					for at(j) == ' ' || at(j) == '\t' {
						j++
					}
					if at(j) == '\n' {
						i = skipBody(s, j, d)
					}
				}
			}
		}
	}
	o := strings.ReplaceAll(b.String(), "|&", "|")
	o = reOut.ReplaceAllString(reDup.ReplaceAllString(o, " "), " > ")
	return strings.NewReplacer("||", ";", "&&", ";", "&", ";", "\n", ";").Replace(o)
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func base(w string) string { return lower(w[strings.LastIndexByte(w, '/')+1:]) }

func words(seg string) []string {
	return strings.FieldsFunc(seg, func(r rune) bool { return strings.ContainsRune(" \t\n()", r) })
}

func assigns(w string) bool {
	k := strings.IndexByte(w, '=')
	if k < 1 || !isVarStart(w[0]) {
		return false
	}
	for i := 1; i < k; i++ {
		if !isVarStart(w[i]) && (w[i] < '0' || w[i] > '9') {
			return false
		}
	}
	return true
}

// endsEarly: a last pipeline command that ends early (head, grep -q) can end the pipeline
// too, as the earlier command dies of SIGPIPE when it writes again. A guess.
func endsEarly(seg string) bool {
	w := words(seg)
	for len(w) > 0 && assigns(w[0]) {
		w = w[1:]
	}
	if len(w) == 0 {
		return false
	}
	switch base(w[0]) {
	case "head":
		return true
	case "grep", "egrep", "fgrep":
		return (&cmd{w}).any(1, "^(-[a-zA-Z]*[qlm][a-zA-Z0-9]*|--quiet|--silent|--max-count(=.*)?|--files-with-matches)$", true)
	}
	return false
}

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

var (
	takesValue = set("--filter -F -C --cwd --prefix --dir -p --project --workspace -w --app --namespace -n --context --kubeconfig " +
		"-f --file --env-file --project-name --profile --port --host --config -c --mode -m --base --logLevel -l --outDir")
	isFlag = set("-r --recursive -s --silent -q --quiet --if-present --workspaces -ws --include-workspace-root --stream --parallel " +
		"--no-bail --open --force --strictPort --debug --verbose -v --no-color --offline --prefer-offline --ignore-scripts -A")
	finite = set("setup migrate migration db seed build init prepare install reset clean test lint check generate gen codegen " +
		"deploy publish release typecheck format once")
	keywords = set("do then else elif if while until time nohup exec bunx ! { }")
)

var regexps sync.Map

func match(re, s string) bool {
	r, ok := regexps.Load(re)
	if !ok {
		r, _ = regexps.LoadOrStore(re, regexp.MustCompile(re))
	}
	return r.(*regexp.Regexp).MatchString(s)
}

// cmd is the words of one command.
type cmd struct{ w []string }

const unknown = 1 << 30

func (c *cmd) at(i int) string {
	if i < len(c.w) {
		return c.w[i]
	}
	return ""
}
func (c *cmd) opt(i int) bool { return strings.HasPrefix(c.at(i), "-") }

// next is the first word from j on that is not an option or an option's value: the end at
// a lone --, unknown when an option is not known. A value flag takes the next word only
// when that is no option.
func (c *cmd) next(j int) int {
	for c.opt(j) {
		switch w := c.w[j]; {
		case w == "--":
			return len(c.w)
		case strings.Contains(w, "=") || isFlag[w]:
			j++
		case takesValue[w]:
			j++
			if j < len(c.w) && !c.opt(j) {
				j++
			}
		default:
			return unknown
		}
	}
	return j
}

// any: does a word matching re come from j on (before a lone --, unless past)?
func (c *cmd) any(j int, re string, past bool) bool {
	for ; j < len(c.w); j++ {
		if c.w[j] == "--" && !past {
			return false
		}
		if match(re, c.w[j]) {
			return true
		}
	}
	return false
}
func (c *cmd) has(j int, re string) bool { return c.any(j, re, false) }

// lead looks at leading options only (tools that run a script: the script ends them); run
// may come between when allowed.
func (c *cmd) lead(j int, re string, run bool) bool {
	for j < len(c.w) {
		w := c.w[j]
		switch {
		case w == "--":
			return false
		case run && w == "run":
			j++
			continue
		case !c.opt(j):
			return false
		case match(re, w):
			return true
		}
		j++
		if !strings.Contains(w, "=") && takesValue[w] && j < len(c.w) && !c.opt(j) {
			j++
		}
	}
	return false
}

// script: a package script that serves. dev:setup is a job, not a server.
func script(t, names string) bool {
	t = lower(t)
	if !match("^("+names+")(:[a-z0-9_-]+)?$", t) {
		return false
	}
	_, suf, _ := strings.Cut(t, ":")
	for _, p := range strings.FieldsFunc(suf, func(r rune) bool { return strings.ContainsRune(":_-", r) }) {
		if finite[p] {
			return false
		}
	}
	return true
}

const (
	follow = "^(-[a-zA-Z]*f[a-zA-Z]*|--follow)$"
	watchW = "^(-w|--watch)$"
)

func segment(seg string) bool {
	c := &cmd{words(seg)}
	i := 0
skip:
	for i < len(c.w) {
		b, n := base(c.w[i]), c.at(i+1)
		switch {
		case assigns(c.w[i]) || keywords[b]:
			i++
		case b == "npx":
			for i++; c.opt(i); i++ {
				if !match("^(-y|--yes|--no-install|--no|-q|--quiet)$", c.w[i]) {
					return false
				}
			}
		case b == "env" || b == "sudo":
			if i++; c.opt(i) {
				return false
			}
		case (b == "pnpm" && (n == "exec" || n == "dlx")) || (b == "yarn" && n == "dlx") ||
			((b == "uv" || b == "poetry") && n == "run") || (b == "bundle" && n == "exec"):
			if i += 2; c.opt(i) {
				return false
			}
		default:
			break skip
		}
	}
	if i >= len(c.w) {
		return false
	}
	name, j := base(c.w[i]), i+1
	sub := func(re string) bool { return match("^("+re+")$", c.at(c.next(j))) }
	switch name {
	case "npm", "pnpm", "yarn", "bun":
		if name == "bun" && c.lead(j, "^--(watch|hot)$", true) {
			return true
		}
		j = c.next(j)
		if name == "yarn" && c.at(j) == "workspace" {
			j = c.next(j + 2)
		}
		if c.at(j) == "run" || c.at(j) == "run-script" {
			j = c.next(j + 1)
		}
		return script(c.at(j), "dev|start|serve|preview|watch")
	case "next":
		return sub("dev|start")
	case "vite":
		if c.has(j, "^(-v|-h|--version|--help)$") {
			return false
		}
		if j = c.next(j); j >= unknown {
			return false
		}
		return j >= len(c.w) || match("^(dev|serve|preview)$|^[0-9]*[<>]|[/.]", c.w[j])
	case "vitest":
		return c.has(j, "^(-w|--watch|--watch=true|--watch=1)$") || sub("dev|watch")
	case "watch":
		return !c.has(j, "^(-[a-zA-Z]*[ge][a-zA-Z]*|--chgexit|--errexit)$")
	case "gunicorn":
		return !c.has(j, "^--check-config$")
	case "nodemon", "uvicorn", "watchexec", "serve", "http-server", "live-server", "webpack-dev-server":
		return true
	case "parcel":
		j = c.next(j)
		return j < len(c.w) && c.w[j] != "build"
	case "node":
		return c.lead(j, "^--watch(-path(=.*)?)?$", false)
	case "deno":
		return c.lead(j, "^--watch(=.*)?$", true)
	case "rails":
		return sub("s|server") && !c.has(j, "^(-d|--daemon)$")
	case "flask":
		return sub("run")
	case "docker", "docker-compose":
		j = c.next(j)
		if name == "docker" {
			if c.at(j) == "compose" {
				j = c.next(j + 1)
			} else if c.at(j) != "logs" {
				return false
			}
		}
		switch c.at(j) {
		case "up":
			return !c.has(j+1, "^(-[a-zA-Z]*d[a-zA-Z]*|--detach(=.*)?|--wait|--abort-on-container-exit|--abort-on-container-failure|--exit-code-from(=.*)?|--no-start|--dry-run)$")
		case "logs":
			return c.has(j+1, follow)
		}
		return false
	case "kubectl":
		j = c.next(j)
		switch c.at(j) {
		case "port-forward":
			return true
		case "logs":
			return !c.any(j+1, "^jobs?(\\.[a-z]+)*(/|$)|job-name=", true) && c.has(j+1, follow)
		case "get":
			return c.has(j+1, "^(-w|--watch|--watch-only)$")
		}
		return false
	case "tail":
		return c.has(j, "^(-[a-zA-Z]*[fF][a-zA-Z]*|--follow(=.*)?)$") && !c.has(j, "^--pid(=.*)?$")
	case "journalctl":
		return c.has(j, follow)
	case "turbo":
		if j = c.next(j); c.at(j) == "run" {
			j = c.next(j + 1)
		}
		return script(c.at(j), "dev|watch|serve|start")
	case "nx":
		if sub("serve|dev|start") {
			return true
		}
		j = c.next(j)
		return c.at(j) == "run" && match(":(serve|dev|start)(:|$)", c.at(c.next(j+1)))
	case "ng":
		return sub("serve|s")
	case "astro", "nuxt", "nuxi":
		return sub("dev|preview")
	case "expo", "browser-sync":
		return sub("start")
	case "storybook", "sb":
		return sub("dev|start")
	case "php":
		for ; j+1 < len(c.w); j++ {
			if c.w[j] == "artisan" {
				return c.w[j+1] == "serve"
			}
		}
		return false
	case "hugo":
		return sub("server|serve")
	case "jekyll":
		return sub("serve|s")
	case "cargo", "tsx":
		return sub("watch")
	case "tsc", "rollup", "swc", "mocha", "sass":
		return c.has(j, watchW)
	case "webpack":
		return sub("serve|server|s|watch|w") || c.has(j, watchW)
	case "tailwindcss":
		return c.has(j, "^(-w|--watch(=always)?)$")
	case "esbuild":
		return c.has(j, "^--watch(=forever)?$")
	case "jest":
		return c.has(j, "^--(watch|watchAll)$")
	}
	if match("^python[0-9.]*$", name) {
		for k := j; k < len(c.w); k++ {
			if c.w[k] == "-m" {
				return match("^(http[.]server|uvicorn|gunicorn|hypercorn)$", c.at(k+1)) ||
					(c.at(k+1) == "flask" && c.at(c.next(k+2)) == "run")
			}
			if !c.opt(k) {
				return strings.HasSuffix(c.w[k], "manage.py") && c.at(k+1) == "runserver"
			}
		}
		return false
	}
	return strings.HasSuffix(name, "manage.py") && sub("runserver")
}
