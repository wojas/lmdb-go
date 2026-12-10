// Whether the process runs privileged, on macOS and the BSDs: issetugid,
// as rlmdb asks there (through libSystem's stubs on macOS, so also without
// cgo). See secureenv.go.

//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package sys

import "golang.org/x/sys/unix"

// RunsPrivileged reports whether the process runs with privileges its user
// does not have (see secureenv.go): issetugid.
func RunsPrivileged() bool { return unix.Issetugid() }
