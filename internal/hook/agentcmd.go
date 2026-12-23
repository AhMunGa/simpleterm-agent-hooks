package hook

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// AgentCommand is an agent's own command, to be started in a folder of ours and a process group of
// its own. The hooks of a session it might open do nothing (SIMPLETERM_PROBE).
func AgentCommand(exe string, args ...string) (*exec.Cmd, error) {
	h := New("notify", "")
	if h == nil {
		return nil, errors.New("no home folder")
	}
	c, err := probeCmd(h, exe, args...)
	if err == nil {
		// A command that is a script finds its interpreter beside it (npm's under nvm: node).
		c.Env = sys.EnvWithout(c.Env, []string{"PATH"}, "PATH="+filepath.Dir(exe)+string(filepath.ListSeparator)+os.Getenv("PATH"))
	}
	return c, err
}

// AgentOutput runs an agent's own command to its end, at most limit, and gives its standard output.
func AgentOutput(limit time.Duration, exe string, args ...string) (string, error) {
	c, err := AgentCommand(exe, args...)
	if err != nil {
		return "", err
	}
	return CommandOutput(limit, c)
}

// CommandOutput runs a command of AgentCommand to its end, at most limit, and gives its standard output.
func CommandOutput(limit time.Duration, c *exec.Cmd) (string, error) {
	var b strings.Builder
	c.Stdout = &b
	c.WaitDelay = time.Second
	if err := c.Start(); err != nil {
		return "", err
	}
	g := sys.GroupOf(c)
	defer g.Close()
	t := time.AfterFunc(limit, g.Kill)
	err := c.Wait()
	t.Stop()
	return b.String(), err
}
