package picture

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// MaxRequests is the most requests one call takes; the lines after them are not read.
	MaxRequests = 64
	// MaxLine is the longest request line, its line break included.
	MaxLine = 4096
)

// Request is one line of standard input: "<max> <size> <mtime> <path>".
type Request struct {
	Side        int    // 0: the call's --max
	Size, MTime int64  // of an earlier answer for the file; 0 0 for none
	Path        string // the rest of the line
	bad         bool
}

// ReadRequests reads the request lines of in, to its end or MaxRequests. Empty lines are
// skipped; a line that cannot be read is a request answered "bad". A UTF-8 byte order mark
// before the first is dropped: .NET may write one to a program's input on Windows.
func ReadRequests(in io.Reader) []Request {
	r := bufio.NewReaderSize(in, MaxLine)
	if b, err := r.Peek(3); err == nil && string(b) == "\xef\xbb\xbf" {
		_, _ = r.Discard(3)
	}
	var out []Request
	for len(out) < MaxRequests {
		line, err := r.ReadSlice('\n')
		long := err == bufio.ErrBufferFull
		for err == bufio.ErrBufferFull {
			_, err = r.ReadSlice('\n') // the rest of a line too long
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		switch {
		case long:
			out = append(out, Request{bad: true})
		case len(line) > 0:
			out = append(out, parse(string(line)))
		}
		if err != nil {
			break
		}
	}
	return out
}

func parse(line string) Request {
	f := strings.SplitN(line, " ", 4)
	if len(f) != 4 || f[3] == "" || strings.ContainsRune(f[3], 0) {
		return Request{bad: true}
	}
	side, e1 := strconv.Atoi(f[0])
	size, e2 := strconv.ParseInt(f[1], 10, 64)
	mtime, e3 := strconv.ParseInt(f[2], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || side < 0 || size < 0 {
		return Request{bad: true}
	}
	return Request{Side: side, Size: size, MTime: mtime, Path: f[3]}
}

// Serve answers the requests on in with one picture each on out, in the format of README.md
// ("image preview"). side is the long side of a request that asks none. A failed write ends
// it: nobody reads any more.
func Serve(in io.Reader, out io.Writer, side int) error {
	reqs := ReadRequests(in)
	w := bufio.NewWriterSize(out, 64<<10)
	fmt.Fprintf(w, "stp1 %d\n", len(reqs))
	if err := w.Flush(); err != nil {
		return err
	}
	for k, q := range reqs {
		answer(w, k, q, side)
		// Each picture goes at once: the app shows it while the next is made.
		if err := w.Flush(); err != nil {
			return err
		}
	}
	fmt.Fprint(w, "stp1 end\n")
	return w.Flush()
}

func answer(w *bufio.Writer, k int, q Request, side int) {
	if q.bad {
		fmt.Fprintf(w, "%d bad\n", k)
		return
	}
	if q.Size > 0 && q.MTime != 0 {
		if size, mtime, err := Stamp(q.Path); err == nil && size == q.Size && mtime == q.MTime {
			fmt.Fprintf(w, "%d same\n", k)
			return
		}
	}
	p, err := Make(q.Path, Side(q.Side, side))
	if err != nil {
		fmt.Fprintf(w, "%d %s\n", k, err)
		return
	}
	fmt.Fprintf(w, "%d ok %s %d %d %d %d %d %d %d\n", k, p.Type, len(p.Data), p.Width, p.Height,
		p.SrcWidth, p.SrcHeight, p.Size, p.MTime)
	_, _ = w.Write(p.Data)
}
