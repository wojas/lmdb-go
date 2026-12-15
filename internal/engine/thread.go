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
//     Abort cannot fail (mdb_txn_abort has no result), and an abort there
//     would leave the lock held, so that every later writer waits for
//     ever without a word: rlmdb's C API ends the process instead, and
//     package lmdb panics (OnWrongThread), leaving the transaction open.
//
// Rollback, a plain copy and an incremental dump take the writer lock. On
// the thread of an open write transaction of the same handle they return
// EDEADLK, as rlmdb's C API does (rlmdb 8078a0cc; writerOnThisThread),
// where C waits for ever with a lock file. On Windows with a lock file,
// whose writer mutex its owner may lock again, C's copy and dump work, and
// so do rlmdb's and the port's (writerHeldForSnapshot); Rollback is
// refused there too.
//
// beginWrite pins the goroutine to its thread (runtime.LockOSThread) for
// the transaction, also under NoLock, whose in-memory writer lock
// belongs to no thread: while the transaction is open its thread runs no
// other goroutine, so a name of the thread names the goroutine. With a
// lock file the name is the lock's C library's (lockfile.Region's
// ThreadToken: pthread_self through cgo, about 20 ns), without one the
// kernel's (sys.ThreadID: gettid and the like, about 140 ns on Linux in a
// VM, 100 ns on macOS); currentThread picks. The pin is released when the
// transaction ends (unlockWriter). Without a lock file on OpenBSD, illumos
// and Solaris there is no name to read, and the checks are off.
//
// Where the writer lock belongs to no thread, another goroutine may end the
// transaction. Go cannot unpin a goroutine from another one: the goroutine
// that began the transaction then stays pinned (its thread ends when it
// exits), and the pins of the goroutine that ended it are left as they
// were.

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
	return t.env.writerThreadOwned && t.endsOnOtherThread()
}

// OnWrongThread reports whether t is an open top-level write transaction
// that the calling thread cannot end: the writer lock belongs to the
// thread that began it, and this is another one. Package lmdb panics in
// Abort then, as rlmdb's C API ends the process: Abort cannot report an
// error, and aborting would leave the lock held and every later writer
// waiting for ever. Commit and Prepare return ErrOtherThread.
func (t *Txn) OnWrongThread() bool {
	return t.w != nil && t.w.parent == nil && t.w.locked && t.onOtherThread()
}

// endsOnOtherThread reports whether the calling thread is known not to be
// the one that began the top-level write transaction t (false where the
// threads have no names).
func (t *Txn) endsOnOtherThread() bool {
	if t.w.thread == 0 {
		return false
	}
	tid, ok := t.env.currentThread()
	return ok && tid != t.w.thread
}

// writerOnThisThread reports whether the calling thread has this handle's
// top-level write transaction open. An operation that waits for the
// writer lock would then wait for itself, so it returns EDEADLK instead.
// The writer's goroutine is pinned to its thread, which therefore runs no
// other goroutine: the answer is the same whether or not the caller is
// pinned. No thread name is read while no write transaction is open.
func (e *Env) writerOnThisThread() bool {
	w := e.writerThread.Load()
	if w == 0 {
		return false
	}
	tid, ok := e.currentThread()
	return ok && tid == w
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

// unlockWriter releases the lock region's writer lock at the end of the
// top-level write transaction t, and pinWriter's pin, and clears the
// record of its thread. The pins are released only on the thread that
// began t: a lock that belongs to a thread fails to unlock on another one
// (and lockfile.Region keeps its pin then), and where the lock belongs to
// no thread, an end on another thread leaves that goroutine's pins as they
// were (lockfile.Region's unpin is matched by a pin here), while the
// goroutine that began t stays pinned until it exits. Where threads have
// no names an end is taken to be on the thread that began t.
func (t *Txn) unlockWriter() error {
	e := t.env
	other := !e.writerThreadOwned && t.endsOnOtherThread()
	if _, mem := e.lock.(*MemLock); other && !mem {
		// lockfile.Region's UnlockWriter unpins the calling goroutine
		// (the in-process lock of NoLock pins nothing).
		runtime.LockOSThread()
	}
	err := e.lock.UnlockWriter()
	e.writerThread.Store(0)
	unpin := err == nil && !other
	if unpin {
		runtime.UnlockOSThread()
	}
	if testHookWriterUnpin != nil {
		testHookWriterUnpin(unpin)
	}
	return err
}

// testHookWriterUnpin, if set (tests only), is told whether unlockWriter
// released the pins: Go has no way to ask whether a goroutine is pinned.
var testHookWriterUnpin func(unpinned bool)
