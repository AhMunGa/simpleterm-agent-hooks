#include "textflag.h"

// See doc.go. What C calls or is called through keeps to C's rules and touches nothing of Go's.
// This file is built, and has not been run.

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
	MOVQ	·createFn(SB), AX
	MOVSD	$0.0625, X0
	JMP	AX

// heard is the FSEventStreamCallback (stream, info, number, paths, flags, ids), on a thread of the
// system's. info is its end of the socket: it writes a batch there and waits for one byte.
TEXT heard<>(SB),NOSPLIT|NOFRAME,$0-0
	SUBQ	$40, SP
	MOVQ	SI, 24(SP)
	MOVQ	DX, 0(SP)
	MOVQ	CX, 8(SP)
	MOVQ	R8, 16(SP)
	MOVQ	SI, DI
	MOVQ	SP, SI
	MOVQ	$24, DX
	CALL	st_write(SB)
	CMPQ	AX, $24
	JNE	done
	MOVQ	24(SP), DI
	MOVQ	SP, SI
	MOVQ	$1, DX
	CALL	st_read(SB)
done:
	ADDQ	$40, SP
	RET
