// Command simpleterm-hook does the work of the SimpleTerm agent hooks plugin on the
// server. It is no daemon: every call ends by itself. See README.md.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/admin"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ctl"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/hook"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/host"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/picture"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/setup"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/watch"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

const help = `usage: simpleterm-hook <command>

  notify [--strict] <title> [body | -]       tell your SimpleTerm devices (- : body from standard
                                             input; --strict: wait, exit 1 when no link took it)
  ask "<question>" [--title t] [--choices a,b[,c] | --option a --option b ...] [--timeout s]
      [--require-remote] [--json]
                                             ask them and wait for the answer (exit 0 yes,
                                             1 no, 3 no answer in time, 4 nobody can answer)
  usage read [--json] [--agent <name|all>]   the limits known on this host
  usage ask --agent <claude|codex|agy>       ask the agent for its limits now
  usage vendor --agent <claude|codex|grok|agy>
                                             ask the vendor with the login on this host
  ctl <command> --agent opencode --b64 <request>
                                             drive the agent's own control server for the app
                                             (simpleterm-hook ctl help)
  setup [--json] [--if-on | --agent <name>]  connect every coding agent of this host with SimpleTerm
                                             (again: mend it; --if-on: only where it is on;
                                             --agent: this one alone, as status --json names it)
  status [--json]                            how each agent is connected
  remove [--json] [--agent <name>]           take SimpleTerm out of every agent again, or out of one
  image preview [--max <px>] [<file>]        a smaller copy of an image file, for the app
                                             (no file: the requests on standard input)
  watch                                      tell the app that a git repository changed, until
                                             standard input ends (the folder comes on it)
  doctor [--json] [--send-test [--to <link>[,<link>]]]
                                             find out why no alert arrives; the test alert goes to
                                             every device, or to the links that begin so
  self-update [--check|--rollback|--install]
  version [--json]                           (--json: with the caps of the commands below)

  For the app, JSON on standard output (README.md, "Admin commands"):
  state [--json]                             what the app reads of this host
  link put|set|rm                            write, change or delete link files (JSON on standard input)
  conf set | alerts set                      change the app's files (JSON on standard input)
  hook <agent>[@<version>] [event]           run by the agents (event JSON on standard input; a program
                                             below <version> reads it and does nothing)
`

const notifyHelp = "usage: simpleterm notify [--strict] <title> [<body> | -] (simpleterm notify --help)\n       simpleterm ask \"<question>\" [options] (simpleterm ask --help)"

func fail(v ...any) int {
	_, _ = fmt.Fprintln(os.Stderr, append([]any{"simpleterm-hook:"}, v...)...)
	return 1
}

func misuse() int {
	_, _ = fmt.Fprint(os.Stderr, help)
	return 2
}

// options reads --flag and --name value; ok is false for anything that is not known.
func options(a []string, flags, values string) (f map[string]string, ok bool) {
	f = map[string]string{}
	for k := 0; k < len(a); k++ {
		n, v, has := strings.Cut(strings.TrimPrefix(a[k], "--"), "=")
		in := func(list string) bool { return strings.Contains(" "+list+" ", " "+n+" ") }
		switch {
		case !strings.HasPrefix(a[k], "--") || n == "":
			return nil, false
		case in(flags) && !has:
			f[n] = "1"
		case in(values) && has:
			f[n] = v
		case in(values) && k+1 < len(a):
			k++
			f[n] = a[k]
		default:
			return nil, false
		}
	}
	return f, true
}

func usageCmd(a []string) int {
	if len(a) == 0 {
		return misuse()
	}
	f, ok := options(a[1:], "json", "agent")
	if !ok {
		return misuse()
	}
	agents := map[string]string{"read": "all claude codex agy copilot grok", "ask": "claude codex agy", "vendor": "claude codex grok agy"}[a[0]]
	n := f["agent"]
	if n == "" && a[0] == "read" {
		n = "all"
	}
	if n == "" || !strings.Contains(" "+agents+" ", " "+n+" ") {
		return misuse()
	}
	switch a[0] {
	case "read":
		return hook.UsageRead(n, f["json"] != "")
	case "ask":
		return hook.UsageAsk(n, f["json"] != "")
	}
	return hook.UsageVendor(n, f["json"] != "")
}

