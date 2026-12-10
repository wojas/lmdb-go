// Whether the process runs privileged, on Linux and Android: AT_SECURE in
// the auxiliary vector, what glibc's secure_getenv checks (setuid, setgid,
// file capabilities, an LSM's say). See secureenv.go.

package sys

import (
	"os"

	"golang.org/x/sys/unix"
)

// atSecure is AT_SECURE, the auxiliary vector's entry the kernel sets for
// a process that runs with privileges its user does not have.
const atSecure = 23

// RunsPrivileged reports whether the process runs with privileges its user
// does not have (see secureenv.go). It reads the auxiliary vector Go kept
// from the process's start (unix.Auxv); where that cannot be had, it
// compares the real and effective ids, which catches setuid and setgid.
func RunsPrivileged() bool {
	vec, err := unix.Auxv()
	if err != nil {
		return os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid()
	}
	for _, kv := range vec {
		if kv[0] == atSecure {
			return kv[1] != 0
		}
	}
	return false
}
