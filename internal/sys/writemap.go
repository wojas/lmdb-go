// MDB_WRITEMAP on an open for writing: where it is accepted. rlmdb
// os/mod.rs (check_write_map, the module comment "MDB_WRITEMAP on
// OpenBSD: refused").
//
// The port never writes through a writable map: with MDB_WRITEMAP it
// writes pages with pwrite, as without the flag, and keeps the limits the
// flag sets through the API (no nested transactions). Where the OS has
// one page cache for a file's maps and its descriptors (Linux, macOS, the
// other BSDs, Windows) that is safe next to a C process that does write
// through its map. OpenBSD keeps a file's mapped pages apart from what
// pwrite and pread see (MapNeedsInvalidate; rlmdb KNOWN_C_BUGS.md row 52
// shows the effect on the meta page): a process that accepted the flag
// but writes with pwrite would be a process without MDB_WRITEMAP mixed
// with C processes using it, which lmdb.h forbids ("Do not mix processes
// with and without MDB_WRITEMAP on the same environment"). So on OpenBSD
// an open for writing with the flag fails with ENOTSUP
// (writemap_openbsd.go); a read-only open drops the flag first, as C
// does, and writes nothing. ENOTSUP, not C's EINVAL for a bad flag, so
// that a program can tell "not supported here" from a wrong flag.

//go:build !openbsd

package sys

// CheckWriteMap reports whether MDB_WRITEMAP may be used for an open for
// writing: here it may (maps and descriptors share one page cache).
func CheckWriteMap() error { return nil }
