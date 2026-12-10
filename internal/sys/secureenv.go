// Environment variables with secure_getenv semantics: rlmdb os/mod.rs
// (secure_var, runs_privileged; rlmdb 74817b2). Not in mdb.c, which reads
// no environment variables.
//
// The port's own variables (RLMDB_FEATURES, RLMDB_DEFAULT_FORMAT,
// RLMDB_IGNORE_ENV) change what a process writes, so a process that runs
// with privileges its user does not have (setuid or setgid, file
// capabilities) reads none of them: whoever starts it must not steer it
// through them. Which processes those are is the system's answer, as
// glibc's secure_getenv and rlmdb ask it: AT_SECURE in the auxiliary
// vector on Linux and Android (privileged_linux.go), issetugid on macOS
// and the BSDs (privileged_bsd.go), real and effective ids elsewhere on
// Unix (privileged_other.go); Windows has no such processes
// (privileged_windows.go). None of them needs cgo.

package sys

import "os"

// SecureGetenv is os.LookupEnv with secure_getenv semantics: nothing in a
// process that runs with privileges its user does not have (RunsPrivileged).
func SecureGetenv(name string) (string, bool) {
	if RunsPrivileged() {
		return "", false
	}
	return os.LookupEnv(name)
}
