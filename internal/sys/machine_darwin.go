package sys

import (
	"encoding/hex"
	"syscall"
	"unsafe"
)

// hardwareID is the number that macOS has for the Mac (gethostuuid(2)).
func hardwareID() string {
	const gethostuuid = 142
	var id [16]byte
	wait := syscall.Timespec{Sec: 1}
	//lint:ignore SA1019 nothing of the standard library asks for it
	_, _, err := syscall.Syscall(gethostuuid, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&wait)), 0)
	if err != 0 || id == [16]byte{} {
		return ""
	}
	return hex.EncodeToString(id[:])
}
