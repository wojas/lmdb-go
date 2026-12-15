// The one place where the engine gets the lock file (internal/lockfile):
// the writer lock and reader table that C, Rust and Go processes share.
// In C this is mdb_env_setup_locks, called by mdb_env_open.

package lmdb

import (
	"errors"
	"os"
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/engine"
	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/lockfile"
)

// The lock file is the engine's lock region.
var _ engine.LockRegion = (*lockfile.Region)(nil)

// ErrNoSharedLocking is returned by Env.Open for an environment without the
// NoLock flag in a Linux, Android, BSD, illumos or Solaris program built
// without cgo, before Open touches the file system.  The writer lock and the
// reader-table lock that LMDB shares between processes are libc objects: on
// Linux, Android, FreeBSD, illumos and Solaris pthread mutexes, on OpenBSD,
// NetBSD and DragonFly POSIX and SysV semaphores, which this package reaches
// through cgo.  Go builds without
// cgo when cross-compiling, when it finds no C compiler, or with
// CGO_ENABLED=0.  Such a program has two choices:
//
//   - build with cgo: CGO_ENABLED=1 and a C compiler for the target (CC).
//     It is needed when other processes use the environment at the same
//     time.
//   - open the environment with NoLock, if no other process uses it while
//     this one has it open, or none of them writes.  Within the process
//     NoLock environments are safe (see NoLock in DEVIATIONS.md); nothing
//     coordinates them with other processes.
//
// On macOS and iOS the locks are POSIX semaphores, reached through cgo in a
// cgo build and through libSystem directly in a build without cgo, and on
// Windows named kernel mutexes, reached through the system's DLLs without
// cgo, so macOS, iOS and Windows builds never return this error.
var ErrNoSharedLocking = errors.New("lmdb: lock files need cgo on this system, and this program was built without it: rebuild it with CGO_ENABLED=1 and a C compiler, or open the environment with NoLock if no other process uses it at the same time")

// errNoSharedLocks is what the lock file returns for ErrNoSharedLocking.
var errNoSharedLocks = lockfile.ErrNoSharedLocks

// SharedLockingAvailable reports whether this program can open environments
// with a lock file, i.e. without the NoLock flag: true on macOS, iOS and
// Windows, and on Linux, Android, the BSDs, illumos and Solaris if it was
// built with cgo.  Otherwise Env.Open
// returns ErrNoSharedLocking unless NoLock is given.
func SharedLockingAvailable() bool {
	return lockfile.SharedLocksAvailable()
}

// openLock opens the lock file of a new or existing environment of data
// format f for the engine (engine.OpenLockFunc).
func openLock(path string, mode os.FileMode, maxReaders uint32, readOnly bool, f format.Format, claim engine.LockClaim) (engine.LockRegion, error) {
	if !lockfile.SharedLocksAvailable() {
		return nil, lockfile.ErrNoSharedLocks
	}
	r, err := lockfile.OpenClaimed(path, mode, maxReaders, readOnly, lockfile.LayoutFor(f), claim)
	if err != nil {
		return nil, err
	}
	if r == nil {
		// A read-only environment on a read-only file system: no lock
		// file, as in C. The engine wants a nil interface, not a typed nil.
		return nil, nil
	}
	return r, nil
}

// ErrTxnWrongThread is the error of Txn.Commit (and Env.Update) for a write
// transaction committed on another OS thread than the one that began it,
// a program error (see Env.BeginTxn and runtime.LockOSThread), where the
// lock file's writer mutex belongs to the thread that took it: Linux,
// FreeBSD, illumos, Solaris and Windows.  Nothing is committed: the transaction ends as
// after a failed commit, its changes discarded (rlmdb's C API returns EPERM
// there; C LMDB and lmdb-go v1 commit).  The writer mutex stays held by the
// thread that began the transaction until that thread exits; then the next
// writer recovers it as from a writer that died.  Txn.Prepare on another
// thread returns the same error and leaves the transaction open.  The error
// returned wraps ErrTxnWrongThread and the mutex's error, syscall.EPERM
// (Windows: ERROR_NOT_OWNER), so errors.Is(err, ErrTxnWrongThread),
// errors.Is(err, syscall.EPERM) and IsErrnoSys(err, syscall.EPERM) all hold.
// It is not an *OpError.  There is no error on
// macOS, iOS and the other BSDs, whose locks are semaphores, nor on
// Android, whose mutex is not robust and any thread unlocks.
var ErrTxnWrongThread = errors.New("lmdb: write transaction committed on another OS thread than the one that began it")

// errAbortWrongThread is the panic of Txn.Abort for a write transaction
// on another OS thread than the one that began it, where the writer mutex
// belongs to that thread.  Abort has no error result, and an abort there
// would leave the mutex held, so that every later writer of every process
// waits for ever without a word; the panic reports the program error
// instead (rlmdb's C API ends the process).  Commit and Prepare return
// ErrTxnWrongThread, as they can.
var errAbortWrongThread = errors.New("lmdb: write transaction aborted on another OS thread than the one that began it; its writer mutex belongs to that thread, so only that thread can end it")

// txnThreadError is the error ErrTxnWrongThread describes: it wraps that
// and the writer mutex's errno.
type txnThreadError struct {
	errno syscall.Errno
}

func (e *txnThreadError) Error() string {
	return ErrTxnWrongThread.Error() + ": " + e.errno.Error()
}

// Unwrap makes errors.Is and errors.As see ErrTxnWrongThread and the errno.
func (e *txnThreadError) Unwrap() []error { return []error{ErrTxnWrongThread, e.errno} }
