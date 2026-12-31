package sys

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"
)

const standText = "Run this? 한글 a\r\n  1. Yes\r\n  2. No"

// TestConsoleStandIn is no test: it is a program with a screen of its own, in a console of its own, for TestConsole. It writes
// down what it hears, and reads whole lines while a file says so.
func TestConsoleStandIn(t *testing.T) {
	dir := os.Getenv("SIMPLETERM_CONSOLE_STAND")
	if dir == "" {
		t.Skip("run by TestConsole")
	}
	open := func(name string) syscall.Handle {
		p, _ := syscall.UTF16PtrFromString(name)
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 3, nil, syscall.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	in, out := open("CONIN$"), open("CONOUT$")
	setMode, readKeys := kernel.NewProc("SetConsoleMode"), kernel.NewProc("ReadConsoleInputW")
	_, _, _ = setMode.Call(uintptr(in), 0x208)
	put := func(name string) { _ = os.WriteFile(filepath.Join(dir, name), nil, 0o600) }
	put("blank")
	for {
		if _, err := os.Stat(filepath.Join(dir, "looked")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w, n := utf16.Encode([]rune(standText)), uint32(0)
	if err := syscall.WriteConsole(out, &w[0], uint32(len(w)), &n, nil); err != nil {
		t.Fatal(err)
	}
	go func() {
		for ; ; time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, "lines")); err == nil {
				_, _, _ = setMode.Call(uintptr(in), 0x7)
				put("lines.on")
				return
			}
		}
	}()
	put("up")
	for {
		var k keyRecord
		if r, _, err := readKeys.Call(uintptr(in), uintptr(unsafe.Pointer(&k)), 1, uintptr(unsafe.Pointer(&n))); r == 0 {
			t.Fatal(err)
		}
		if k.kind == 1 && k.down == 1 {
			f, _ := os.OpenFile(filepath.Join(dir, "heard"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			_, _ = f.WriteString(string(rune(k.char)))
			_ = f.Close()
		}
	}
}

// Another program's console, from outside: what it shows, who reads there, and a key that comes to it as if it had been typed.
func TestConsole(t *testing.T) {
	dir := t.TempDir()
	c := exec.Command(os.Args[0], "-test.run=^TestConsoleStandIn$")
	c.Env = append(os.Environ(), "SIMPLETERM_CONSOLE_STAND="+dir)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x10} // CREATE_NEW_CONSOLE
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	until := func(what string, is func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	there := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}
	pid := c.Process.Pid
	put := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	until("it did not start", there("blank"))
	if got := ConsoleScreen(pid); got != "" {
		t.Errorf("a blank screen shows %q", got)
	}
	put("looked")
	until("it wrote nothing", there("up"))
	if got := ConsoleScreen(pid); !strings.HasPrefix(got, strings.ReplaceAll(standText, "\r", "")+"\n") {
		t.Errorf("shows %q", got)
	}
	if !Front(pid) {
		t.Error("it reads its keys, and has not its console")
	}
	for _, k := range []byte{'1', '7', 0x1b} {
		if err := ConsoleType(pid, k); err != nil {
			t.Error(err)
		}
	}
	until("the keys did not come", func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "heard"))
		return string(b) == "17\x1b"
	})
	for _, k := range []byte{'\r', '\n', '0', 'y', 0x03, 0} {
		if ConsoleType(pid, k) == nil {
			t.Errorf("%q was typed", k)
		}
	}
	put("lines")
	until("it did not turn to lines", there("lines.on"))
	if Front(pid) {
		t.Error("whole lines are read there, as at a shell")
	}
	_ = c.Process.Kill()
	_ = c.Wait()
	if ConsoleScreen(pid) != "" || Front(pid) || ConsoleType(pid, '1') == nil {
		t.Error("the program ended, and its console is there")
	}
	if ConsoleScreen(0) != "" || Front(0) || ConsoleType(-1, '1') == nil {
		t.Error("no process")
	}
}
