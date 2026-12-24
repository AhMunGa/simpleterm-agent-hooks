package hook

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// simpleterm ask (AhMunGa/simple-term#934): a script asks the user's devices, as an agent asks
// for an approval. The request is the agents' own (if/event-v2-request, app "script"): a yes
// or no is a permission whose window is "other" (approve and deny), choices are one question
// with 2 or 3 options. It goes to the tunnels first, then to the relay links their answers
// leave (if/ssh-tunnel-http#routing) without waiting for a relay's answer, and waits on each
// link that took it (if/ssh-tunnel-wait#link-wait); on a terminal the user can answer there too. The first
// answer counts, and every link that took the request hears how it ended (resolved): applied
// to the device whose answer counted, other to the rest, terminal for an answer typed here,
// gone when the program stopped (a signal, the time ran out, its shell ended). Never window:
// that ends no card on a device (if/relay-wait-ends#window).

// Exit codes of simpleterm ask. They were fixed with the command's name (0.12.0).
const (
	AskYes         = 0
	AskNo          = 1
	AskMisuse      = 2
	AskTimeout     = 3
	AskUnreachable = 4
	AskStopped     = 130
)

const (
	askQuestionMax = 500 // characters
	askTitleMax    = 64
	askChoiceMax   = 64
	askTimeoutDef  = 120
	askTimeoutMax  = 3600 // a relay keeps a request an hour (if/relay-http#limits)
)

// AskUsage is the short help of simpleterm ask.
const AskUsage = "usage: simpleterm ask \"<question>\" [--title <title>] [--choices <a,b[,c]> | --option <a> --option <b> ...]\n" +
	"                      [--timeout <seconds>] [--require-remote] [--json]\n"

// AskHelp is its long help.
const AskHelp = AskUsage + `
Asks your SimpleTerm devices (and this terminal) and waits for the first answer.

  --title <title>      the card's title (default: the name of the script that asks)
  --choices <a,b[,c]>  2 or 3 choices instead of yes or no; the chosen one is printed
  --option <choice>    one choice, given 2 or 3 times, for choices with commas in
                       them (not with --choices)
  --timeout <seconds>  how long to wait, 1 to 3600 (default 120)
  --require-remote     only a device may answer: no question on this terminal
  --json               print {"decision","choice","source"} for an answer

exit 0 approved or chosen, 1 denied, 2 wrong use, 3 no answer in time,
     4 nobody can answer (no device and no terminal), 130 interrupted
`

// AskOpts is what simpleterm ask was given.
type AskOpts struct {
	Question, Title string
	Timeout         int
	Choices         []string
	RequireRemote   bool
	JSON            bool
	Help            bool
}