// adminCmd runs an admin command for the app (README.md, "Admin commands"): one JSON answer on
// standard output, exit 1 when it was refused.
func adminCmd(a []string) int {
	sub := func(n int, names string) string {
		if len(a) == n+1 && strings.Contains(" "+names+" ", " "+a[n]+" ") {
			return a[n]
		}
		return ""
	}
	var r admin.Reply
	switch a[0] + " " + sub(1, "put set rm") {
	case "link put":
		r = admin.LinkPut(os.Stdin)
	case "link set":
		r = admin.LinkSet(os.Stdin)
	case "link rm":
		r = admin.LinkRm(os.Stdin)
	default:
		switch a[0] + " " + sub(1, "set") {
		case "conf set":
			r = admin.ConfSet(os.Stdin)
		case "alerts set":
			r = admin.AlertsSet(os.Stdin)
		default:
			return misuse()
		}
	}
	fmt.Println(r.JSON())
	if !r.OK() {
		return 1
	}
	return 0
}

// setupCmd is setup, status and remove: how the coding agents of this host are connected.
func setupCmd(a []string) int {
	flags, values := "json", "agent"
	switch a[0] {
	case "setup":
		flags += " if-on"
	case "status":
		values = ""
	}
	f, ok := options(a[1:], flags, values)
	one, isOne := f["agent"]
	if !ok || isOne && f["if-on"] != "" {
		return misuse()
	}
	var r setup.Report
	done := func() bool { return r.Done(a[0]) }
	switch {
	case isOne:
		r = setup.One(one, a[0] == "setup")
		done = func() bool { return r.DoneOne(one, a[0] == "setup") }
	default:
		r = setupAll(a[0], f["if-on"] != "")
	}
	if f["json"] != "" {
		fmt.Println(usage.JSON(r))
	} else {
		r.Print(os.Stdout, a[0])
	}
	if !done() {
		return 1
	}
	return 0
}

func setupAll(command string, ifOn bool) setup.Report {
	switch command {
	case "status":
		return setup.Status()
	case "remove":
		return setup.Remove()
	}
	// (Where nobody turned SimpleTerm on, --if-on leaves no file and no folder.)
	if on := setup.Switch(); !ifOn || on != nil && *on {
		if p := admin.Prepare(); !p.OK() {
			detail, _ := p.Body["detail"].(string)
			return setup.Refused(p.Err, detail)
		}
	}
	return setup.Run(ifOn)
}

// imageCmd is "image preview [--max <px>] [<file>]". With a file it writes that file's
// picture; without one it answers the requests on standard input, which is how the app asks:
// no path goes through a shell's arguments (README.md, "image preview").
func imageCmd(a []string) int {
	if len(a) == 0 || a[0] != "preview" {
		return misuse()
	}
	side, file := 0, ""
	for k := 1; k < len(a); k++ {
		v, isMax := strings.CutPrefix(a[k], "--max=")
		switch {
		case a[k] == "--max" && k+1 < len(a):
			k++
			v, isMax = a[k], true
		case a[k] == "--" && k+1 == len(a)-1 && file == "":
			k++
			file = a[k]
			continue
		case !isMax && !strings.HasPrefix(a[k], "-") && file == "":
			file = a[k]
			continue
		}
		n, err := strconv.Atoi(v)
		if !isMax || err != nil || n < picture.MinSide || n > picture.MaxSide {
			return misuse()
		}
		side = n
	}
	side = picture.Side(side, picture.DefaultMax)
	if file == "" {
		if err := picture.Serve(os.Stdin, os.Stdout, side); err != nil {
			return 1
		}
		return 0
	}
	p, err := picture.Make(file, side)
	if err != nil {
		return fail(file+":", err)
	}
	if _, err := os.Stdout.Write(p.Data); err != nil {
		return 1
	}
	return 0
}

