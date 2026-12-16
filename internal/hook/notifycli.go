package hook

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// simpleterm notify [--strict] <title> [<body> | -]: a script tells the user's devices
// (README.md, "simpleterm notify").

// Exit codes of simpleterm notify.
const (
	NotifyOK     = 0
	NotifyFailed = 1 // --strict: no link took it
	NotifyMisuse = 2
)

const (
	// notifyInMax is how much of standard input is kept for the body: jsonx.Notify reads no
	// more, and keeps 200 characters of it.
	notifyInMax = 65536
	// notifyInWait is how long a body that is not named waits for piped input to begin: a pipe
	// the program only inherited, which nobody writes to, does not hold it up.
	notifyInWait = time.Second
)

// NotifyUsage is the short help of simpleterm notify.
const NotifyUsage = "usage: simpleterm notify [--strict] <title> [<body> | -]\n"

// NotifyHelp is its long help.
const NotifyHelp = NotifyUsage + `
Tells your SimpleTerm devices, and this terminal in a SimpleTerm session.

  <body>     the text under the title (200 characters are kept)
  -          read the body from standard input, to its end; without a body,
             input piped in is read too when it begins within a second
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
// (SIGPIPE), and the notification goes when that program is done. wait > 0: input that has
// not begun within wait is none (ok false), and r is left alone.
func readBody(r io.Reader, drain bool, wait time.Duration) (body string, ok bool) {
	begun := make(chan struct{})
	done := make(chan string, 1)
	go func() {
		var b []byte
		p := make([]byte, 32*1024)
		var once sync.Once
		for {
			n, err := r.Read(p)
			if n > 0 || err != nil {
				once.Do(func() { close(begun) })
			}
			if k := min(n, notifyInMax-len(b)); k > 0 {
				b = append(b, p[:k]...)
			}
			if err != nil || (!drain && len(b) >= notifyInMax) {
				done <- string(b)
				return
			}
		}
	}()
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-begun:
		case <-t.C:
			return "", false
		}
	}
	return <-done, true
}

// notifyBody is the body simpleterm notify sends: the argument, or standard input (in, of kind
// kind) for - and, without a body argument, for input piped in or a file. err: - on a terminal.
func notifyBody(o NotifyOpts, in io.Reader, kind string, wait time.Duration) (string, error) {
	switch {
	case o.HasBody && !o.Stdin:
		return o.Body, nil
	case o.Stdin && kind == "tty":
		return "", errors.New("- reads the body from standard input, which is a terminal here (pipe the text in)")
	case o.Stdin:
		b, _ := readBody(in, kind != "file", 0)
		return b, nil
	case kind == "file":
		b, _ := readBody(in, false, 0)
		return b, nil
	case kind == "pipe":
		b, _ := readBody(in, true, wait)
		return b, nil
	}
	return "", nil
}
