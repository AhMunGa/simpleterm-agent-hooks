//go:build unix

package picture

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPipeIsNotOpened(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pipe.png")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := Make(p, 512)
		done <- err
	}()
	select {
	case err := <-done:
		if err != NotFile {
			t.Fatalf("%v, want notfile", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a named pipe was opened and waited on")
	}
}
