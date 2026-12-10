// Whether the process runs privileged, on the other Unix systems (illumos,
// Solaris, AIX): its real and effective ids differ, as rlmdb asks there.
// See secureenv.go.

//go:build unix && !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package sys

import "os"

// RunsPrivileged reports whether the process runs with privileges its user
// does not have (see secureenv.go): setuid or setgid.
func RunsPrivileged() bool {
	return os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid()
}
