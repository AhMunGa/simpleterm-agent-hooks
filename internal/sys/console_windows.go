package sys

import (
	"errors"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// What runs in a terminal has a console here, whoever shows it: Windows' own window, sshd or a multiplexer (a pseudo console
// each). It keeps the screen and what was typed, and lets in any process of the same user that names one in it, which a
// terminal elsewhere does not.

var (
	kernel         = syscall.NewLazyDLL("kernel32.dll")
	freeConsole    = kernel.NewProc("FreeConsole")
	attachConsole  = kernel.NewProc("AttachConsole")
	ctrlHandler    = kernel.NewProc("SetConsoleCtrlHandler")
	screenInfo     = kernel.NewProc("GetConsoleScreenBufferInfo")
	readScreen     = kernel.NewProc("ReadConsoleOutputW")
	writeKeys      = kernel.NewProc("WriteConsoleInputW")
	consoles       sync.Mutex // (a process is in one console at a time)
	errConsole     = errors.New("no such console")
	errConsoleRead = errors.New("whole lines are read there")
)

const (
	lineInput, echoInput = 0x2, 0x4
	cellTrails           = 0x200 // the right half of a wide character
)

type (
	coord struct{ x, y int16 }
	rect  struct{ left, top, right, bottom int16 }
	// screenNow is CONSOLE_SCREEN_BUFFER_INFO.
	screenNow struct {
		size, cursor coord
		attr         uint16
		win          rect
		most         coord
	}
	cell struct{ char, attr uint16 }
	// keyRecord is INPUT_RECORD with a KEY_EVENT_RECORD.
	keyRecord struct {
		kind, _               uint16
		down                  int32
		times, vk, scan, char uint16
		state                 uint32
	}
)

func (c coord) word() uintptr { return uintptr(uint32(uint16(c.x)) | uint32(uint16(c.y))<<16) }

// inConsole joins the console that process pid is in for as long as fn runs. This process leaves its own for good, so only
// one that has no use for it may call this: the child that goes on after a hook.
func inConsole(pid int, fn func(in, out syscall.Handle) error) error {
	if pid <= 4 {
		return errConsole
	}
	consoles.Lock()
	defer consoles.Unlock()
	_, _, _ = freeConsole.Call()
	if r, _, err := attachConsole.Call(uintptr(uint32(pid))); r == 0 {
		return err
	}
	defer freeConsole.Call()
	_, _, _ = ctrlHandler.Call(0, 1) // (a Ctrl+C there is not for this process)
	open := func(name string) (syscall.Handle, error) {
		p, _ := syscall.UTF16PtrFromString(name)
		return syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	}
	in, err := open("CONIN$")
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(in)
	out, err := open("CONOUT$")
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(out)
	return fn(in, out)
}

// Front tells whether process pid has its console: it runs in it, and what is typed there is read key by key, as a program
// with a screen of its own does and not a shell's line. (The shell that started it waits for its end: nothing here stops a
// program and puts the shell in front, as Ctrl+Z does elsewhere.) false where that cannot be told.
func Front(pid int) bool {
	return inConsole(pid, func(in, _ syscall.Handle) error {
		var mode uint32
		if err := syscall.GetConsoleMode(in, &mode); err != nil {
			return err
		}
		if mode&(lineInput|echoInput) != 0 {
			return errConsoleRead
		}
		return nil
	}) == nil
}

// ConsoleScreen is what the console of process pid shows now, a line each, "" where that cannot be read or is nothing (a hidden
// console that nobody looks at). A character beyond U+FFFF is U+FFFD there.
func ConsoleScreen(pid int) string {
	var b strings.Builder
	err := inConsole(pid, func(_, out syscall.Handle) error {
		var now screenNow
		if r, _, err := screenInfo.Call(uintptr(out), uintptr(unsafe.Pointer(&now))); r == 0 {
			return err
		}
		win := now.win
		w, h := int(win.right-win.left)+1, int(win.bottom-win.top)+1
		if w <= 0 || h <= 0 || w*h > 1<<20 {
			return errConsole
		}
		cells := make([]cell, w*h)
		if r, _, err := readScreen.Call(uintptr(out), uintptr(unsafe.Pointer(&cells[0])), coord{int16(w), int16(h)}.word(), 0, uintptr(unsafe.Pointer(&win))); r == 0 {
			return err
		}
		for y := range h {
			var line []uint16
			for _, c := range cells[y*w : (y+1)*w] {
				if c.attr&cellTrails == 0 {
					line = append(line, c.char)
				}
			}
			b.WriteString(strings.TrimRight(string(utf16.Decode(line)), " \x00") + "\n")
		}
		return nil
	})
	if err != nil || strings.TrimSpace(b.String()) == "" {
		return ""
	}
	return b.String()
}

// ConsoleType types one key, a digit or Esc, into the console of process pid.
func ConsoleType(pid int, key byte) error {
	k := keyRecord{kind: 1, down: 1, times: 1, vk: uint16(key), char: uint16(key)}
	switch {
	case key >= '1' && key <= '9':
		k.scan = uint16(key-'0') + 1
	case key == 0x1b:
		k.scan = 1
	default:
		return errors.New("not a key that is typed")
	}
	up := k
	up.down = 0
	return inConsole(pid, func(in, _ syscall.Handle) error {
		keys, n := [2]keyRecord{k, up}, uint32(0)
		if r, _, err := writeKeys.Call(uintptr(in), uintptr(unsafe.Pointer(&keys[0])), 2, uintptr(unsafe.Pointer(&n))); r == 0 {
			return err
		} else if n == 0 {
			return errConsole
		}
		return nil
	})
}
