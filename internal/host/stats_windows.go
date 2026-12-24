package host

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")
	pdh      = syscall.NewLazyDLL("pdh.dll")

	memoryStatus = kernel32.NewProc("GlobalMemoryStatusEx")
	tickCount    = kernel32.NewProc("GetTickCount64")
	driveStrings = kernel32.NewProc("GetLogicalDriveStringsW")
	driveType    = kernel32.NewProc("GetDriveTypeW")
	volumeInfo   = kernel32.NewProc("GetVolumeInformationW")
	freeSpace    = kernel32.NewProc("GetDiskFreeSpaceExW")
	groupCount   = kernel32.NewProc("GetActiveProcessorGroupCount")

	osVersion     = ntdll.NewProc("RtlGetVersion")
	querySystem   = ntdll.NewProc("NtQuerySystemInformation")
	querySystemEx = ntdll.NewProc("NtQuerySystemInformationEx")

	openQuery  = pdh.NewProc("PdhOpenQueryW")
	addCounter = pdh.NewProc("PdhAddEnglishCounterW")
	collect    = pdh.NewProc("PdhCollectQueryData")
	rawValue   = pdh.NewProc("PdhGetRawCounterValue")
	closeQuery = pdh.NewProc("PdhCloseQuery")
)

// stats writes four parts: the system, its fixed drives, its processors and its memory.
func stats(w io.Writer) bool {
	say := func(f string, a ...any) { _, _ = fmt.Fprintln(w, strings.TrimSpace(fmt.Sprintf(f, a...))) }
	say("===SIMPLETERM_WIN_OS===")
	system(say)
	say("===SIMPLETERM_WIN_DISK===")
	drives(say)
	say("===SIMPLETERM_WIN_CPU===")
	ok := processors(say)
	say("===SIMPLETERM_WIN_MEM===")
	memory(say)
	return ok
}

type teller func(f string, a ...any)

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	length, load                              uint32
	total, free, totalPage, freePage          uint64
	totalVirtual, freeVirtual, freeExtVirtual uint64
}

func physical() (total, free uint64) {
	m := memoryStatusEx{}
	m.length = uint32(unsafe.Sizeof(m))
	if r, _, _ := memoryStatus.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0
	}
	return m.total, m.free
}

func system(say teller) {
	var v struct {
		size, major, minor, build, platform uint32
		pack                                [128]uint16
	}
	v.size = uint32(unsafe.Sizeof(v))
	if r, _, _ := osVersion.Call(uintptr(unsafe.Pointer(&v))); r == 0 {
		if name := productName(); name != "" {
			// The registry of Windows 11 still says 10.
			if v.build >= 22000 {
				name = strings.Replace(name, "Windows 10", "Windows 11", 1)
			}
			say("caption %s", word(name))
		}
		say("version %d.%d.%d", v.major, v.minor, v.build)
	}
	if total, free := physical(); total > 0 {
		say("total_kb %d", total/1024)
		say("free_kb %d", free/1024)
	}
	if ms, _, _ := tickCount.Call(); ms > 0 {
		say("uptime_s %d", uint64(ms)/1000)
	}
}

func productName() string {
	var key syscall.Handle
	path, _ := syscall.UTF16PtrFromString(`SOFTWARE\Microsoft\Windows NT\CurrentVersion`)
	name, _ := syscall.UTF16PtrFromString("ProductName")
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, path, 0, syscall.KEY_READ, &key) != nil {
		return ""
	}
	defer syscall.RegCloseKey(key)
	var b [256]uint16
	var kind uint32
	size := uint32(len(b) * 2)
	if syscall.RegQueryValueEx(key, name, nil, &kind, (*byte)(unsafe.Pointer(&b[0])), &size) != nil || kind != syscall.REG_SZ {
		return ""
	}
	return syscall.UTF16ToString(b[:])
}

func drives(say teller) {
	const fixed = 3
	var b [512]uint16
	n, _, _ := driveStrings.Call(uintptr(len(b)), uintptr(unsafe.Pointer(&b[0])))
	for _, root := range strings.Split(strings.TrimRight(string(runes(b[:min(int(n), len(b))])), "\x00"), "\x00") {
		p, err := syscall.UTF16PtrFromString(root)
		if err != nil || len(root) < 2 {
			continue
		}
		if t, _, _ := driveType.Call(uintptr(unsafe.Pointer(p))); t != fixed {
			continue
		}
		var size, free uint64
		if r, _, _ := freeSpace.Call(uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&free))); r == 0 {
			continue
		}
		var label [261]uint16
		_, _, _ = volumeInfo.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&label[0])), uintptr(len(label)), 0, 0, 0, 0, 0)
		say("disk %s %d %d %s", root[:2], size, free, word(syscall.UTF16ToString(label[:])))
	}
}

