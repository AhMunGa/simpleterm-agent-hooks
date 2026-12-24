package host

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var getTCPTable = syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// ports writes a line "L <address> <port> <pid> <program>" for each socket that listens.
func ports(w io.Writer) bool {
	four, ok4 := listeners(syscall.AF_INET)
	six, ok6 := listeners(syscall.AF_INET6)
	if !ok4 && !ok6 {
		return false
	}
	names := programs()
	_, _ = fmt.Fprintln(w, "===SIMPLETERM_PORTS_WINDOWS===")
	for _, l := range append(four, six...) {
		_, _ = fmt.Fprintln(w, strings.TrimSpace(fmt.Sprintf("L %s %d %d %s", l.addr, l.port, l.pid, word(names[l.pid]))))
	}
	return true
}

type listener struct {
	addr netip.Addr
	port uint16
	pid  uint32
}

// listeners reads the system's table of sockets that listen, with their processes.
func listeners(family uint32) ([]listener, bool) {
	const (
		ownerPIDListener  = 3 // TCP_TABLE_OWNER_PID_LISTENER
		insufficientSpace = 122
	)
	size := uint32(16 << 10)
	for range 5 { // it may grow between two calls
		b := make([]byte, size)
		r, _, _ := getTCPTable.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 0,
			uintptr(family), ownerPIDListener, 0)
		switch r {
		case 0:
			return parseTable(b[:min(int(size), len(b))], family == syscall.AF_INET6), true
		case insufficientSpace:
			size += 4 << 10
		default:
			return nil, false
		}
	}
	return nil, false
}

// parseTable reads MIB_TCPTABLE_OWNER_PID or, six, MIB_TCP6TABLE_OWNER_PID.
func parseTable(b []byte, six bool) []listener {
	if len(b) < 4 {
		return nil
	}
	le := binary.LittleEndian
	n, b := int(le.Uint32(b)), b[4:]
	size := 24 // state, address, port, remote address, remote port, process
	if six {
		size = 56 // address, zone, port, remote address, zone, port, state, process
	}
	var ls []listener
	for ; n > 0 && len(b) >= size; n, b = n-1, b[size:] {
		l := listener{pid: le.Uint32(b[size-4:])}
		if six {
			l.addr = netip.AddrFrom16([16]byte(b[:16]))
			if zone := le.Uint32(b[16:]); zone != 0 {
				l.addr = l.addr.WithZone(strconv.Itoa(int(zone)))
			}
			l.port = binary.BigEndian.Uint16(b[20:])
		} else {
			l.addr = netip.AddrFrom4([4]byte(b[4:8]))
			l.port = binary.BigEndian.Uint16(b[8:])
		}
		ls = append(ls, l)
	}
	return ls
}

// programs are the names of the running programs by process, without .exe as PowerShell has them.
func programs() map[uint32]string {
	names := map[uint32]string{}
	h, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return names
	}
	defer syscall.CloseHandle(h)
	e := syscall.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(h, &e); err == nil; err = syscall.Process32Next(h, &e) {
		name := syscall.UTF16ToString(e.ExeFile[:])
		if n := len(name) - len(".exe"); n > 0 && strings.EqualFold(name[n:], ".exe") {
			name = name[:n]
		}
		names[e.ProcessID] = name
	}
	return names
}