// ParseAsk reads simpleterm ask's arguments: one question and the options, in any order; --
// ends the options.
func ParseAsk(a []string) (o AskOpts, err error) {
	o.Timeout = askTimeoutDef
	var pos, options []string
	seen := map[string]bool{}
	title, choices, titled := "", "", false
	for k := 0; k < len(a); k++ {
		s := a[k]
		if s == "--" {
			pos = append(pos, a[k+1:]...)
			break
		}
		if !strings.HasPrefix(s, "-") || s == "-" {
			pos = append(pos, s)
			continue
		}
		if s == "-h" || s == "--help" {
			o.Help = true
			return o, nil
		}
		n, v, has := strings.Cut(strings.TrimPrefix(s, "--"), "=")
		if !strings.HasPrefix(s, "--") || n == "" {
			return o, errors.New("unknown option " + s + " (a question that starts with - goes after --)")
		}
		switch n {
		case "require-remote", "json":
			if has {
				return o, errors.New("--" + n + " takes no value")
			}
		case "title", "timeout", "choices", "option":
			if !has {
				if k+1 >= len(a) {
					return o, errors.New("--" + n + " needs a value")
				}
				k++
				v = a[k]
			}
		default:
			return o, errors.New("unknown option --" + n)
		}
		// --option is the one option given again: once per choice.
		if seen[n] && n != "option" {
			return o, errors.New("--" + n + " is given twice")
		}
		seen[n] = true
		switch n {
		case "require-remote":
			o.RequireRemote = true
		case "json":
			o.JSON = true
		case "title":
			title, titled = v, true
		case "choices":
			choices = v
		case "option":
			options = append(options, v)
		case "timeout":
			t, ok := sys.Uint(v)
			if !ok || t < 1 || t > askTimeoutMax {
				return o, errors.New("--timeout is 1 to " + strconv.Itoa(askTimeoutMax) + " seconds")
			}
			o.Timeout = int(t)
		}
	}
	switch {
	case len(pos) == 0:
		return o, errors.New("no question")
	case len(pos) > 1:
		return o, errors.New("one question only (quote it)")
	}
	if o.Question = askLine(pos[0]); o.Question == "" {
		return o, errors.New("the question is empty")
	} else if utf8.RuneCountInString(o.Question) > askQuestionMax {
		return o, errors.New("the question is longer than " + strconv.Itoa(askQuestionMax) + " characters")
	}
	if titled {
		// An empty title (an unset variable) is no title.
		if o.Title = askLine(title); utf8.RuneCountInString(o.Title) > askTitleMax {
			return o, errors.New("the title is longer than " + strconv.Itoa(askTitleMax) + " characters")
		}
	}
	list, from := options, "--option is given 2 or 3 times, once per choice"
	switch {
	case seen["choices"] && seen["option"]:
		return o, errors.New("--choices and --option do not go together: give the choices one way")
	case seen["choices"]:
		list, from = strings.Split(choices, ","), "--choices takes 2 or 3 choices, separated by commas"
	}
	if seen["choices"] || seen["option"] {
		for _, c := range list {
			c = askLine(c)
			switch {
			case c == "":
				return o, errors.New("a choice is empty")
			case utf8.RuneCountInString(c) > askChoiceMax:
				return o, errors.New("a choice is longer than " + strconv.Itoa(askChoiceMax) + " characters")
			}
			for _, d := range o.Choices {
				if strings.EqualFold(c, d) {
					return o, errors.New("the choice " + strconv.Quote(c) + " is given twice")
				}
			}
			o.Choices = append(o.Choices, c)
		}
		if len(o.Choices) < 2 || len(o.Choices) > 3 {
			return o, errors.New(from)
		}
	}
	return o, nil
}