func run(a []string) int {
	if len(a) == 0 {
		return misuse()
	}
	arg := func(k int) string {
		if k < len(a) {
			return a[k]
		}
		return ""
	}
	switch a[0] {
	case "notify":
		o, err := hook.ParseNotify(a[1:])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, notifyHelp)
			return hook.NotifyMisuse
		}
		if o.Help {
			fmt.Print(hook.NotifyHelp)
			return 0
		}
		return hook.Notify(o)
	case "usage":
		return usageCmd(a[1:])
	case "ctl":
		return ctl.Run(a[1:], os.Stdin, os.Stdout, os.Stderr)
	case "host":
		code := host.Run(a[1:], os.Stdout)
		if code == 2 {
			return misuse()
		}
		return code
	case "image":
		return imageCmd(a[1:])
	case "watch":
		if len(a) > 1 {
			return misuse()
		}
		if s, err := strconv.Atoi(sys.TestEnv("WATCH_LEASE")); err == nil {
			watch.Lease(time.Duration(s) * time.Second)
		}
		return watch.Run(os.Stdin, os.Stdout)
	case "state":
		if _, ok := options(a[1:], "json", ""); !ok {
			return misuse()
		}
		fmt.Println(usage.JSON(admin.HostState()))
	case "setup", "status", "remove":
		return setupCmd(a)
	case "link", "conf", "alerts":
		return adminCmd(a)
	case "doctor":
		f, ok := options(a[1:], "json send-test", "to")
		if !ok || f["to"] != "" && f["send-test"] == "" {
			return misuse()
		}
		to := strings.Split(f["to"], ",")
		if f["to"] != "" && slices.ContainsFunc(to, func(p string) bool { return !wire.IsHex(p, len(p)) || len(p) < 8 }) {
			return misuse()
		}
		d := admin.Examine(func(link string) bool {
			return f["send-test"] != "" && slices.ContainsFunc(to, func(p string) bool { return strings.HasPrefix(link, p) })
		})
		if f["json"] != "" {
			fmt.Println(usage.JSON(d))
			return 0
		}
		d.Print()
		if !d.OK {
			return 1
		}
	case "ask":
		// A question to the user's devices from a script (AhMunGa/simple-term#934).
		o, err := hook.ParseAsk(a[1:])
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, "simpleterm ask: "+err.Error()+"\n"+hook.AskUsage)
			return hook.AskMisuse
		}
		if o.Help {
			fmt.Print(hook.AskHelp)
			return 0
		}
		return hook.Ask(o)
	case "self-update":
		f, ok := options(a[1:], "check rollback install", "")
		if !ok || len(f) > 1 {
			return misuse()
		}
		do := func() error { return admin.Update(f["check"] != "") }
		if f["rollback"] != "" {
			do = admin.Rollback
		} else if f["install"] != "" {
			do = admin.Install
		}
		if err := do(); err != nil {
			return fail(err)
		}
	case "version", "--version", "-v":
		if arg(1) == "--json" {
			fmt.Println(admin.VersionJSON())
		} else {
			fmt.Println("simpleterm-hook " + version.Version)
		}
	case "__bg":
		hook.RunJobs(arg(1))
	case "__test":
		if !sys.Testing {
			return misuse()
		}
		hook.TestMode(arg(1), arg(2), a[min(3, len(a)):])
	case "help", "--help", "-h":
		fmt.Print(help)
	default:
		return misuse()
	}
	return 0
}

func main() {
	sys.Umask()
	// A test build's stand-in agent (tests/run_tests.py): this program under an agent's
	// arguments runs a hook as its child.
	if s := sys.TestEnv("AGENTRUN"); s != "" {
		os.Exit(hook.StandIn(s))
	}
	a := os.Args[1:]
	if len(a) > 0 && a[0] == "hook" {
		// A hook never fails the agent: whatever goes wrong here ends with 0, and the registered
		// command forces 0 around the program too.
		defer func() {
			_ = recover()
			os.Exit(0)
		}()
		if len(a) > 1 {
			mode := ""
			if len(a) > 2 {
				mode = a[2]
			}
			// A plugin whose hooks need a newer program names that version. A program below it
			// sends, records and decides nothing, as one before this word does: it takes
			// <agent>@<version> for an agent it does not know (SimpleTerm if/hook-binary#hook-needs).
			agent, need, named := strings.Cut(a[1], "@")
			if named && !version.AtLeast(need) {
				hook.Skip(agent, mode, os.Stdin)
				return
			}
			// The same where SimpleTerm was turned off, or taken out of this agent: a session that was open then still has the hooks.
			if setup.Silent(hook.AppOf(agent)) {
				hook.Skip(agent, mode, os.Stdin)
				return
			}
			hook.Run(agent, mode, a[2:], os.Stdin)
		}
		return
	}
	// ~/.simpleterm/bin/simpleterm is the same program under the name of the user's commands:
	// notify and ask.
	if n := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); n == "simpleterm" && (len(a) == 0 || (a[0] != "notify" && a[0] != "ask")) {
		_, _ = fmt.Fprintln(os.Stderr, notifyHelp)
		os.Exit(2)
	}
	os.Exit(run(a))
}
