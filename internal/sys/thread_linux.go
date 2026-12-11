// ThreadID on Linux and Android (GOOS=android builds the linux files):
// gettid(2).

package sys

import "golang.org/x/sys/unix"

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) { return uint64(unix.Gettid()), true }
