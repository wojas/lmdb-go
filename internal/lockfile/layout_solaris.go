// The lock-file platform of illumos and Solaris C builds (the solaris
// build constraint covers illumos): MDB_USE_POSIX_MUTEX with robust
// mutexes, as on Linux, C's default for a system it has no other choice
// for (mdb.c 0.9.37 lines 169 and 297-316, 1.0 lines 233 and 363-385);
// rlmdb format/lockfile.rs since 5f60625.

package lockfile

// hostPlatform: the mutexes' size and alignment come from the C library
// through cgo (shared_cgo.go): pthread_mutex_t is 24 bytes, 8-byte
// aligned. pid_t is 4 bytes, and pthread_t is an unsigned int, 4 bytes,
// which MDB_lock_desc encodes in version 2's mti_format.
var hostPlatform = platform{
	mutexSize:   mutexSize,
	mutexAlign:  mutexAlign,
	pidSize:     4,
	pthreadSize: 4,
}

const (
	// ReaderTID is the offset of mr_tid (pthread_t) in a reader slot: right
	// after the int pid, since pthread_t is an unsigned int here.
	ReaderTID = 12
	// ReaderTIDSize is the size of mr_tid: 4 (pthread_t).
	ReaderTIDSize = 4
)
