//go:build !android

// MDB_FDATASYNC on Linux: fdatasync(2); MDB_DSYNC is O_DSYNC. Android, which
// builds the linux files too, has its own (sync_android.go).

package sys

import (
	"os"
	"syscall"
)

// oDSync is MDB_DSYNC (mdb.c 0.9.37 lines 456-461): O_DSYNC.
const oDSync = syscall.O_DSYNC

// Fdatasync flushes the file's data to disk (MDB_FDATASYNC).
func Fdatasync(f *os.File) error {
	for {
		err := syscall.Fdatasync(int(f.Fd()))
		if err != syscall.EINTR {
			return err
		}
	}
}

// adviseRandom is madvise(MADV_RANDOM) (MDB_NORDAHEAD); failures are
// ignored as in C.
func adviseRandom(b []byte) { _ = syscall.Madvise(b, syscall.MADV_RANDOM) }
