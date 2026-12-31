//go:build !windows

package ways

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

const grokTemp = "/tmp" // (a socket's path is short)

func listenGrok(path string) (net.Listener, error) {
	l, err := net.Listen("unix", path)
	if err == nil {
		err = os.Chmod(path, 0o600)
	}
	return l, err
}

func TestGrokSockets(t *testing.T) {
	s := newGrokStand(t)
	home := filepath.Dir(filepath.Dir(s.sock))
	if gs := FindGrok(context.Background(), []string{s.sock}, "00000000-0000-4000-8000-000000000000"); len(gs) != 0 {
		t.Error("a daemon without the session was taken")
	}
	// One that listens and never answers (stopped with Ctrl+Z) holds up nobody: the other is found all the same.
	mute, err := net.Listen("unix", filepath.Join(home, "agent-host", "daemon-9.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer mute.Close()
	_ = os.Chmod(mute.Addr().String(), 0o600)
	t0 := time.Now()
	if gs := FindGrok(context.Background(), []string{mute.Addr().String(), s.sock}, grokSession); len(gs) != 1 || time.Since(t0) > openFor+time.Second {
		t.Errorf("beside a mute one: %d in %v", len(gs), time.Since(t0))
	}
	_ = mute.Close()
	// One whose path was too long is in a folder of the user's own.
	t.Setenv("TMPDIR", home)
	far := filepath.Join(home, "grok-"+strconv.Itoa(os.Getuid()), "daemon-5.sock")
	_ = os.Mkdir(filepath.Dir(far), 0o700)
	l, err := listenGrok(far)
	if err != nil {
		t.Fatal(err)
	}
	if got := GrokSockets(home, []int{7}); !slices.Equal(got, []string{s.sock, far}) {
		t.Errorf("one in the folder for temporary files: %v", got)
	}
	_ = l.Close()
	_ = os.Chmod(s.sock, 0o666)
	if got := GrokSockets(home, nil); len(got) != 0 {
		t.Errorf("a socket open to others: %v", got)
	}
	if _, err := OpenGrok(context.Background(), s.sock, grokSession); err == nil {
		t.Error("a socket open to others was opened")
	}
	_ = os.Chmod(s.sock, 0o600)
	_ = os.WriteFile(filepath.Join(home, "agent-host", "daemon-8.sock"), nil, 0o600)
	if got := GrokSockets(home, []int{8, 7}); !slices.Equal(got, []string{s.sock}) {
		t.Errorf("a file that is no socket: %v", got)
	}
}
