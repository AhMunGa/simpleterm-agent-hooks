package host

import (
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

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

	privilegeValue   = advapi32.NewProc("LookupPrivilegeValueW")
	adjustPrivileges = advapi32.NewProc("AdjustTokenPrivileges")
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
	if modified, standby, ok := memoryLists(); ok {
		say("modified %d", modified)
		say("standby %d", standby)
	} else if modified, standby, ok := memoryCounters(); ok {
		say("modified %d", modified)
		say("standby %d", standby)
	}
	if total, used, ok := pageFiles(); ok {
		say("swap_total_mb %d", total>>20)
		say("swap_used_mb %d", used>>20)
	}
}

// memoryLists asks the kernel for the lists of pages, at no cost. It tells an administrator, as whom
// sshd runs the commands of one, once the process says that it wants to know.
func memoryLists() (modified, standby uint64, ok bool) {
	const (
		memoryList = 80 // SystemMemoryListInformation
		page       = 4096
		enabled    = 2
	)
	var token syscall.Token
	self, _ := syscall.GetCurrentProcess()
	if syscall.OpenProcessToken(self, syscall.TOKEN_ADJUST_PRIVILEGES|syscall.TOKEN_QUERY, &token) != nil {
		return 0, 0, false
	}
	defer token.Close()
	var p struct {
		count      uint32
		id         [2]uint32
		attributes uint32
	}
	name, _ := syscall.UTF16PtrFromString("SeProfileSingleProcessPrivilege")
	if r, _, _ := privilegeValue.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&p.id))); r == 0 {
		return 0, 0, false
	}
	p.count, p.attributes = 1, enabled
	_, _, _ = adjustPrivileges.Call(uintptr(token), 0, uintptr(unsafe.Pointer(&p)), 0, 0, 0)
	// Pages that are zeroed, free, modified, modified and not to be written, bad; then those on
	// standby by their eight priorities, and more.
	var l [22]uintptr
	if r, _, _ := querySystem.Call(memoryList, uintptr(unsafe.Pointer(&l[0])), unsafe.Sizeof(l), 0); r != 0 {
		return 0, 0, false
	}
	for _, n := range l[5:13] {
		standby += uint64(n) * page
	}
	return uint64(l[2]+l[3]) * page, standby, standby > 0
}

// memoryCounters is the same for everybody else, by the performance counters.
func memoryCounters() (modified, standby uint64, ok bool) {
	c := counters("Modified Page List Bytes", "Standby Cache Normal Priority Bytes",
		"Standby Cache Reserve Bytes", "Standby Cache Core Bytes")
	if len(c) != 4 {
		return 0, 0, false
	}
	return uint64(c[0]), uint64(c[1] + c[2] + c[3]), true
}

// counters reads performance counters of the memory by their English names; none when one is missing.
// It asks for that one object: the usual library (PDH) loads every provider of counters there is first,
// which takes 0.6 seconds of a processor.
func counters(names ...string) []int64 {
	const (
		performanceData = syscall.Handle(0x80000004) // HKEY_PERFORMANCE_DATA
		memoryObject    = "4"
		moreData        = syscall.Errno(234)
	)
	index := counterIndex(names)
	if len(index) != len(names) {
		return nil
	}
	object, _ := syscall.UTF16PtrFromString(memoryObject)
	defer syscall.RegCloseKey(performanceData)
	var b []byte
	for size := uint32(16 << 10); ; size *= 2 {
		b = make([]byte, size)
		n := size
		err := syscall.RegQueryValueEx(performanceData, object, nil, nil, &b[0], &n)
		if err == nil {
			b = b[:n]
			break
		}
		if err != moreData || size > 4<<20 {
			return nil
		}
	}
	return parseCounters(b, 4, index)
}

// parseCounters finds the values of the counters with these title indexes in a PERF_DATA_BLOCK, in the
// object with that one.
func parseCounters(b []byte, object uint32, index []uint32) []int64 {
	at := func(b []byte, i int) uint32 {
		if i < 0 || i+4 > len(b) {
			return 0
		}
		return binary.LittleEndian.Uint32(b[i:])
	}
	if len(b) < 32 || string(b[:8]) != "P\x00E\x00R\x00F\x00" {
		return nil
	}
	b = b[min(int(at(b, 24)), len(b)):]
	for n := at(b, 0); n > 0 && int(n) <= len(b); b, n = b[n:], at(b[n:], 0) {
		if at(b, 12) != object {
			continue
		}
		values := map[uint32]int64{}
		block := int(at(b, 4))
		for d, left := int(at(b, 8)), at(b, 32); left > 0 && d < block; left-- {
			if v := block + int(at(b, d+36)); at(b, d+32) == 8 && v+8 <= len(b) {
				values[at(b, d+4)] = int64(binary.LittleEndian.Uint64(b[v:]))
			}
			size := int(at(b, d))
			if size == 0 {
				break
			}
			d += size
		}
		var got []int64
		for _, i := range index {
			v, has := values[i]
			if !has {
				return nil
			}
			got = append(got, v)
		}
		return got
	}
	return nil
}

// counterIndex are the title indexes of counters by their English names, which Windows keeps in every
// language: a list of index and name in turn.
func counterIndex(names []string) []uint32 {
	var key syscall.Handle
	path, _ := syscall.UTF16PtrFromString(`SOFTWARE\Microsoft\Windows NT\CurrentVersion\Perflib\009`)
	value, _ := syscall.UTF16PtrFromString("Counter")
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, path, 0, syscall.KEY_READ, &key) != nil {
		return nil
	}
	defer syscall.RegCloseKey(key)
	var size uint32
	if syscall.RegQueryValueEx(key, value, nil, nil, nil, &size) != nil || size < 4 || size > 16<<20 {
		return nil
	}
	b := make([]uint16, size/2)
	if syscall.RegQueryValueEx(key, value, nil, nil, (*byte)(unsafe.Pointer(&b[0])), &size) != nil {
		return nil
	}
	index := make([]uint32, len(names))
	found := 0
	for words := b; found < len(names); {
		number, rest := cut(words)
		name, rest := cut(rest)
		if len(number) == 0 || len(name) == 0 {
			return nil
		}
		words = rest
		for i, n := range names {
			if index[i] == 0 && len(name) == len(n) && syscall.UTF16ToString(name) == n {
				v, _ := strconv.ParseUint(syscall.UTF16ToString(number), 10, 32)
				index[i] = uint32(v)
				found++
			}
		}
	}
	return index
}

// cut is the text before the next NUL, and what follows it.
func cut(u []uint16) (text, rest []uint16) {
	for i, c := range u {
		if c == 0 {
			return u[:i], u[i+1:]
		}
	}
	return nil, nil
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
