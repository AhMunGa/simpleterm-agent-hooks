package sys

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Load is what the processes of one command do at a moment.
type Load struct {
	// Port: one of them listens on a port that was chosen before it ran. A port of the range from which the system
	// itself hands them out says nothing: the servers that a test run starts for itself take theirs there.
	Port bool
	At   time.Time
	cpu  map[int]time.Duration // the processor time each has used
}

// Serves tells whether the command is a server: it holds a port, as it did at the look before, started nothing since, and
// next to nothing was computed in between. A test run with a server of its own holds a port too, but works: itself, or by
// short processes one after the other, which only a new one tells of.
func (l Load) Serves(before Load) bool {
	if !l.Port || !before.Port {
		return false
	}
	var used time.Duration
	for pid, t := range l.cpu {
		b, was := before.cpu[pid]
		if !was {
			return false
		}
		used += max(t-b, 0)
	}
	return used < l.At.Sub(before.At)/20
}

// ShowsLoad tells whether this system shows what LoadOf reads.
func ShowsLoad() bool { return shown() != nil }

// LoadOf looks at the command that is process pid (0: not known), or whose output goes to file. ok is false
// where nothing can be told: it has ended, or this system does not show it.
func LoadOf(pid int, file string) (Load, bool) {
	if s := shown(); s != nil {
		return loadOf(s, pid, file)
	}
	return Load{}, false
}

// shower is what a system shows of its processes.
type shower interface {
	// writers are the processes whose standard output or error is file.
	writers(file string) []int
	// listening are the TCP ports that these processes listen on.
	listening(pids []int) []int
	// portRange is the range from which the system hands ports out.
	portRange() (lo, hi int)
	// all are the user's processes.
	all() []kin
}

// Commands are the children of agent that lead a group of their own, in the order in which they began: how an agent runs
// a command, on a terminal of its own (Antigravity) or on none (Copilot CLI). What serves the agent itself shares its
// group (an MCP server); the hook that asks, and what runs it, are left out.
func Commands(agent int) []int {
	if s := shown(); s != nil {
		return commandsOf(agent, os.Getpid(), s.all())
	}
	return nil
}

func commandsOf(agent, me int, all []kin) (out []int) {
	up := map[int]int{}
	for _, k := range all {
		up[k.pid] = k.parent
	}
	mine := map[int]bool{}
	for p := me; p > 1 && !mine[p]; p = up[p] {
		mine[p] = true
	}
	for _, k := range all {
		if k.parent == agent && k.group == k.pid && !mine[k.pid] {
			out = append(out, k.pid)
		}
	}
	slices.Sort(out)
	return out
}

func loadOf(s shower, pid int, file string) (l Load, ok bool) {
	lo, hi := s.portRange()
	if lo <= 0 || hi < lo {
		return l, false
	}
	from := []int{pid}
	if pid <= 0 {
		from = s.writers(file)
	}
	if len(from) == 0 {
		return l, false
	}
	kin := kinOf(from, s.all())
	if len(kin) == 0 {
		return l, false
	}
	l.At, l.cpu = time.Now(), map[int]time.Duration{}
	pids := make([]int, len(kin))
	for k, p := range kin {
		pids[k], l.cpu[p.pid] = p.pid, p.cpu
	}
	for _, p := range s.listening(pids) {
		l.Port = l.Port || p < lo || p > hi
	}
	return l, true
}

// kin is a process with the one that started it, its group and the processor time it has used.
type kin struct {
	pid, parent, group int
	cpu                time.Duration
}

// kinOf are the processes of from, of the groups they lead, and all that these started.
func kinOf(from []int, all []kin) (out []kin) {
	in, groups := map[int]bool{}, map[int]bool{}
	for _, p := range from {
		in[p] = true
	}
	for _, k := range all {
		// (One that it leads: a shell without job control shares the agent's.)
		if in[k.pid] && k.pid == k.group {
			groups[k.group] = true
		}
	}
	for more := true; more; {
		more = false
		for _, k := range all {
			if !in[k.pid] && (in[k.parent] || groups[k.group]) {
				in[k.pid], more = true, true
			}
		}
	}
	for _, k := range all {
		if in[k.pid] {
			out = append(out, k)
		}
	}
	return out
}

