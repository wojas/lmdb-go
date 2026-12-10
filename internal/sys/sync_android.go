// MDB_FDATASYNC on Android: fsync, as C picks there (mdb.c 0.9.37 lines
// 150-151 test ANDROID, 1.0 lines 204-205 __ANDROID__); MDB_DSYNC is
// O_DSYNC, as on Linux; rlmdb os/unix.rs (fdatasync, since 47cc32a). The
// rest of the system layer is Linux's: GOOS=android builds the linux files.

package sys

import (
	"os"
	"syscall"
)

// oDSync is MDB_DSYNC (mdb.c 0.9.37 lines 456-461): O_DSYNC.
const oDSync = syscall.O_DSYNC

// Fdatasync flushes the file's data to disk (MDB_FDATASYNC): os.File.Sync,
// which is fsync(2) here, retried on EINTR.
func Fdatasync(f *os.File) error { return unwrap(f.Sync()) }

// adviseRandom is madvise(MADV_RANDOM) (MDB_NORDAHEAD); failures are
// ignored as in C.
func adviseRandom(b []byte) { _ = syscall.Madvise(b, syscall.MADV_RANDOM) }
