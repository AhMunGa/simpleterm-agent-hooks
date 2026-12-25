package sys

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A command serves when a process of it listens on a port that was chosen beforehand, whatever started it;
// what a test run's own servers were given by the system says nothing.
func TestServesByProc(t *testing.T) {
	for name, c := range map[string]struct {
		ports      map[int]int // the process, the port it listens on
		serves, ok bool
	}{
		"nothing listens":              {nil, false, true},
		"the shell's child":            {map[int]int{11: 3000}, true, true},
		"its grandchild":               {map[int]int{12: 5173}, true, true},
		"one of its group":             {map[int]int{13: 8080}, true, true},
		"a port the system gave":       {map[int]int{11: 40001, 12: 60999}, false, true},
		"both":                         {map[int]int{11: 40001, 12: 8000}, true, true},
		"over":                         {nil, false, false},
		"another process of the agent": {map[int]int{20: 3000}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			out := filepath.Join(d, "b1.output")
			put := func(rel, s string) {
				f := filepath.Join(d, "proc", rel)
				if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(to, rel string) {
				f := filepath.Join(d, "proc", rel)
				_ = os.MkdirAll(filepath.Dir(f), 0o700)
				if err := os.Symlink(to, f); err != nil {
					t.Skip(err) // (Windows without the right to)
				}
			}
			if err := os.WriteFile(out, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			real, _ := filepath.EvalSymlinks(out)
			put("sys/net/ipv4/ip_local_port_range", "32768\t60999\n")
			// 5 the agent, 10 the shell with the file, 11 its child, 12 that one's, 13 of its group alone, 20 the agent's other.
			for _, p := range [][3]int{{5, 1, 5}, {10, 5, 10}, {11, 10, 10}, {12, 11, 12}, {13, 1, 10}, {20, 5, 20}} {
				put(fmt.Sprintf("%d/stat", p[0]), fmt.Sprintf("%d (a b) c) S %d %d 0 0 0 0 0 0 0 0 100 50 40 0 0", p[0], p[1], p[2]))
				link("net:[1]", fmt.Sprintf("%d/ns/net", p[0]))
				tcp := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
				for pid, port := range c.ports {
					tcp += fmt.Sprintf("   0: 0100007F:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 %d 1\n", port, 900+pid)
				}
				put(fmt.Sprintf("%d/net/tcp", p[0]), tcp)
			}
			if name != "over" {
				link(real, "10/fd/1")
			}
			for pid := range c.ports {
				link(fmt.Sprintf("socket:[%d]", 900+pid), fmt.Sprintf("%d/fd/7", pid))
			}
			p := ProcFS{filepath.Join(d, "proc")}
			was, _ := loadOf(p, 0, out)
			if was.At.IsZero() == c.ok {
				t.Fatalf("told: %v", !was.At.IsZero())
			}
			// A second look, ten seconds later: 0.1 s used by all of them, then 0.6 s; then 0.6 s by a child that has ended.
			for _, l := range []struct {
				used, ended int
				serves      bool
			}{{60, 40, c.serves}, {110, 40, false}, {50, 100, false}} {
				was.At = time.Now().Add(-10 * time.Second)
				if c.ok {
					put("11/stat", fmt.Sprintf("11 (a b) c) S 10 10 0 0 0 0 0 0 0 0 100 %d %d 0 0", l.used, l.ended))
				}
				now, ok := loadOf(p, 0, out)
				if ok != c.ok || now.Serves(was) != l.serves {
					t.Errorf("after %+v: told %v, serves %v", l, ok, now.Serves(was))
				}
			}
			// One that was not there at the look before: the command starts others, it works.
			if c.ok {
				put("11/stat", "11 (a b) c) S 10 10 0 0 0 0 0 0 0 0 100 50 40 0 0")
				put("14/stat", "14 (a b) c) S 11 10 0 0 0 0 0 0 0 0 0 0 0 0 0")
				if now, ok := loadOf(p, 0, out); !ok || now.Serves(was) {
					t.Errorf("with a new process: told %v, serves %v", ok, now.Serves(was))
				}
			}
			// By the process itself.
			if l, ok := loadOf(p, 10, ""); !ok || l.Port != c.serves {
				t.Errorf("by its pid: %v, %v", l.Port, ok)
			}
		})
	}
}

// An agent's commands: its children that lead a group, but for the hook that asks.
func TestCommands(t *testing.T) {
	// 5 the agent, 30 and 21 its commands, 22 one's child, 23 its MCP server, 24 and 26 the shell and the hook that asks.
	all := []kin{{pid: 5, parent: 1, group: 5}, {pid: 30, parent: 5, group: 30}, {pid: 21, parent: 5, group: 21}, {pid: 22, parent: 21, group: 21},
		{pid: 23, parent: 5, group: 5}, {pid: 24, parent: 5, group: 24}, {pid: 26, parent: 24, group: 24}, {pid: 25, parent: 1, group: 25}}
	if got := commandsOf(5, 26, all); !slices.Equal(got, []int{21, 30}) {
		t.Errorf("%v", got)
	}
}

// With this system's own processes: a server on a chosen port, one on a port the system gave, and none.
func TestServesHere(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		if _, ok := LoadOf(0, filepath.Join(t.TempDir(), "x")); ok {
			t.Error("told on a system that does not show it")
		}
		return
	}
	lo, _ := shown().portRange()
	if lo < 2000 {
		t.Skipf("the system gives ports from %d on", lo)
	}
	free := 0
	for p := lo - 1; p > lo-200 && free == 0; p-- {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			_ = l.Close()
			free = p
		}
	}
	for _, c := range []struct {
		name, port string
		serves, ok bool
	}{{"chosen", strconv.Itoa(free), true, true}, {"given", "0", false, true}, {"none", "", false, true}, {"ended", "-", false, false},
		{"chosen, beside short work", strconv.Itoa(free), false, true}} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "b1.output")
			f, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			if c.port != "-" {
				// As an agent runs it: a shell with a group of its own, the server its child.
				script := `"$0" -test.run=TestMain; true`
				if strings.HasSuffix(c.name, "work") {
					// A test run whose work is done by processes that each end before the next look.
					script = `"$0" -test.run=TestMain & while :; do awk 'BEGIN{for(i=0;i<4000000;i++)x+=i}'; done`
				}
				cmd := exec.Command("/bin/sh", "-c", script, os.Args[0])
				cmd.Env = append(os.Environ(), "SERVES_TEST="+c.port+" ")
				cmd.Stdout, cmd.Stderr = f, f
				OwnGroup(cmd)
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				g := GroupOf(cmd)
				t.Cleanup(func() { g.Kill(); _ = cmd.Wait() })
				for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
					if s, _ := Head(file, 100); s != "" {
						break
					} else if time.Now().After(end) {
						t.Fatal("the server did not start")
					}
				}
			}
			_ = f.Close()
			was, _ := LoadOf(0, file)
			time.Sleep(500 * time.Millisecond)
			if l, ok := LoadOf(0, file); l.Serves(was) != c.serves || ok != c.ok {
				t.Errorf("serves %v, told %v: %+v then %+v", l.Serves(was), ok, was, l)
			}
		})
	}
}

// TestMain is also the server that TestServesHere starts.
func TestMain(m *testing.M) {
	if p, ok := os.LookupEnv("SERVES_TEST"); ok {
		if p = p[:len(p)-1]; p != "" {
			if _, err := net.Listen("tcp", "127.0.0.1:"+p); err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
		}
		fmt.Println("ready")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