// --- Linux's /proc ---

// pids are the user's own processes.
func (p ProcFS) pids() (out []int) {
	es, _ := os.ReadDir(p.Dir)
	for _, e := range es {
		if pid, ok := Uint(e.Name()); ok {
			if st, err := os.Stat(filepath.Join(p.Dir, e.Name())); err == nil && ownFile(st) {
				out = append(out, int(pid))
			}
		}
	}
	return out
}

func (p ProcFS) writers(file string) (out []int) {
	if r, err := filepath.EvalSymlinks(file); err == nil {
		file = r
	}
	for _, pid := range p.pids() {
		for _, fd := range [...]string{"fd/1", "fd/2"} {
			if t, err := os.Readlink(p.file(pid, fd)); err == nil && t == file {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

func (p ProcFS) all() (all []kin) {
	for _, pid := range p.pids() {
		s, err := Head(p.file(pid, "stat"), 1024)
		b := strings.LastIndexByte(s, ')')
		if err != nil || b < 0 {
			continue
		}
		// state, parent, group; the 12th to 15th are its time in user and in system mode, and that of its children that have
		// ended, in hundredths of a second.
		if f := strings.Fields(s[b+1:]); len(f) > 14 && f[0] != "Z" {
			var n [6]int64
			for k, at := range [...]int{1, 2, 11, 12, 13, 14} {
				n[k], _ = Uint(f[at])
			}
			all = append(all, kin{pid, int(n[0]), int(n[1]), time.Duration(n[2]+n[3]+n[4]+n[5]) * 10 * time.Millisecond})
		}
	}
	return all
}

// listening looks each process up in its own network (a container has one).
func (p ProcFS) listening(pids []int) (ports []int) {
	nets := map[string]map[string]int{}
	for _, pid := range pids {
		ns, _ := os.Readlink(p.file(pid, "ns/net"))
		socks, read := nets[ns]
		if !read {
			socks = p.listeners(pid)
			nets[ns] = socks
		}
		if len(socks) == 0 {
			continue
		}
		fds, _ := os.ReadDir(p.file(pid, "fd"))
		for _, fd := range fds {
			t, _ := os.Readlink(p.file(pid, "fd/"+fd.Name()))
			if port, ok := socks[strings.TrimSuffix(strings.TrimPrefix(t, "socket:["), "]")]; ok {
				ports = append(ports, port)
			}
		}
	}
	return ports
}

// listeners are the listening sockets of a process's network by their inode, with their ports: columns 2
// (address:port in hex), 4 (state, 0A listens) and 10 (inode) of net/tcp and net/tcp6.
func (p ProcFS) listeners(pid int) map[string]int {
	out := map[string]int{}
	for _, name := range [...]string{"net/tcp", "net/tcp6"} {
		s, _ := Head(p.file(pid, name), 4<<20)
		for l := range strings.Lines(s) {
			f := strings.Fields(l)
			if len(f) < 10 || f[3] != "0A" {
				continue
			}
			if port, ok := hexPort(f[1][strings.LastIndexByte(f[1], ':')+1:]); ok {
				out[f[9]] = port
			}
		}
	}
	return out
}

func hexPort(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s) && i < 5; i++ {
		d := strings.IndexByte("0123456789ABCDEF", s[i])
		if d < 0 {
			return 0, false
		}
		n = n<<4 | d
	}
	return n, s != "" && n < 65536
}

// portRange is what sys/net/ipv4/ip_local_port_range says, "32768	60999".
func (p ProcFS) portRange() (lo, hi int) {
	s, _ := Head(filepath.Join(p.Dir, "sys/net/ipv4/ip_local_port_range"), 64)
	if f := strings.Fields(s); len(f) == 2 {
		a, _ := Uint(f[0])
		b, _ := Uint(f[1])
		return int(a), int(b)
	}
	return 0, 0
}
