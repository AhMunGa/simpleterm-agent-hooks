// Package watch tells the app that a git repository changed, for as long as the app shows it
// (SimpleTerm if/git-watch). It is no daemon: it ends when its standard input does, which is when
// the app closes the channel or its connection is gone. It writes nothing into the repository,
// takes no lock there and asks git only what is ignored.
package watch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Timings; tests shorten them.
var (
	// A change is told once nothing followed it for quiet, and at the latest after most: a commit
	// writes several files.
	quiet = 50 * time.Millisecond
	most  = 300 * time.Millisecond

	// What changed longer than this before the app said that it looks is what it then sees.
	covered = 50 * time.Millisecond

	// A path that was told of and changes again is still in the app's list. It is told of again after
	// again, and twice as long after each time while that goes on: a log somebody writes. Its last
	// state is told of once it was left alone for still.
	again     = time.Second
	againMost = 30 * time.Second
	still     = 1500 * time.Millisecond

	// patience is how long a git command that runs is waited for.
	patience = 30 * time.Second

	// lease is how long the program stays without a word of the app. A connection that is lost
	// without an end leaves sshd, and so this program's input, open for hours.
	lease = 15 * time.Minute

	// grace is how long the program takes to end at most. A file call on a network disk that is gone
	// never returns, and what waits in one hears of no end.
	grace = 5 * time.Second
	leave = os.Exit
)

// Lease changes how long the program stays without a word of the app (tests).
func Lease(d time.Duration) { lease = d }

// Exit codes. The app reads the lines, a person or a test the code.
const (
	exitOK     = 0
	exitFailed = 1
	exitMisuse = 2
)

// maxLine bounds a line of the app's.
const maxLine = 64 << 10

// request is the app's first line. Every later line that is not empty says that it looks at the
// repository now.
type request struct {
	V    int    `json:"v"`
	Root string `json:"root"`
}

// teller writes the lines of the answer.
type teller struct {
	w   io.Writer
	err error
}

type line struct {
	V     int    `json:"v"`
	Type  string `json:"type"`
	Hears string `json:"hears,omitempty"`
	Why   string `json:"why,omitempty"`
}

func (t *teller) say(l line) {
	if t.err != nil {
		return
	}
	l.V = 1
	b, _ := json.Marshal(l)
	_, t.err = t.w.Write(append(b, '\n'))
}

// word is a line of the app's, and when it came.
type word struct {
	text []byte
	at   time.Time
}

// Run is "simpleterm-hook watch": the request on in, the answer on out.
func Run(in io.Reader, out io.Writer) int {
	over, stay := make(chan struct{}), lease+grace
	defer close(over)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	said := make(chan word, 16)
	go func() {
		// This goroutine calls nothing that can stand still but the input.
		late := time.AfterFunc(stay, func() {
			select {
			case <-over:
			default:
				leave(exitFailed)
			}
		})
		readLines(in, func(l []byte) {
			late.Reset(stay)
			select {
			case said <- word{l, time.Now()}:
			default: // as many looks wait to be heard of
			}
		})
		late.Reset(grace)
		cancel()
		close(said)
		<-over
		late.Stop()
	}()
	t := &teller{w: out}
	first, open := <-said
	if !open {
		return exitOK
	}
	var q request
	if json.Unmarshal(first.text, &q) != nil || q.V != 1 || !filepath.IsAbs(q.Root) {
		t.say(line{Type: "end", Why: "request"})
		return exitMisuse
	}
	w, err := begin(ctx, filepath.Clean(q.Root), t)
	if ctx.Err() != nil {
		if w != nil {
			w.close()
		}
		return exitOK
	}
	if err != nil {
		t.say(line{Type: "end", Why: reason(err)})
		return exitFailed
	}
	defer w.close()
	defer atEnd(w)
	return w.run(said)
}

// readLines gives each line of in that is not empty.
func readLines(in io.Reader, line func([]byte)) {
	r := bufio.NewReaderSize(in, maxLine)
	for {
		l, err := r.ReadSlice('\n')
		long := errors.Is(err, bufio.ErrBufferFull)
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = r.ReadSlice('\n')
		}
		l = bytes.TrimSpace(bytes.TrimPrefix(l, []byte("\xef\xbb\xbf")))
		if len(l) > 0 && !long {
			line(bytes.Clone(l))
		}
		if err != nil {
			return
		}
	}
}

// why is an error the app is told of by a word.
type why string

func (w why) Error() string { return string(w) }

const (
	errNoRepository = why("repository") // no work tree there, or not one of its own
	errNoGit        = why("no-git")
	errSystem       = why("system") // nothing to listen with on this system
	errFiles        = why("files")  // the disk this work tree is on does not tell
	errLimit        = why("limit")  // the system gives the user no more
	errGone         = why("gone")
)

func reason(err error) string {
	var w why
	if errors.As(err, &w) {
		return string(w)
	}
	return "failed"
}
