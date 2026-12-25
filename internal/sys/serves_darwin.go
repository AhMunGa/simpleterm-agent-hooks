package sys

import (
	"strconv"
	"strings"
	"syscall"
	"time"
)

func shown() shower { return macOS{} }

type macOS struct{}

const lsof = "/usr/sbin/lsof"

// writers: lsof lists the processes that have the file open; those that write it as their output are the
// command's (whoever follows the file reads it).
func (macOS) writers(file string) (out []int) {
	s, _ := Output(5*time.Second, lsof, "-nP", "-w", "-F", "pfa", "--", file)
	pid, std := 0, false
	for l := range strings.Lines(s) {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		switch v := l[1:]; l[0] {
		case 'p':
			n, _ := Uint(v)
			pid = int(n)
		case 'f':
			std = v == "1" || v == "2"
		case 'a':
			if std && (v == "w" || v == "u") && pid > 0 && (len(out) == 0 || out[len(out)-1] != pid) {
				out = append(out, pid)
			}
		}
	}
	return out
}

func (macOS) all() (all []kin) {
	s, err := Output(3*time.Second, "/bin/ps", "-Ao", "pid=,ppid=,pgid=,time=")
	if err != nil {
		return nil
	}
	for l := range strings.Lines(s) {
		if f := strings.Fields(l); len(f) == 4 {
			pid, _ := Uint(f[0])
			parent, _ := Uint(f[1])
			group, _ := Uint(f[2])
			all = append(all, kin{int(pid), int(parent), int(group), cpuTime(f[3])})
		}
	}
	return all
}

// cpuTime reads ps's "12:34.56": minutes and seconds.
func cpuTime(s string) time.Duration {
	m, sec, _ := strings.Cut(s, ":")
	whole, part, _ := strings.Cut(sec, ".")
	a, _ := Uint(m)
	b, _ := Uint(whole)
	c, _ := Uint(part)
	return time.Duration(a)*time.Minute + time.Duration(b)*time.Second + time.Duration(c)*10*time.Millisecond
}

func (macOS) listening(pids []int) (ports []int) {
	ids := make([]string, len(pids))
	for k, p := range pids {
		ids[k] = strconv.Itoa(p)
	}
	s, _ := Output(5*time.Second, lsof, "-nP", "-w", "-a", "-p", strings.Join(ids, ","), "-iTCP", "-sTCP:LISTEN", "-F", "n")
	for l := range strings.Lines(s) {
		// n*:3000, n127.0.0.1:3000, n[::1]:3000
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "n") {
			if p, ok := Uint(l[strings.LastIndexByte(l, ':')+1:]); ok {
				ports = append(ports, int(p))
			}
		}
	}
	return ports
}

func (macOS) portRange() (lo, hi int) {
	a, err := syscall.SysctlUint32("net.inet.ip.portrange.first")
	b, err2 := syscall.SysctlUint32("net.inet.ip.portrange.last")
	if err != nil || err2 != nil {
		return 0, 0
	}
	return int(a), int(b)
}