// askLine is text as one line: runs of white space become one space, control and
// bidirectional formatting characters and bytes that are not UTF-8 go, and so do the spaces
// around it.
func askLine(s string) string {
	var b strings.Builder
	sp := false
	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case unicode.IsSpace(r):
			sp = b.Len() > 0
			continue
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == 0xFEFF:
			continue
		}
		if sp {
			b.WriteByte(' ')
			sp = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// askScript is the file name of the script that runs simpleterm ask, for a card without a
// title: the first argument of the shell that started the program, when it names a file (a
// path or a name with an extension). "" for an interactive shell and a command line.
func askScript() string {
	pp := os.Getppid()
	t := procs()
	p, ok := t.Get(pp)
	if !ok {
		return ""
	}
	if !tabid.IsShell(p.Comm) {
		return ""
	}
	args, cmd := strings.Fields(t.Args(pp)), strings.EqualFold(sys.Base(p.Comm), "cmd")
	for k := 1; k < len(args); k++ {
		w := args[k]
		switch strings.ToLower(w) {
		case "-c", "-command", "-encodedcommand", "-ec", "/c", "/k":
			return ""
		}
		// (cmd's switches begin with a slash.)
		if strings.HasPrefix(w, "-") || (cmd && strings.HasPrefix(w, "/")) || !strings.ContainsAny(w, "/\\.") {
			continue
		}
		n := askLine(filepath.Base(strings.ReplaceAll(w, "\\", "/")))
		if n == "" || n == "." || utf8.RuneCountInString(n) > askTitleMax {
			return ""
		}
		return n
	}
	return ""
}

// askAnswer is an answer: yes, or the index of the choice (-1: none).
type askAnswer struct {
	yes  bool
	pick int
}

// askTyped reads a line typed at the terminal: y, yes, n, no or nothing (no) for a yes or no;
// a choice's number or its name (in any case) for choices. ok is false for anything else.
func askTyped(line string, choices []string) (a askAnswer, ok bool) {
	s := strings.TrimSpace(line)
	if len(choices) == 0 {
		switch strings.ToLower(s) {
		case "y", "yes":
			return askAnswer{yes: true, pick: -1}, true
		case "", "n", "no":
			return askAnswer{pick: -1}, true
		}
		return askAnswer{}, false
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(choices) {
		return askAnswer{yes: true, pick: n - 1}, true
	}
	for k, c := range choices {
		if s != "" && strings.EqualFold(s, c) {
			return askAnswer{yes: true, pick: k}, true
		}
	}
	return askAnswer{}, false
}

// askDecided is the answer of a decision that applies (request.judge): allow and deny, or the
// one choice of an answer (facts: the request's; c.answers: the agent form judge made of it,
// [["<label>"]]). ok is false for an answer that is not exactly one of the n choices.
func askDecided(c choice, facts []jsonx.Line, n int) (a askAnswer, ok bool) {
	switch {
	case c.act == "allow" && n == 0:
		return askAnswer{yes: true, pick: -1}, true
	case c.act == "deny" || c.act == "deny_reason":
		return askAnswer{pick: -1}, true
	case c.act == "answer" && n > 0:
		m := jsonx.Map(facts)
		for k := 0; k < n; k++ {
			if l, has := m["questions.0.options."+strconv.Itoa(k)+".label"]; has && c.answers == "[[\""+l.V+"\"]]" {
				return askAnswer{yes: true, pick: k}, true
			}
		}
	}
	return askAnswer{}, false
}

// askResult is the --json answer.
type askResult struct {
	Decision string  `json:"decision"`
	Choice   *string `json:"choice"`
	Source   string  `json:"source"`
}

// askOut prints an answer (the choice, or with --json the result) and gives its exit code.
func askOut(a askAnswer, o AskOpts, source string, out io.Writer) int {
	code, choice := AskNo, (*string)(nil)
	if a.yes {
		code = AskYes
	}
	if a.yes && a.pick >= 0 && a.pick < len(o.Choices) {
		choice = &o.Choices[a.pick]
	}
	if o.JSON {
		d := "deny"
		if a.yes {
			d = "allow"
		}
		b, _ := json.Marshal(askResult{Decision: d, Choice: choice, Source: source})
		_, _ = out.Write(append(b, '\n'))
	} else if choice != nil {
		_, _ = io.WriteString(out, *choice+"\n")
	}
	return code
}

// asker is one simpleterm ask.
type asker struct {
	h        *Hook
	o        AskOpts
	r        *request
	title    string
	tty      bool // the terminal may answer: standard input and error are one
	say      bool // standard error is a terminal: what happens is told there
	open     bool // a prompt waits on its line
	devices  bool // the prompt said devices were asked too
	guard    *os.File
	guarded  bool // the guard was started, or tried
	deadline time.Time
	signaled atomic.Bool
}

// Ask is simpleterm ask: it asks, waits for the first answer and gives the exit code.
func Ask(o AskOpts) int {
	h := New("ask", "")
	if h == nil {
		_, _ = os.Stderr.WriteString("simpleterm ask: no home folder; nobody can answer\n")
		return AskUnreachable
	}
	// The terminal is asked only when the question shows there: standard input and error are
	// the terminal.
	a := &asker{h: h, o: o, say: sys.IsTerminal(os.Stderr)}
	a.tty = !o.RequireRemote && a.say && sys.IsTerminal(os.Stdin)
	if a.say {
		// In the background a read fails at once and a write goes through, instead of stopping
		// the script.
		sys.NoTTYStops()
	}
	ctx, cancel := context.WithCancel(context.Background())
	// A signal ends the wait. Kept until the ends are sent: a second Ctrl+C does not cut that.
	stop := sys.OnStop(func() {
		a.signaled.Store(true)
		cancel()
	})
	code := a.run(ctx, cancel)
	cancel()
	// The ends go first, then the guard is told: a program killed between the two leaves
	// both, and a second end changes nothing (if/relay-resolved#relay step 5).
	h.carryOn()
	h.flush()
	if a.guard != nil {
		_, _ = a.guard.WriteString("end\n")
		_ = a.guard.Close()
	}
	stop()
	h.trimLog()
	return code
}

func (a *asker) tell(s string) {
	if a.say {
		_, _ = os.Stderr.WriteString(s)
	}
}

func (a *asker) fail(s string) { _, _ = os.Stderr.WriteString("simpleterm ask: " + s + "\n") }

// prep makes the request: its facts (what the spec reads, and judge with it), msg and the v2
// fields, with the place fields of where it ran (if/event-v2#script): the app opens it on that
// tab or pane and, its app being script, takes nothing of it for the agent there.
func (a *asker) prep() string {
	h, o := a.h, a.o
	a.title = o.Title
	if a.title == "" {
		a.title = askScript()
	}
	h.setWorkDir()
	q, t := jsonx.TextAll(o.Question), jsonx.TextAll(a.title)
	f := []jsonx.Line{{P: "question", T: 's', V: q}}
	if t != "" {
		f = append(f, jsonx.Line{P: "title", T: 's', V: t})
	}
	ev := "permission"
	if len(o.Choices) > 0 {
		ev = "question"
		f = append(f, jsonx.Line{P: "questions.0.question", T: 's', V: q})
		if t != "" {
			f = append(f, jsonx.Line{P: "questions.0.header", T: 's', V: t})
		}
		for k, c := range o.Choices {
			f = append(f, jsonx.Line{P: "questions.0.options." + strconv.Itoa(k) + ".label", T: 's', V: jsonx.TextAll(c)})
		}
	}
	h.Facts = f
	// The notification's text: the app titles it with the host only.
	msg := o.Question
	if a.title != "" {
		msg = a.title + ": " + msg
	}
	h.MsgF = jsonx.Text(msg, 200, 800)
	h.ask("script_ask")
	return ev
}

func (a *asker) run(ctx context.Context, cancel func()) int {
	h, o := a.h, a.o
	ev := a.prep()
	h.refreshLinks()
	var ls []*reqLink
	for _, f := range h.Links {
		if l := h.loadLink(f); l != nil {
			ls = append(ls, &reqLink{l: l})
		}
	}
	if len(ls) == 0 && !a.tty {
		a.fail("no linked device (~/.simpleterm/links) and no terminal to ask on; nobody can answer")
		return AskUnreachable
	}
	head := o.Question
	if a.title != "" {
		head = "[" + a.title + "] " + head
	}
	a.tell(head + "\n")
	deadline := h.T0.Add(time.Duration(o.Timeout) * time.Second)
	r := &request{h: h, ev: ev, mode: "shared", id: h.Spec.S("req.id"), win: h.Spec.S("req.win"), deadline: deadline,
		ctx: ctx, got: make(chan gotVerdict, 4*links.Max), w: untold{}, parent: os.Getppid(), links: ls}
	a.r = r
	r.ready()
	// Its shell ends: on Windows nothing else tells (a process keeps its parent's id there).
	if r.parent > 1 {
		r.shells = []int{r.parent}
	}
	// A device that connects while the question waits gets it too (relink.go): with no link
	// yet, where the terminal is asked and SimpleTerm was set up here.
	if len(ls) > 0 || (a.tty && sys.IsDir(h.linkDir())) {
		if err := sys.MkPrivate(h.StDir, h.runDir()); err != nil {
			a.fail("cannot write " + h.runDir())
		}
		h.RidUsed = true
		a.deadline = deadline
		if len(ls) > 0 {
			a.startGuard()
		}
		go r.watch(cancel)
		r.added = a.guardAdd
		r.relink(true)
		// The tunnels answer at once; the relays' answers come into the wait (askRelays), so
		// the question is on the terminal and the tunnels are waited on meanwhile.
		r.pass(true, "")
		r.askRelays(r.route(), "")
		for _, k := range r.links {
			r.poll(k)
		}
	}
	waiting := func() int { return r.answerable(false) }
	h.log(ev, "links="+itoa(int64(len(ls))), "waiting="+itoa(int64(waiting())), "tty="+strconv.FormatBool(a.tty))
	if ctx.Err() != nil {
		return a.stopped()
	}
	if waiting() == 0 && !a.tty {
		h.log("unreachable")
		r.finish("gone", nil, "")
		a.fail("no device took the question and there is no terminal to ask on; nobody can answer")
		return AskUnreachable
	}
	var lines chan string
	if a.tty {
		lines = a.read()
		a.devices = waiting() > 0
		a.prompt(a.devices, len(ls) > 0, false)
	} else {
		a.tell("  Sent to your SimpleTerm devices; waiting up to " + strconv.Itoa(o.Timeout) + " s. Ctrl+C cancels.\n")
	}
	limit := time.NewTimer(time.Until(deadline))
	defer limit.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	// used is the answer of a verdict that the program takes, and ends the request with it.
	used := func(g gotVerdict) (code int, ok bool) {
		c, res := r.judge(g.k, g.v)
		if res == "apply" {
			if ans, ok := askDecided(c, h.Facts, len(o.Choices)); ok {
				r.usedID = g.id
				cancel()
				h.log("applied", c.act, "link="+g.k.l.Short())
				r.finish("applied", g.k, c.act)
				a.told(ans)
				return askOut(ans, o, "remote", os.Stdout), true
			}
			res = "bad"
		}
		switch {
		case ctx.Err() != nil || !time.Now().Before(deadline):
		// window: an allow of a question without its choice (an alert's quick action).
		case res == "bad" || res == "window":
			a.reject(g, "bad")
		case res == "changed":
			a.reject(g, "changed")
		}
		return 0, false
	}
	timeout := func() int {
		// What was answered until now still counts.
		code, ok := 0, false
		if r.lastCall(func(g gotVerdict) bool { code, ok = used(g); return ok }); ok {
			return code
		}
		cancel()
		h.log("timeout")
		r.finish("gone", nil, "")
		a.end()
		a.fail("no answer within " + strconv.Itoa(o.Timeout) + " s")
		return AskTimeout
	}
	for {
		for g, ok := r.verdict(); ok; g, ok = r.verdict() {
			if code, ok := used(g); ok {
				return code
			}
		}
		r.askAgain()
		select {
		case g := <-r.got:
			g.k.waiting = false
			r.heard(g)
			r.queue = append(r.queue, g)
			continue
		case b := <-r.rung:
			r.hear(b)
			continue
		case l, ok := <-lines:
			if !ok {
				// The terminal ended (Ctrl+D, a read that failed): only the devices are left.
				lines = nil
				h.log("terminal-ended")
				a.end()
				break
			}
			a.open = false
			ans, valid := askTyped(l, o.Choices)
			if !valid {
				a.prompt(waiting() > 0, len(ls) > 0, true)
				break
			}
			cancel()
			h.log("answered-at-terminal")
			r.finish("terminal", nil, "")
			return askOut(ans, o, "tty", os.Stdout)
		case l := <-r.foundLinks():
			r.replay(l)
		case d := <-r.replays:
			r.replayDone(d)
		case <-ctx.Done():
			return a.stopped()
		case <-limit.C:
			return timeout()
		case <-tick.C:
		}
		// The device's connection ended: it may be back within moments, and gets the
		// question at once then.
		if waiting() == 0 && lines == nil && r.reconnecting() && time.Now().Before(deadline) {
			continue
		}
		// No device waits any more (the relays answer after the prompt shows): the terminal
		// says so, and asks alone.
		if lines != nil && a.devices && waiting() == 0 && !r.reconnecting() {
			a.devices = false
			a.end()
			a.tell("  No SimpleTerm device can answer now.\n  Answer " + a.keys() + ": ")
			a.open = true
		}
		if waiting() == 0 && lines == nil {
			// A poll ends at the deadline itself: then the time ran out.
			if !time.Now().Before(deadline) {
				return timeout()
			}
			cancel()
			h.log("unreachable")
			r.finish("gone", nil, "")
			a.end()
			if !a.waited() {
				// The relays' answers came in: none took it.
				a.fail("no device took the question and there is no terminal to ask on; nobody can answer")
				return AskUnreachable
			}
			a.fail("no device waits for an answer any more and there is no terminal to ask on; nobody can answer")
			return AskUnreachable
		}
	}
}

// waited tells whether a device took the question to answer it (sent) at some point.
func (a *asker) waited() bool {
	for _, k := range a.r.links {
		if k.took && k.ans.ok() && k.ans.push == "sent" {
			return true
		}
	}
	return false
}

// stopped ends the request after a signal, or when the shell that ran the program ended.
func (a *asker) stopped() int {
	if a.signaled.Load() {
		a.h.log("signal")
	} else {
		a.h.log("parent-gone")
	}
	a.r.finish("gone", nil, "")
	a.end()
	a.fail("cancelled")
	return AskStopped
}

// reject drops a decision (if/event-decision#link-result). A tunnel that hears the request
// again gets it with the time it is now: it takes none more than 5 minutes off.
func (a *asker) reject(g gotVerdict, why string) {
	h := a.h
	h.Now = time.Now().Unix()
	h.TS = h.Now
	h.respec()
	a.r.reject(g, why)
}

// told says on the terminal what a device answered.
func (a *asker) told(ans askAnswer) {
	a.end()
	switch {
	case ans.pick >= 0:
		a.tell("  Chose " + strconv.Quote(a.o.Choices[ans.pick]) + " on a device.\n")
	case ans.yes:
		a.tell("  Approved on a device.\n")
	default:
		a.tell("  Denied on a device.\n")
	}
}

// end ends the line of a prompt that is still open.
func (a *asker) end() {
	if a.open {
		a.open = false
		a.tell("\n")
	}
}

// keys are the answers the terminal takes.
func (a *asker) keys() string {
	if len(a.o.Choices) > 0 {
		return "[1-" + strconv.Itoa(len(a.o.Choices)) + "]"
	}
	return "[y/N]"
}

// prompt asks on the terminal: the choices first, then where else it was asked.
func (a *asker) prompt(devices, linked, again bool) {
	o := a.o
	keys := a.keys()
	a.open = true
	if again {
		a.tell("  Please answer " + keys + ": ")
		return
	}
	for k, c := range o.Choices {
		a.tell("  " + strconv.Itoa(k+1) + ") " + c + "\n")
	}
	switch {
	case devices:
		a.tell("  Sent to your SimpleTerm devices; the first answer counts. Ctrl+C cancels.\n  Answer here " + keys + ": ")
	case linked:
		a.tell("  No SimpleTerm device can answer now.\n  Answer " + keys + ": ")
	default:
		a.tell("  Answer " + keys + ": ")
	}
}

// read hands on the lines typed at the terminal; the channel closes at its end.
func (a *asker) read() chan string {
	ch := make(chan string, 4)
	go func() {
		defer close(ch)
		in := bufio.NewReaderSize(os.Stdin, 4096)
		for {
			l, err := in.ReadString('\n')
			if l != "" || err == nil {
				ch <- l
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// startGuard starts the background child that ends the request on the devices when this
// program is ended without a chance to (SIGKILL, taskkill /F, a crash): it reads a pipe the
// system closes with this program. Started before the request goes out, its ends go to every
// tunnel and name the request's first rid, which they all got (a tunnel that heard the request
// again under another rid finds it by the first one too, if/ssh-tunnel-wait#resolved). A tunnel
// that opens later (relink.go) gets it too, and is named to the guard on the pipe before it goes
// (guardAdd). The relays it went to are written down (bells.go).
func (a *asker) startGuard() {
	h, r := a.h, a.r
	a.guarded = true
	var to []Addressed
	for _, k := range r.links {
		if k.l.Tunnel {
			to = append(to, Addressed{k.l.File, h.resultEvent("req", r.id, h.Rid, "gone", "")})
		}
	}
	deadline := a.deadline
	rd, wr, err := os.Pipe()
	if err != nil {
		return
	}
	defer rd.Close()
	c := *h
	c.jobs = nil
	path := h.run("job." + strconv.Itoa(os.Getpid()) + "." + wire.RandHex(4))
	if writeJobs(path, []Job{{Kind: "askguard", H: &c, To: to, A: []string{r.id}, N: deadline.Unix() + 60}}) != nil {
		_ = sys.Remove(path)
		_ = wr.Close()
		return
	}
	if spawnFed(h.runDir(), rd, "__bg", path) != nil {
		h.log("job start-failed")
		_ = sys.Remove(path)
		_ = wr.Close()
		return
	}
	a.guard = wr
}

// guardAdd names a link the request goes to now to the guard, or starts the guard with it
// when there was none to start with (no poll runs yet: the copy of the run is whole).
func (a *asker) guardAdd(k *reqLink) {
	if a.guard == nil {
		if !a.guarded {
			a.startGuard()
		}
		return
	}
	if k.l.Tunnel {
		_, _ = a.guard.WriteString("add " + k.l.File + "\n")
	}
}

// askGuard is that child: "end" from the program, or the pipe's end without it. Before that
// the program may name links the request went to later ("add <link file>").
func (h *Hook) askGuard(j *Job) {
	got := make(chan bool, 1)
	to := j.To
	go func() {
		rd := bufio.NewReader(io.LimitReader(os.Stdin, 1<<20))
		for {
			s, err := rd.ReadString('\n')
			s = strings.TrimSuffix(s, "\n")
			if strings.HasPrefix(s, "end") {
				got <- true
				return
			}
			if f, ok := strings.CutPrefix(s, "add "); ok && h.guardFile(f) && len(j.A) > 0 {
				to = append(to, Addressed{f, h.resultEvent("req", j.A[0], h.Rid, "gone", "")})
			}
			if err != nil {
				got <- false
				return
			}
		}
	}()
	select {
	case end := <-got:
		if end {
			return
		}
	case <-time.After(max(time.Until(time.Unix(j.N, 0)), time.Second)):
		return
	}
	h.log("gone: the program ended without a word")
	now := itoa(time.Now().Unix())
	for _, a := range to {
		a.Ev.TS = now
	}
	h.sendResults(to)
	// (It may have written down how it ended, and said nothing.)
	h.relayOver(h.Rid, "gone")
	h.carry()
}

// guardFile tells whether a file the program named is a link file of this home.
func (h *Hook) guardFile(f string) bool {
	id, ok := strings.CutSuffix(filepath.Base(f), ".conf")
	return ok && wire.IsHex(id, 32) && filepath.Dir(f) == h.linkDir()
}
