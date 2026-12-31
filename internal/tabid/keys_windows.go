package tabid

import "github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"

// byConsole types into the console of the agent, whose process it is.
type byConsole int

func consoleTyping(pid int) Typing {
	// (A test's agent is in the console of whoever runs the test: that is looked at only where the test says so.)
	if pid <= 0 || sys.Test() && sys.TestEnv("CONSOLE") != "on" {
		return nil
	}
	return byConsole(pid)
}

func (c byConsole) Screen() string { return sys.ConsoleScreen(int(c)) }

func (c byConsole) Press(k Key) error { return sys.ConsoleType(int(c), k[0]) }