// runes are a drive's root names, letters of ASCII.
func runes(u []uint16) []rune {
	r := make([]rune, len(u))
	for i, c := range u {
		r[i] = rune(c)
	}
	return r
}

// processors writes "cpu <group>,<number> <idle> <clock>" for each, both in 100 ns, and their mean as
// _Total: what the counter "% Processor Time" is made of.
func processors(say teller) bool {
	const (
		performance = 8 // SystemProcessorPerformanceInformation
		size        = 48
		most        = 64 // processors of a group
	)
	groups := uint16(1)
	if n, _, _ := groupCount.Call(); n > 0 {
		groups = uint16(n)
	}
	var sum, count int64
	var rows []string
	var now syscall.Filetime
	syscall.GetSystemTimeAsFileTime(&now)
	clock := int64(now.HighDateTime)<<32 | int64(now.LowDateTime)
	for g := range groups {
		var b [size * most]byte
		var n uint32
		r, _, _ := querySystemEx.Call(performance, uintptr(unsafe.Pointer(&g)), 2, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n)))
		if r != 0 && g == 0 {
			r, _, _ = querySystem.Call(performance, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n)))
		}
		if r != 0 {
			continue
		}
		for i := 0; i < int(n)/size; i++ {
			idle := int64(binary.LittleEndian.Uint64(b[i*size:]))
			rows = append(rows, fmt.Sprintf("cpu %d,%d %d %d", g, i, idle, clock))
			sum, count = sum+idle, count+1
		}
	}
	if count == 0 {
		return false
	}
	for _, r := range rows {
		say("%s", r)
	}
	say("cpu _Total %d %d", sum/count, clock)
	return true
}

func memory(say teller) {
	if _, free := physical(); free > 0 {
		say("available %d", free)
	}
	c := counters(
		`\Memory\Modified Page List Bytes`, `\Memory\Standby Cache Normal Priority Bytes`,
		`\Memory\Standby Cache Reserve Bytes`, `\Memory\Standby Cache Core Bytes`,
	)
	if len(c) == 4 {
		say("modified %d", c[0])
		say("standby %d", c[1]+c[2]+c[3])
	}
	if total, used, ok := pageFiles(); ok {
		say("swap_total_mb %d", total>>20)
		say("swap_used_mb %d", used>>20)
	}
}

// counters reads performance counters by their English names; none when one is missing.
func counters(names ...string) []int64 {
	var q syscall.Handle
	if r, _, _ := openQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		return nil
	}
	defer func() { _, _, _ = closeQuery.Call(uintptr(q)) }()
	hs := make([]syscall.Handle, len(names))
	for i, n := range names {
		p, _ := syscall.UTF16PtrFromString(n)
		if r, _, _ := addCounter.Call(uintptr(q), uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&hs[i]))); r != 0 {
			return nil
		}
	}
	if r, _, _ := collect.Call(uintptr(q)); r != 0 {
		return nil
	}
	values := make([]int64, len(names))
	for i, h := range hs {
		// PDH_RAW_COUNTER
		var v struct {
			status        uint32
			time          syscall.Filetime
			_             uint32
			first, second int64
			multi, _      uint32
		}
		if r, _, _ := rawValue.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&v))); r != 0 || v.status > 1 {
			return nil
		}
		values[i] = v.first
	}
	return values
}

// pageFiles are the size of all page files and what is in use of them, in bytes.
func pageFiles() (total, used uint64, ok bool) {
	const (
		pageFile = 18 // SystemPageFileInformation
		page     = 4096
	)
	b := make([]byte, 4<<10)
	var n uint32
	if r, _, _ := querySystem.Call(pageFile, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n))); r != 0 || n < 16 {
		return 0, 0, false
	}
	le := binary.LittleEndian
	for b = b[:n]; len(b) >= 16; {
		next := le.Uint32(b)
		total += uint64(le.Uint32(b[4:])) * page
		used += uint64(le.Uint32(b[8:])) * page
		if next == 0 || int(next) > len(b) {
			break
		}
		b = b[next:]
	}
	return total, used, true
}
