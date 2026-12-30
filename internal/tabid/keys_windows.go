package tabid

import "github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"

// byConsole types into the console of the agent, whose process it is.
type byConsole int

func consoleTyping(pid int) Typing {
	if pid <= 0 {
		return nil
	}
	return byConsole(pid)
}

func (c byConsole) Screen() string { return sys.ConsoleScreen(int(c)) }

func (c byConsole) Press(k Key) error { return sys.ConsoleType(int(c), k[0]) }
