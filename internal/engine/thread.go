// The thread rule of write transactions (rlmdb-capi/DETAILS.md "Thread
// rule", rlmdb de5cb947, 485e1314, eec91392): rlmdb's C API refuses two
// thread mistakes with write transactions that make C wait for ever; this
// is the same for the engine's callers (package lmdb), with the OS thread
// as the unit, as lmdb-go's rule for write transactions has it (one
// goroutine, locked to its thread).
//
//   - A second top-level write transaction of the same handle, begun on a
//     thread that has one open, would wait for the writer lock it holds
//     itself: EDEADLK (C waits for ever; with MDB_NOLOCK it returns the
//     open transaction again).
//   - Where the lock file's writer lock belongs to the thread that took it
//     (robust pthread mutexes on Linux, FreeBSD, illumos and Solaris; named
//     mutexes on Windows), only that thread can release it. Commit on
//     another thread ends the transaction without committing it and
//     fails (ErrOtherThread, wrapped with the unlock's error); the writer
//     lock stays with the thread that began the transaction until that
//     thread exits, when the next writer recovers it as a dead owner's.
//     Prepare on another thread fails and leaves the transaction open.
//     Abort cannot fail: it aborts, and the lock stays as after Commit.
//
// beginWrite pins the goroutine to its thread (runtime.LockOSThread) for
// the transaction, also under NoLock, whose in-memory writer lock
// belongs to no thread: while the transaction is open its thread runs no
// other goroutine, so a name of the thread names the goroutine. With a
// lock file the name is the lock's C library's (lockfile.Region's
// ThreadToken: pthread_self through cgo, about 20 ns), without one the
// kernel's (sys.ThreadID: gettid and the like, about 140 ns on Linux in a
// VM, 100 ns on macOS); currentThread picks. The pin is released when the
// transaction ends (unpinWriter). Without a lock file on OpenBSD, illumos
// and Solaris there is no name to read, and the checks are off.

package engine

import (
	"errors"
	"runtime"
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// ErrOtherThread is the error of Commit and Prepare of a top-level write
// transaction on another OS thread than the one that began it, where the
// writer lock belongs to that thread (thread.go). Commit wraps it with
// ErrWriterUnlock and the unlock's error (Linux: EPERM; Windows:
// ERROR_NOT_OWNER).
var ErrOtherThread = errors.New("write transaction ended on another OS thread than the one that began it")

// pinWriter pins the goroutine beginning a top-level write transaction to
// its thread and returns the thread's id (0 if unknown). EDEADLK, unpinned,
// if the thread has a write transaction of this handle open.
func (e *Env) pinWriter() (uint64, error) {
	runtime.LockOSThread()
	tid, ok := e.currentThread()
	if !ok {
		return 0, nil
	}
	if tid == e.writerThread.Load() {
		runtime.UnlockOSThread()
		return 0, syscall.EDEADLK
	}
	return tid, nil
}

// onOtherThread reports whether the calling thread is not the one that
// began the top-level write transaction t, where that matters: the
// writer lock belongs to the thread that took it.
func (t *Txn) onOtherThread() bool {
	if !t.env.writerThreadOwned || t.w.thread == 0 {
		return false
	}
	tid, ok := t.env.currentThread()
	return ok && tid != t.w.thread
}

// currentThread names the calling OS thread (0, false if it cannot): see
// the top of this file.
func (e *Env) currentThread() (uint64, bool) {
	if e.threadTokens != nil {
		tid := e.threadTokens.ThreadToken()
		return tid, tid != 0
	}
	return sys.ThreadID()
}

// unpinWriter is the end of pinWriter's pin, for a top-level write
// transaction whose writer locks were just released (unlockErr: the lock
// region's UnlockWriter): its record is cleared, and the goroutine
// unpinned unless the unlock failed, which a lock that belongs to a thread
// does on another thread (the beginning goroutine stays pinned then, and
// its thread ends with it). Where the lock belongs to no thread an end on
// another thread unpins that thread's goroutine instead, as
// lockfile.Region's own pin does; no thread id is read here, which costs
// about 100 ns on macOS.
func (e *Env) unpinWriter(unlockErr error) {
	e.writerThread.Store(0)
	if unlockErr == nil {
		runtime.UnlockOSThread()
	}
}
