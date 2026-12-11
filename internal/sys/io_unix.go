//go:build unix

// Opening the environment's files, their identity and size on Unix
// (mdb_fopen's MDB_O_RDWR, MDB_O_RDONLY, MDB_O_META and MDB_O_COPY; rlmdb
// os/unix.rs: env_file_options, sync_write_options, open_copy_target,
// is_missing, file_id, file_size).

package sys

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// OpenEnvFile opens the data file of an environment: read-only, or
// read/write and created with the permissions mode if it does not exist.
func OpenEnvFile(path string, readOnly bool, mode os.FileMode) (*os.File, error) {
	if readOnly {
		return os.OpenFile(path, os.O_RDONLY, 0)
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, mode)
}

// OpenDSync opens path for writing with MDB_DSYNC (O_DSYNC, or O_SYNC
// where there is none: oDSync in sync_<os>.go): the descriptor used for
// meta-page writes (me_mfd, C's MDB_O_META).
func OpenDSync(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|oDSync, 0)
	return f, unwrap(err)
}

// CreateCopyTarget creates the target of mdb_env_copy2, which must not
// exist (O_EXCL), with mode 0666 before the umask (MDB_O_COPY without
// O_DIRECT: see the ledger in internal/engine/PORTING.md).
func CreateCopyTarget(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
}

// DupFile returns a new *os.File on a duplicate of the descriptor fd
// (mdb_filehandle_t), which shares its file position, for
// mdb_env_copyfd2; closing it leaves fd open.
func DupFile(fd uintptr) (*os.File, error) {
	nfd, err := syscall.Dup(int(fd))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(nfd), "copy"), nil
}

// ErrBadHandle is the error of a read or write on a descriptor that cannot
// be one (mdb_filehandle_t -1): EBADF.
const ErrBadHandle = syscall.EBADF

// InvalidHandle reports whether fd cannot be a descriptor: -1 (rlmdb-capi's
// borrow_handle). Other bad descriptors fail when they are duplicated.
func InvalidHandle(fd uintptr) bool { return fd == ^uintptr(0) }

// IsMissing reports whether err, from opening path, says the file does not
// exist (ENOENT, also for a missing directory; a file where a directory
// should be is ENOTDIR, an error).
func IsMissing(err error, path string) bool { return errors.Is(err, fs.ErrNotExist) }

// FileSize is the current size of the file (fstat().st_size).
func FileSize(f *os.File) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	return st.Size, nil
}

// MapNeedsFileLength reports whether a map MapData makes with reserve for
// an environment opened for writing needs the data file to be as long as
// the map before it is mapped: here only a writable one (writable,
// MDB_WRITEMAP; C's mdb_env_map sets the length with ftruncate), whose
// pages are written through it, which past the end of the file would raise
// SIGBUS. A read-only map may reach past the end of the file. rlmdb
// os::map_needs_file_length.
func MapNeedsFileLength(reserve, writable bool) bool { return writable }

// ExtendFile extends f to size bytes if it is shorter, never shortening it
// (C's ftruncate may shorten it, rlmdb KNOWN_C_BUGS.md row 57). Needed
// before a writable map (MapNeedsFileLength). rlmdb os::extend_file.
func ExtendFile(f *os.File, size int64) error {
	n, err := FileSize(f)
	if err != nil || n >= size {
		return err
	}
	return f.Truncate(size)
}

// StatFileID is the FileID of the file path names (stat, following
// symlinks).
func StatFileID(path string) (FileID, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return FileID{}, err
	}
	return FileID{uint64(st.Dev), uint64(st.Ino)}, nil
}

// FileIDOf is the FileID of an open file (fstat).
func FileIDOf(f *os.File) (FileID, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return FileID{}, err
	}
	return FileID{uint64(st.Dev), uint64(st.Ino)}, nil
}
