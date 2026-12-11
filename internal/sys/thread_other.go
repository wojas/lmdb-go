// ThreadID where it is not read: OpenBSD (whose system calls go through
// libc, which has no call for it in golang.org/x/sys/unix), illumos and
// Solaris. Without a lock file (whose C library names the thread there)
// the engine's thread checks are then off: a second write transaction on
// one thread waits for ever, as in C.

//go:build !linux && !freebsd && !netbsd && !dragonfly && !darwin && !windows

package sys

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) { return 0, false }
