package host

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func answer(t *testing.T, what string) string {
	t.Helper()
	var b bytes.Buffer
	began := time.Now()
	if code := Run([]string{what}, &b); code != exitOK {
		t.Fatalf("%s ends with %d", what, code)
	}
	t.Logf("%s in %v, %d bytes", what, time.Since(began).Round(time.Millisecond), b.Len())
	return b.String()
}

// powershell is what the system's own tool says.
func powershell(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestPorts(t *testing.T) {
	exe, _ := os.Executable()
	name := base64.StdEncoding.EncodeToString([]byte(strings.TrimSuffix(filepath.Base(exe), ".exe")))
	var want []string
	for _, a := range []string{"127.0.0.1:0", "[::1]:0", "0.0.0.0:0", "[::]:0"} {
		network := "tcp4"
		if a[0] == '[' {
			network = "tcp6"
		}
		l, err := net.Listen(network, a)
		if err != nil {
			t.Logf("%s: %v", a, err)
			continue
		}
		defer l.Close()
		at := l.Addr().(*net.TCPAddr)
		want = append(want, fmt.Sprintf("L %s %d %d %s", at.IP, at.Port, os.Getpid(), name))
	}
	out := answer(t, "ports")
	if !strings.HasPrefix(out, "===SIMPLETERM_PORTS_WINDOWS===\n") {
		t.Errorf("begins with %.60q", out)
	}
	for _, l := range want {
		if !strings.Contains(out, l+"\n") {
			t.Errorf("no line %q in\n%s", l, out)
		}
	}
	// The same as the system's own list, but for what came or went between the two.
	theirs := strings.Fields(powershell(t, "Get-NetTCPConnection -State Listen | ForEach-Object { $_.LocalAddress + '|' + $_.LocalPort + '|' + $_.OwningProcess }"))
	list := func(out string) map[string]bool {
		ports := map[string]bool{}
		for _, l := range strings.Split(out, "\n")[1:] {
			if f := strings.Fields(l); len(f) >= 4 {
				ports[strings.Join(f[1:4], "|")] = true
			}
		}
		return ports
	}
	// (Asked again after it: the tests of the other packages open ports meanwhile.)
	ours, after := list(out), list(answer(t, "ports"))
	missing := 0
	for _, l := range theirs {
		if !ours[l] && !after[l] {
			t.Logf("only PowerShell has %s", l)
			missing++
		}
	}
	if missing > 2 || len(ours) > len(theirs)+2+len(want) {
		t.Errorf("%d of PowerShell's %d are missing; there are %d here", missing, len(theirs), len(ours))
	}
}

func TestStats(t *testing.T) {
	first := answer(t, "stats")
	value := func(out, key string) int64 {
		t.Helper()
		m := regexp.MustCompile("(?m)^" + regexp.QuoteMeta(key) + " (\\d+)").FindStringSubmatch(out)
		if m == nil {
			t.Errorf("no %q in\n%s", key, out)
			return 0
		}
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return n
	}
	near := func(key string, theirs string, within float64) {
		t.Helper()
		n, err := strconv.ParseFloat(theirs, 64)
		if err != nil {
			t.Errorf("%s: PowerShell says %q", key, theirs)
			return
		}
		if got := float64(value(first, key)); got < n*(1-within)-1 || got > n*(1+within)+1 {
			t.Errorf("%s is %.0f, PowerShell says %.0f", key, got, n)
		}
	}
	theirs := strings.Fields(powershell(t, "$o=Get-CimInstance Win32_OperatingSystem;$o.Version;$o.TotalVisibleMemorySize;$o.FreePhysicalMemory;"+
		"[long]((Get-Date)-$o.LastBootUpTime).TotalSeconds;$d=Get-CimInstance Win32_LogicalDisk -Filter 'DriveType=3'|Select-Object -First 1;$d.DeviceID;$d.Size;$d.FreeSpace;"+
		"[int]$env:NUMBER_OF_PROCESSORS"))
	if len(theirs) != 8 {
		t.Fatalf("PowerShell says %q", theirs)
	}
	if !strings.Contains(first, "\nversion "+theirs[0]+"\n") {
		t.Errorf("no version %s in\n%s", theirs[0], first)
	}
	near("total_kb", theirs[1], 0)
	near("free_kb", theirs[2], 0.3)
	near("uptime_s", theirs[3], 0.02)
	near("disk "+theirs[4], theirs[5], 0)
	caption := regexp.MustCompile("(?m)^caption (\\S+)$").FindStringSubmatch(first)
	if caption == nil {
		t.Errorf("no caption in\n%s", first)
	} else if name, _ := base64.StdEncoding.DecodeString(caption[1]); !strings.HasPrefix(string(name), "Windows ") {
		t.Errorf("the system is %q", name)
	}
	if n := strings.Count(first, "\ncpu "); strconv.Itoa(n-1) != theirs[7] {
		t.Errorf("%d processors, not %s", n-1, theirs[7])
	}
	for _, key := range []string{"available", "modified", "standby", "swap_total_mb", "swap_used_mb"} {
		value(first, key)
	}

	// A processor that is kept busy is so in the numbers.
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	time.Sleep(700 * time.Millisecond)
	second := answer(t, "stats")
	close(stop)
	sample := func(out string) (idle, clock int64) {
		_, err := fmt.Sscanf(out[strings.Index(out, "cpu _Total ")+len("cpu _Total "):], "%d %d", &idle, &clock)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	i1, c1 := sample(first)
	i2, c2 := sample(second)
	busy := 1 - float64(i2-i1)/float64(c2-c1)
	t.Logf("%.0f %% busy", busy*100)
	if n, _ := strconv.ParseFloat(theirs[7], 64); busy < 0.5/n || busy > 1.05 {
		t.Errorf("%.2f busy with one of %s processors at work", busy, theirs[7])
	}
}

// Both ways to the memory's lists say the same.
func TestMemoryLists(t *testing.T) {
	began := time.Now()
	modified, standby, ok := memoryLists()
	quick := time.Since(began)
	began = time.Now()
	m, s, has := memoryCounters()
	t.Logf("asked: %v in %v; counted: %v in %v", ok, quick, has, time.Since(began))
	if !has {
		t.Fatal("no counters")
	}
	if !ok {
		t.Skip("not an administrator")
	}
	t.Logf("modified %d and %d, standby %d and %d (MB)", modified>>20, m>>20, standby>>20, s>>20)
	near := func(a, b, within uint64) bool { return max(a, b)-min(a, b) <= within }
	if !near(standby, s, s/10+64<<20) || !near(modified, m, m/2+256<<20) {
		t.Error("they differ")
	}
}
