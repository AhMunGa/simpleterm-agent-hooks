package hook

import (
	"errors"
	"io"
	"os"
)

// simpleterm notify [--strict] <title> [<body> | -]: a script tells the user's devices
// (README.md, "simpleterm notify").

// Exit codes of simpleterm notify.
const (
	NotifyOK     = 0
	NotifyFailed = 1 // --strict: no link took it
	NotifyMisuse = 2
)

// notifyInMax is how much of standard input is kept for the body: jsonx.Notify reads no more,
// and keeps 200 characters of it.
const notifyInMax = 65536

// NotifyUsage is the short help of simpleterm notify.
const NotifyUsage = "usage: simpleterm notify [--strict] <title> [<body> | -]\n"

// NotifyHelp is its long help.
const NotifyHelp = NotifyUsage + `
Tells your SimpleTerm devices, and this terminal in a SimpleTerm session.

  <body>     the text under the title (200 characters are kept)
  -          read the body from standard input, to its end (only then is
             standard input read: a script's loop keeps its input)
  --strict   wait until a linked device took it (a relay is tried up to 3
             times) and exit 1 when none did; without it the program ends at
             once and the alert goes out in the background

exit 0 sent (--strict: a link took it), 1 --strict and no link took it,
     2 wrong use
`

// NotifyOpts is what simpleterm notify was given.
type NotifyOpts struct {
	Title, Body string
	HasBody     bool // a body argument was given ("-" too)
	Stdin       bool // it is "-": standard input
	Strict      bool
	Help        bool
}

// ParseNotify reads simpleterm notify's arguments: the title, then the body. Only --strict is
// an option (anywhere before --), and --help alone; any other word is text, as it always was.
func ParseNotify(a []string) (o NotifyOpts, err error) {
	if len(a) == 1 && (a[0] == "--help" || a[0] == "-h") {
		o.Help = true
		return o, nil
	}
	var pos []string
	opts := true
	for _, s := range a {
		switch {
		case opts && s == "--":
			opts = false
		case opts && s == "--strict":
			o.Strict = true
		default:
			pos = append(pos, s)
		}
	}
	if len(pos) == 0 {
		return o, errors.New("no title")
	}
	o.Title = pos[0]
	if len(pos) > 1 {
		o.HasBody = true
		if pos[1] == "-" {
			o.Stdin = true
		} else {
			o.Body = pos[1]
		}
	}
	return o, nil
}

// stdinKind is what standard input is: tty (a terminal), file (a regular file), pipe, or other
// (/dev/null and other devices, a socket, nothing).
func stdinKind(f *os.File, tty func(*os.File) bool) string {
	if tty(f) {
		return "tty"
	}
	st, err := f.Stat()
	switch {
	case err != nil:
		return "other"
	case st.Mode().IsRegular():
		return "file"
	case st.Mode()&os.ModeNamedPipe != 0:
		return "pipe"
	}
	return "other"
}

// readBody reads a body from r: at most notifyInMax bytes are kept. With drain the rest is read
// to the end and dropped, so that a program writing into the pipe is never cut off by it
// (SIGPIPE), and the notification goes when that program is done.
func readBody(r io.Reader, drain bool) string {
	var b []byte
	p := make([]byte, 32*1024)
	for {
		n, err := r.Read(p)
		if k := min(n, notifyInMax-len(b)); k > 0 {
			b = append(b, p[:k]...)
		}
		if err != nil || (!drain && len(b) >= notifyInMax) {
			return string(b)
		}
	}
}

// notifyBody is the body simpleterm notify sends: the argument, or standard input (in, of the
// kind stdinKind tells) for - alone. Without -, standard input is never read: a title-only
// notify in a script's loop (while read l; do simpleterm notify "$l"; done) would take the
// loop's input, and wait for a writer that never ends. err: - on a terminal.
func notifyBody(o NotifyOpts, in io.Reader, kind func() string) (string, error) {
	switch {
	case !o.Stdin:
		return o.Body, nil
	case kind() == "tty":
		return "", errors.New("- reads the body from standard input, which is a terminal here (pipe the text in)")
	}
	return readBody(in, kind() != "file"), nil
}
