package tabid

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Key is a key that may be typed into a pane for the user. Enter is none of them, and will not be: what comes a moment late
// into an input box, or at a shell, stays a letter there and starts nothing.
type Key string

const (
	KeyOne Key = "1"
	KeyEsc Key = "\x1b"
)

// Typing is the way to type into a pane by its multiplexer's own command: Shows is the one that prints what the pane shows,
// for a look before a key (where a person scrolled away it shows that, and the key does not go); Screen takes the screen out
// of what it printed, "" where that is none; Press is the one that types a key.
type Typing struct {
	Shows  []string
	Screen func(out string) string
	Press  func(k Key) []string
}

// Typing is the way to type into the hook's own pane, nil where its place has none: a plain tab's terminal takes keys from
// its own side alone, and tells no other program what it shows; nor is there one for GNU screen. On Windows nothing tells yet
// that the agent, and no shell, has the terminal (sys.Front).
func (t Tab) Typing() *Typing {
	k := kindOf(t.Mux)
	if t.Pane == "" || k == nil || k.typing == nil || sys.Windows {
		return nil
	}
	return k.typing(t.Pane)
}

func asShown(out string) string { return out }

func tmuxShows(pane string) []string {
	sock, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	if sock == "" || os.Getenv("TMUX_PANE") != pane {
		return nil
	}
	return []string{Tool("tmux"), "-u", "-S", sock, "capture-pane", "-p", "-t", pane}
}

// tmuxTyping: none for a tmux whose server a look at a pane can take down with every session in it (TmuxCaptureRisk).
func tmuxTyping(pane string) *Typing {
	shows := tmuxShows(pane)
	if shows == nil || TmuxCaptureRisk() != "" {
		return nil
	}
	sock, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	return &Typing{Shows: shows, Screen: asShown, Press: func(k Key) []string {
		// One command of the server's: not into a mode of tmux's own, and not where it types into several panes at once.
		return []string{Tool("tmux"), "-S", sock, "if-shell", "-F", "-t", pane,
			"#{==:#{pane_in_mode}#{pane_synchronized}#{pane_dead}#{pane_input_off},0000}",
			"send-keys -t " + pane + " " + map[Key]string{KeyOne: "-l 1", KeyEsc: "Escape"}[k]}
	}}
}

func herdrShows(pane string) []string {
	return []string{Tool("herdr"), "pane", "read", pane, "--source", "visible", "--format", "text"}
}

func herdrTyping(pane string) *Typing {
	return &Typing{Shows: herdrShows(pane), Screen: asShown,
		Press: func(k Key) []string { return []string{Tool("herdr"), "pane", "send-text", pane, string(k)} }}
}

func zellijTyping(pane string) *Typing {
	return &Typing{Shows: []string{Tool("zellij"), "action", "dump-screen", "--pane-id", pane}, Screen: asShown,
		Press: func(k Key) []string {
			return []string{Tool("zellij"), "action", "write", "--pane-id", pane, strconv.Itoa(int(k[0]))}
		}}
}

// orcaTyping: Orca names its terminal and its own command line in the terminal's environment; a text without --enter is
// typed as it is [measured 1.4.316, macOS]. The command by its path alone: on Linux orca is the GNOME screen reader.
func orcaTyping(leaf string) *Typing {
	handle, cli := os.Getenv("ORCA_TERMINAL_HANDLE"), os.Getenv("ORCA_CLI_COMMAND")
	if d := os.Getenv("ORCA_CLI_BIN_DIR"); cli == "" && d != "" {
		cli = filepath.Join(d, "orca")
	}
	if handle == "" || !filepath.IsAbs(cli) || !strings.HasSuffix(os.Getenv("ORCA_PANE_KEY"), ":"+leaf) {
		return nil
	}
	return &Typing{Shows: []string{cli, "terminal", "read", "--terminal=" + handle, "--screen"},
		// A head of "name: value" lines. Where it cannot draw the screen, it prints what the terminal wrote before.
		Screen: func(out string) string {
			head, screen, _ := strings.Cut(out, "\n\n")
			if !strings.Contains("\n"+head+"\n", "\nsource: screen\n") {
				return ""
			}
			return screen
		},
		Press: func(k Key) []string {
			return []string{cli, "terminal", "send", "--terminal=" + handle, "--text=" + string(k)}
		}}
}
