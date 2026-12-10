// MDB_WRITEMAP on an open for writing on OpenBSD: refused (see
// writemap.go). rlmdb os/mod.rs check_write_map.

package sys

import "syscall"

// CheckWriteMap reports whether MDB_WRITEMAP may be used for an open for
// writing: on OpenBSD, which keeps a file's maps apart from its
// descriptors, it may not (ENOTSUP), until the port implements a writable
// map.
func CheckWriteMap() error { return syscall.ENOTSUP }
