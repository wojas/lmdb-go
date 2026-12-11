// ThreadID on macOS and iOS (GOOS=ios builds the darwin files): the
// thread_selfid system call, through libSystem's syscall() as package
// syscall makes every call there, with and without cgo. Its ids are
// unique for the system's uptime (pthread_threadid_np returns the same).

package sys

import "golang.org/x/sys/unix"

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) {
	r, _, errno := unix.Syscall(unix.SYS_THREAD_SELFID, 0, 0, 0)
	return uint64(r), errno == 0 && r != 0
}
