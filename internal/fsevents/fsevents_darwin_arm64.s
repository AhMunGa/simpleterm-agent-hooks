#include "textflag.h"

// See doc.go. What C calls or is called through keeps to C's rules and touches nothing of Go's.

TEXT dlopen<>(SB),NOSPLIT,$0-0
	JMP	st_dlopen(SB)
GLOBL	·dlopenAddr(SB), RODATA, $8
DATA	·dlopenAddr(SB)/8, $dlopen<>(SB)

TEXT dlsym<>(SB),NOSPLIT,$0-0
	JMP	st_dlsym(SB)
GLOBL	·dlsymAddr(SB), RODATA, $8
DATA	·dlsymAddr(SB)/8, $dlsym<>(SB)

GLOBL	·createAddr(SB), RODATA, $8
DATA	·createAddr(SB)/8, $create<>(SB)

GLOBL	·heardAddr(SB), RODATA, $8
DATA	·heardAddr(SB)/8, $heard<>(SB)

// create is FSEventStreamCreate with a latency of 1/16 s: changes that close together come as one.
TEXT create<>(SB),NOSPLIT|NOFRAME,$0-0
	MOVD	·createFn(SB), R9
	FMOVD	$0.0625, F0
	JMP	(R9)

// heard is the FSEventStreamCallback (stream, info, number, paths, flags, ids), on a thread of the
// system's. info is its end of the socket: it writes a batch there and waits for one byte.
TEXT heard<>(SB),NOSPLIT|NOFRAME,$0-0
	SUB	$48, RSP
	MOVD	R30, 24(RSP)
	MOVD	R1, 32(RSP)
	MOVD	R2, 0(RSP)
	MOVD	R3, 8(RSP)
	MOVD	R4, 16(RSP)
	MOVD	R1, R0
	MOVD	RSP, R1
	MOVD	$24, R2
	BL	st_write(SB)
	CMP	$24, R0
	BNE	done
	MOVD	32(RSP), R0
	MOVD	RSP, R1
	MOVD	$1, R2
	BL	st_read(SB)
done:
	MOVD	24(RSP), R30
	ADD	$48, RSP
	RET
