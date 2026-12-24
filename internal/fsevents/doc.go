// Package fsevents hears every change below a folder of a Mac, as Finder and Time Machine do: with
// FSEvents, one stream for the folder however much is in it. simpleterm-hook watch is the only user.
// On other systems the package is empty.
//
// # Why not cgo
//
// The program is built for every system on one machine, without a C compiler, and the same commit
// gives the same files anywhere (scripts/build-release.sh, CGO_ENABLED=0). cgo would end that for a
// single call. kqueue needs no C, but takes an open file for every file it hears.
//
// # Whose way this is
//
// The standard library's own: crypto/x509/internal/macos calls Security.framework like this, and
// golang.org/x/sys/unix all of libSystem.
//
//   - //go:cgo_import_dynamic has the linker import a C function by name. That needs no cgo.
//   - A line of assembly for each gives Go its address, and syscall.syscall6 calls that on a stack
//     large enough for C, with the scheduler told that the thread may be away for long.
//   - CoreServices is opened with dlopen when a stream is, not named to the linker: every hook would
//     load it otherwise.
//
// Two things are not in those packages, because nobody there needed them:
//
//   - FSEventStreamCreate takes a floating point number, which has registers of its own that syscall6
//     does not fill. The assembly named create sets it and goes on to the function.
//   - FSEvents calls back, on a thread of the system's that Go knows nothing of. No Go code may run
//     there. The callback is the assembly named heard: it writes the three numbers it was given to a
//     socket and waits for one byte. A goroutine reads them, copies the paths out of C's memory and
//     sends that byte. The memory is C's only until the callback returns, hence the wait, and hence
//     a stream that closes waits for a copy under way before its socket does (next).
//
// A signal that comes to such a thread would end the program. The system blocks all of them there but
// those a fault of the thread's own raises, and the socket is set to raise no SIGPIPE.
//
// # When Go is updated
//
//   - It does not build: the compiler no longer takes cgo_import_dynamic outside the standard library,
//     or the linker no longer gives out syscall.syscall6 (go.dev/issue/67401 has the list of names that
//     stay). See how golang.org/x/sys/unix does it then.
//   - go test ./internal/fsevents on a Mac hears real changes, also while signals and child processes
//     come and go. It is the test that matters: scripts/mac-check.sh runs it, and no release goes out
//     without that.
//   - The assembly keeps to C's calling convention, which Go does not change. It uses no register Go
//     reserves on a thread of Go's, and Go's stack in no place.
//
// # When something goes wrong
//
// Open gives an error, or the watch program ends. No hook uses this package. The app then looks at
// the repository at its beat, as on a server without the program.
//
// The arm64 code runs in that test. The amd64 code is built, and has not been run: we have no Mac
// with an Intel processor.
package fsevents
