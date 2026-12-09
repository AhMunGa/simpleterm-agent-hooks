package sys

import (
	"bytes"
	"context"
	"os/exec"
	"time"
)

// capWriter keeps the first max bytes.
type capWriter struct {
	b   bytes.Buffer
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.b.Len(); room > 0 {
		w.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// Output runs a command with no input and gives its output (1 MiB at most). It is
// ended after the limit: a multiplexer that does not answer must not hold a hook.
func Output(limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	w := &capWriter{max: 1 << 20}
	c.Stdout = w
	// A tmux server keeps a copy of its client's output open.
	c.WaitDelay = 200 * time.Millisecond
	Hidden(c)
	err := c.Run()
	return w.b.String(), err
}

// Sleep waits d while alive says so, looking every step; false when it stopped.
func Sleep(d, step time.Duration, alive func() bool) bool {
	end := time.Now().Add(d)
	for {
		left := time.Until(end)
		if left <= 0 {
			return alive()
		}
		time.Sleep(min(left, step))
		if !alive() {
			return false
		}
	}
}
