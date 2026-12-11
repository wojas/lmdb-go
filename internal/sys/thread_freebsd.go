// ThreadID on FreeBSD: thr_self(2), by its system call number (neither
// package syscall nor golang.org/x/sys/unix wraps it).

package sys

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) {
	var tid int64 // long
	// unsafe: thr_self writes a long through the pointer, which is live
	// for the call.
	if _, _, errno := unix.Syscall(unix.SYS_THR_SELF, uintptr(unsafe.Pointer(&tid)), 0, 0); errno != 0 {
		return 0, false
	}
	return uint64(tid), true
}
