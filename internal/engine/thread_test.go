package engine

// The thread rule of write transactions (thread.go; rlmdb's
// capi_txn_threads.rs, de5cb947 and 485e1314): EDEADLK for a second write
// transaction on one thread, and Commit and Prepare on another thread
// where the writer lock belongs to a thread.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

func requireThreadID(t *testing.T) {
	t.Helper()
	if _, ok := sys.ThreadID(); !ok {
		t.Skip("no thread id on " + runtime.GOOS)
	}
}

// onThread runs f on a goroutine of its own, locked to its thread, and
// waits for it.
func onThread(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		f()
	}()
	<-done
}

// A thread with a write transaction of the handle open gets EDEADLK for a
// second one (C waits for ever); read-only and nested transactions begin,
// another thread waits, and once the first ended the thread begins again.
// Also without the caller's runtime.LockOSThread: the engine pins the
// goroutine while the transaction is open.
func TestSecondWriteTxnOnOneThreadIsEDEADLK(t *testing.T) {
	requireThreadID(t)
	for _, fm := range []format.Format{format.V09, format.V10} {
		for _, flags := range []uint32{0, format.NoLock} {
			t.Run(fmt.Sprintf("%v/flags=%#x", fm, flags), func(t *testing.T) {
				env, _ := openTest(t, fm, Options{Flags: flags})
				w := beginW(t, env)
				if _, err := env.BeginTxn(nil, 0); err != syscall.EDEADLK {
					t.Fatalf("second write txn on the thread: %v, want EDEADLK", err)
				}
				r := beginR(t, env)
				r.Abort()
				child, err := env.BeginTxn(w, 0)
				must(t, err)
				must(t, child.Put(MainDBI, []byte("a"), []byte("1"), 0))
				must(t, child.Commit())
				// Another thread waits for the writer lock.
				got := make(chan error, 1)
				go func() {
					runtime.LockOSThread()
					defer runtime.UnlockOSThread()
					w2, err := env.BeginTxn(nil, 0)
					if err == nil {
						err = w2.Put(MainDBI, []byte("b"), []byte("2"), 0)
						if cerr := w2.Commit(); err == nil {
							err = cerr
						}
					}
					got <- err
				}()
				select {
				case err := <-got:
					t.Fatalf("another thread did not wait: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				must(t, w.Commit())
				must(t, <-got)
				// This thread begins again.
				putKV(t, env, "c", "3")
				if got := scan(t, env, MainDBI); len(got) != 3 {
					t.Fatalf("items %v", got)
				}
			})
		}
	}
}

// threadOwnedRegion is the in-memory lock region with a writer lock that
// belongs to the thread that took it, as a robust mutex: UnlockWriter on
// another thread fails with EPERM. Unlike a robust mutex it is released
// all the same, so that the test can go on.
type threadOwnedRegion struct {
	*MemLock
	mu     sync.Mutex
	locker uint64
}

func (r *threadOwnedRegion) WriterBelongsToThread() bool { return true }

func (r *threadOwnedRegion) LockWriter(f func() (uint64, error)) error {
	if err := r.MemLock.LockWriter(f); err != nil {
		return err
	}
	tid, _ := sys.ThreadID()
	r.mu.Lock()
	r.locker = tid
	r.mu.Unlock()
	return nil
}

func (r *threadOwnedRegion) UnlockWriter() error {
	tid, _ := sys.ThreadID()
	r.mu.Lock()
	other := tid != r.locker
	r.mu.Unlock()
	if err := r.MemLock.UnlockWriter(); err != nil {
		return err
	}
	if other {
		return syscall.EPERM
	}
	return nil
}

func openThreadOwned(t *testing.T, fm format.Format) *Env {
	t.Helper()
	open := func(_ string, _ os.FileMode, n uint32, _ bool, _ format.Format, _ LockClaim) (LockRegion, error) {
		return &threadOwnedRegion{MemLock: NewMemLock(n)}, nil
	}
	env, _ := openTest(t, fm, Options{OpenLock: open})
	if !env.writerThreadOwned {
		t.Fatal("the region's writer lock does not belong to a thread")
	}
	return env
}

// Where the writer lock belongs to a thread, Commit on another thread ends
// the transaction without committing it (also a prepared one, and one with
// an active child and a cursor), and Prepare on another thread changes
// nothing; the transaction's own thread then commits it. rlmdb 485e1314.
func TestEndOnAnotherThread(t *testing.T) {
	requireThreadID(t)
	forFormats(t, func(t *testing.T, fm format.Format) {
		env := openThreadOwned(t, fm)
		for _, prepared := range []bool{false, true} {
			var w *Txn
			onThread(func() {
				w = beginW(t, env)
				must(t, w.Put(MainDBI, []byte("lost"), []byte("v"), 0))
				if _, err := w.OpenCursor(MainDBI); err != nil {
					t.Error(err)
				}
				if prepared {
					if _, err := w.Prepare(); err != nil {
						t.Error(err)
					}
				} else if _, err := env.BeginTxn(w, 0); err != nil {
					t.Error(err)
				}
			})
			// This goroutine's thread is not the transaction's.
			runtime.LockOSThread()
			err := w.Commit()
			runtime.UnlockOSThread()
			if !errors.Is(err, ErrOtherThread) || !errors.Is(err, ErrWriterUnlock) || !errors.Is(err, syscall.EPERM) {
				t.Fatalf("prepared=%v: Commit on another thread: %v", prepared, err)
			}
			if n := env.writerThread.Load(); n != 0 {
				t.Fatalf("writer thread %d recorded after the end", n)
			}
			if got := scan(t, env, MainDBI); len(got) != 0 {
				t.Fatalf("prepared=%v: committed: %v", prepared, got)
			}
		}

		// Prepare on another thread: nothing changes.
		var w *Txn
		done := make(chan struct{})
		prepare := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			w = beginW(t, env)
			must(t, w.Put(MainDBI, []byte("kept"), []byte("v"), 0))
			prepare <- struct{}{}
			<-prepare
			if _, err := w.Prepare(); err != nil {
				t.Error(err)
			}
			if err := w.Commit(); err != nil {
				t.Error(err)
			}
		}()
		<-prepare
		runtime.LockOSThread()
		ended, err := w.Prepare()
		runtime.UnlockOSThread()
		if ended || err != ErrOtherThread {
			t.Fatalf("Prepare on another thread: ended %v, %v", ended, err)
		}
		prepare <- struct{}{}
		<-done
		if got := scan(t, env, MainDBI); len(got) != 1 || got[0][0] != "kept" {
			t.Fatalf("after the commit on the transaction's thread: %v", got)
		}

		// Abort on another thread aborts; the next writer begins.
		onThread(func() {
			w = beginW(t, env)
			must(t, w.Put(MainDBI, []byte("aborted"), []byte("v"), 0))
		})
		onThread(w.Abort)
		putKV(t, env, "next", "v")
		if got := scan(t, env, MainDBI); len(got) != 2 {
			t.Fatalf("after the abort on another thread: %v", got)
		}
		mustAudit(t, env)
	})
}

// Where the writer lock belongs to no thread (semaphores, Android's
// mutex, NoLock), another thread may commit, as in C.
func TestCommitOnAnotherThreadWithoutThreadOwnedLock(t *testing.T) {
	forFormats(t, func(t *testing.T, fm format.Format) {
		env, _ := openTest(t, fm, Options{})
		var w *Txn
		onThread(func() {
			w = beginW(t, env)
			must(t, w.Put(MainDBI, []byte("k"), []byte("v"), 0))
		})
		onThread(func() { must(t, w.Commit()) })
		if got := scan(t, env, MainDBI); len(got) != 1 {
			t.Fatalf("not committed: %v", got)
		}
		putKV(t, env, "k2", "v")
	})
}

// Where the writer lock belongs to no thread, an end on another thread
// leaves the pins of the goroutine that ends it as they were, and an end
// on the thread that began the transaction releases them (unlockWriter).
func TestEndOnAnotherThreadKeepsItsPins(t *testing.T) {
	requireThreadID(t)
	var unpinned []bool
	testHookWriterUnpin = func(u bool) { unpinned = append(unpinned, u) }
	defer func() { testHookWriterUnpin = nil }()
	forFormats(t, func(t *testing.T, fm format.Format) {
		env, _ := openTest(t, fm, Options{})
		if env.writerThreadOwned {
			t.Skip("the writer lock belongs to a thread here")
		}
		unpinned = unpinned[:0]
		var w *Txn
		onThread(func() { w = beginW(t, env) })
		onThread(func() { must(t, w.Commit()) })
		onThread(func() {
			w = beginW(t, env)
			must(t, w.Commit())
		})
		if fmt.Sprint(unpinned) != "[false true]" {
			t.Fatalf("unpinned: %v, want [false true]", unpinned)
		}
	})
}

// Rollback and a plain copy, which take the writer lock, return EDEADLK on
// the thread of an open write transaction of the handle instead of
// waiting for themselves (the copy works where the lock file's writer
// lock is recursive: Windows); other threads wait for it (thread.go).
func TestWriterLockOnWriterThreadIsEDEADLK(t *testing.T) {
	requireThreadID(t)
	forFormats(t, func(t *testing.T, fm format.Format) {
		env, _ := openTest(t, fm, Options{})
		putKV(t, env, "k", "v")
		onThread(func() {
			w := beginW(t, env)
			defer w.Abort()
			if err := env.Rollback(w.txnid - 1); !errors.Is(err, syscall.EDEADLK) {
				t.Errorf("Rollback: %v, want EDEADLK", err)
			}
			err := env.CopyTo(io.Discard, 0)
			if writerLockRecursive && env.lockFile {
				// Windows' writer mutex: its owner takes it again (C).
				if err != nil {
					t.Errorf("CopyTo: %v, want success", err)
				}
			} else if !errors.Is(err, syscall.EDEADLK) {
				t.Errorf("CopyTo: %v, want EDEADLK", err)
			}
			if err := env.CopyTo(io.Discard, format.CopyCompact); err != nil {
				t.Errorf("CopyTo compacting: %v", err)
			}
			// Another thread waits for the transaction to end.
			done := make(chan error, 1)
			go func() { done <- env.CopyTo(io.Discard, 0) }()
			select {
			case err := <-done:
				t.Errorf("CopyTo on another thread did not wait: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			w.Abort()
			if err := <-done; err != nil {
				t.Errorf("CopyTo on another thread: %v", err)
			}
		})
	})
}
