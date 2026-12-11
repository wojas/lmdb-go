// ThreadID on DragonFly: lwp_gettid(2), by its system call number.

package sys

import "golang.org/x/sys/unix"

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) {
	r, _, errno := unix.RawSyscall(unix.SYS_LWP_GETTID, 0, 0, 0)
	return uint64(r), errno == 0
}
