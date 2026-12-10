// MDB_FDATASYNC on illumos and Solaris (the solaris build constraint
// covers illumos): fdatasync(2), C's default, which mdb.c changes only for
// other systems; MDB_DSYNC is O_DSYNC; rlmdb os/unix.rs (fdatasync,
// MDB_DSYNC) since 5f60625.

package sys

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// oDSync is MDB_DSYNC (mdb.c 0.9.37 lines 456-461): O_DSYNC.
const oDSync = syscall.O_DSYNC

// Fdatasync flushes the file's data to disk (MDB_FDATASYNC): fdatasync(2),
// retried on EINTR.
func Fdatasync(f *os.File) error {
	for {
		err := unix.Fdatasync(int(f.Fd()))
		if err != unix.EINTR {
			return err
		}
	}
}

// adviseRandom is madvise(MADV_RANDOM) (MDB_NORDAHEAD); failures are
// ignored as in C.
func adviseRandom(b []byte) { _ = unix.Madvise(b, unix.MADV_RANDOM) }
