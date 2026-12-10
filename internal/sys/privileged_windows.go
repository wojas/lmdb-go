// Whether the process runs privileged, on Windows: never, Windows has no
// setuid processes (rlmdb runs_privileged). See secureenv.go.

package sys

// RunsPrivileged reports whether the process runs with privileges its user
// does not have (see secureenv.go): never on Windows.
func RunsPrivileged() bool { return false }
