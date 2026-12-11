// ThreadID on Windows: GetCurrentThreadId.

package sys

import "golang.org/x/sys/windows"

// ThreadID returns the id of the calling OS thread (see thread.go); ok is
// false where there is none to read.
func ThreadID() (id uint64, ok bool) { return uint64(windows.GetCurrentThreadId()), true }
