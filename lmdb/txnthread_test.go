package lmdb

// Tests of ErrTxnWrongThread: a write transaction committed on another OS
// thread than the one that began it (DEVIATIONS.md "Write transactions and
// threads").

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// The error wraps ErrTxnWrongThread and the mutex's errno, which
// IsErrnoSys sees as it sees an OpError's.
func TestErrTxnWrongThread_wraps(t *testing.T) {
	var err error = &txnThreadError{errno: errNotOwner}
	if !errors.Is(err, ErrTxnWrongThread) || !errors.Is(err, errNotOwner) {
		t.Errorf("errors.Is: %v, %v", errors.Is(err, ErrTxnWrongThread), errors.Is(err, errNotOwner))
	}
	var se syscall.Errno
	if !errors.As(err, &se) || se != errNotOwner {
		t.Errorf("errors.As syscall.Errno: %v", se)
	}
	if !IsErrnoSys(err, errNotOwner) || IsErrnoSys(err, syscall.EINVAL) {
		t.Error("IsErrnoSys does not see the errno")
	}
	want := ErrTxnWrongThread.Error() + ": " + errNotOwner.Error()
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err, want)
	}
}

// On the systems whose writer lock belongs to a thread (the robust mutexes
// of Linux, FreeBSD, illumos and Solaris, Windows mutexes), Commit on
// another thread returns the error and commits nothing (rlmdb 485e1314);
// the mutex is recovered once the beginning thread ends.
func TestTxn_Commit_wrongThread(t *testing.T) {
	requireLockFile(t)
	switch runtime.GOOS {
	case "linux", "freebsd", "illumos", "solaris", "windows":
	default:
		t.Skip("the writer lock is a semaphore, which belongs to no thread")
	}
	if os.Getenv("LMDB_TEST_NO_ROBUST_MUTEX") != "" {
		t.Skip("no robust mutexes here (LMDB_TEST_NO_ROBUST_MUTEX: QEMU user emulation)")
	}
	env := setup(t)
	defer clean(env, t)
	db, err := openRoot(env, 0)
	if err != nil {
		t.Fatal(err)
	}

	// The goroutine that begins the transaction exits locked to its
	// thread, which ends the thread and so releases the mutex as a dead
	// owner's.
	began := make(chan *Txn)
	release := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runtime.LockOSThread()
		txn, err := env.BeginTxn(nil, 0)
		if err != nil {
			t.Error(err)
			close(began)
			return
		}
		if err := txn.Put(db, []byte("k"), []byte("v"), 0); err != nil {
			t.Error(err)
		}
		began <- txn
		<-release
	}()
	txn := <-began
	if txn == nil {
		t.FailNow()
	}
	errc := make(chan error)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		errc <- txn.Commit()
	}()
	err = <-errc
	close(release)
	<-ended

	if !errors.Is(err, ErrTxnWrongThread) {
		t.Fatalf("Commit on another thread: %v, want ErrTxnWrongThread", err)
	}
	if !errors.Is(err, errNotOwner) || !IsErrnoSys(err, errNotOwner) {
		t.Errorf("Commit on another thread: %v does not wrap %v", err, errNotOwner)
	}
	if !strings.Contains(err.Error(), "another OS thread") {
		t.Errorf("message does not name the cause: %q", err)
	}
	// Not committed; the next writer recovers the mutex of the ended
	// thread.
	go func() {
		errc <- env.Update(func(txn *Txn) error {
			if v, err := txn.Get(db, []byte("k")); !IsNotFound(err) {
				t.Errorf("committed: %q, %v", v, err)
			}
			return txn.Put(db, []byte("k2"), []byte("v2"), 0)
		})
	}()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Update after the wrong-thread commit: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the writer mutex of the ended thread was not recovered")
	}
}

// Prepare on another thread than the transaction's, where the writer
// mutex belongs to a thread: the error, and the transaction stays open for
// its own thread, which commits it (rlmdb de5cb947).
func TestTxn_Prepare_wrongThread(t *testing.T) {
	requireLockFile(t)
	switch runtime.GOOS {
	case "linux", "freebsd", "illumos", "solaris", "windows":
	default:
		t.Skip("the writer lock is a semaphore, which belongs to no thread")
	}
	env := setup(t)
	defer clean(env, t)
	db, err := openRoot(env, 0)
	if err != nil {
		t.Fatal(err)
	}
	began := make(chan *Txn)
	prepared := make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		errc <- env.Update(func(txn *Txn) error {
			if err := txn.Put(db, []byte("k"), []byte("v"), 0); err != nil {
				return err
			}
			began <- txn
			<-prepared
			return txn.Prepare()
		})
	}()
	txn := <-began
	perr := make(chan error)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		perr <- txn.Prepare()
	}()
	err = <-perr
	if !errors.Is(err, ErrTxnWrongThread) || !errors.Is(err, errNotOwner) {
		t.Errorf("Prepare on another thread: %v, want ErrTxnWrongThread", err)
	}
	close(prepared)
	if err := <-errc; err != nil {
		t.Fatalf("Update after the failed Prepare: %v", err)
	}
	if err := env.View(func(txn *Txn) error {
		_, err := txn.Get(db, []byte("k"))
		return err
	}); err != nil {
		t.Fatalf("not committed: %v", err)
	}
}

// A write transaction on a thread that has one of the environment open is
// EDEADLK, with and without a lock file (C and v1 wait for ever): an
// Update inside an Update. Read-only and nested transactions begin; once
// the first one ended, the thread begins again (rlmdb de5cb947).
func TestEnv_BeginTxn_secondOnThread(t *testing.T) {
	if _, ok := sys.ThreadID(); !ok {
		t.Skip("no thread id on " + runtime.GOOS)
	}
	for _, flags := range []uint{0, NoLock} {
		env := setupFlags(t, flags)
		err := env.Update(func(txn *Txn) error {
			err := env.Update(func(*Txn) error { return nil })
			if !IsErrnoSys(err, syscall.EDEADLK) {
				t.Errorf("flags %#x: Update in Update: %v, want EDEADLK", flags, err)
			}
			if _, err := env.BeginTxn(nil, 0); !IsErrnoSys(err, syscall.EDEADLK) {
				t.Errorf("flags %#x: BeginTxn in Update: %v, want EDEADLK", flags, err)
			}
			if err := env.View(func(*Txn) error { return nil }); err != nil {
				t.Errorf("flags %#x: View in Update: %v", flags, err)
			}
			return txn.Sub(func(*Txn) error { return nil })
		})
		if err != nil {
			t.Fatalf("flags %#x: %v", flags, err)
		}
		if err := env.Update(func(*Txn) error { return nil }); err != nil {
			t.Fatalf("flags %#x: Update after: %v", flags, err)
		}
		clean(env, t)
	}
}

// A parent of another environment is EINVAL (rlmdb 0f5cc25a; C begins a
// child that mixes the two environments).
func TestEnv_BeginTxn_parentOfOtherEnv(t *testing.T) {
	env := setup(t)
	defer clean(env, t)
	env2 := setup(t)
	defer clean(env2, t)
	err := env.Update(func(parent *Txn) error {
		child, err := env2.BeginTxn(parent, 0)
		if !IsErrnoSys(err, syscall.EINVAL) || child != nil {
			t.Errorf("BeginTxn with a parent of another environment: %v", err)
		}
		// The parent is still usable.
		return parent.Sub(func(*Txn) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Rollback, a plain copy and an incremental dump, which take the writer
// lock, return EDEADLK on a thread with a write transaction of the
// environment open, as BeginTxn does there, and create no file (rlmdb
// 8078a0cc). On Windows with a lock file, whose writer mutex its owner may
// lock again, the copy and the dump work, as in C and rlmdb. The
// compacting copy takes no writer lock and works.
func TestEnv_writerLockOnWriterThread(t *testing.T) {
	if _, ok := sys.ThreadID(); !ok {
		t.Skip("no thread id on " + runtime.GOOS)
	}
	for _, flags := range []uint{0, NoLock} {
		env, err := NewEnv()
		if err != nil {
			t.Fatal(err)
		}
		mustOK(t, env.SetFormat(V10))
		mustOK(t, env.Open(t.TempDir(), testFlags(flags), 0644))
		for i := 0; i < 2; i++ {
			mustOK(t, env.Update(func(txn *Txn) error {
				db, err := txn.OpenRoot(0)
				if err != nil {
					return err
				}
				return txn.Put(db, []byte("k"), []byte{byte(i)}, 0)
			}))
		}
		info, err := env.Info()
		mustOK(t, err)
		reentrant := runtime.GOOS == "windows" && testFlags(flags)&NoLock == 0
		wantCopy := func(what string, err error, file string) {
			t.Helper()
			if reentrant {
				if err != nil {
					t.Errorf("flags %#x: %s: %v, want success (Windows' writer mutex)", flags, what, err)
				}
				return
			}
			if !IsErrnoSys(err, syscall.EDEADLK) {
				t.Errorf("flags %#x: %s: %v, want EDEADLK", flags, what, err)
			}
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("flags %#x: %s left %s: %v", flags, what, file, err)
			}
		}
		err = env.Update(func(*Txn) error {
			if err := env.Rollback(uintptr(info.LastTxnID)); !IsErrnoSys(err, syscall.EDEADLK) {
				t.Errorf("flags %#x: Rollback: %v, want EDEADLK", flags, err)
			}
			dir := t.TempDir()
			wantCopy("Copy", env.Copy(dir), filepath.Join(dir, "data.mdb"))
			dump := filepath.Join(t.TempDir(), "dump")
			wantCopy("IncrDump", env.IncrDump(dump, 0), dump)
			if err := env.CopyFlag(t.TempDir(), CopyCompact); err != nil {
				t.Errorf("flags %#x: compacting copy: %v", flags, err)
			}
			return nil
		})
		mustOK(t, err)
		// Outside the transaction they work.
		mustOK(t, env.Copy(t.TempDir()))
		mustOK(t, env.Rollback(uintptr(info.LastTxnID)))
		mustOK(t, env.Close())
	}
}

// Abort on another thread than the transaction's, where the writer mutex
// belongs to a thread, panics (rlmdb's C API ends the process) and leaves
// the transaction open for its own thread, which aborts it.
func TestTxn_Abort_wrongThread(t *testing.T) {
	requireLockFile(t)
	switch runtime.GOOS {
	case "linux", "freebsd", "illumos", "solaris", "windows":
	default:
		t.Skip("the writer lock is a semaphore, which belongs to no thread")
	}
	if os.Getenv("LMDB_TEST_NO_ROBUST_MUTEX") != "" {
		t.Skip("no robust mutexes here (LMDB_TEST_NO_ROBUST_MUTEX: QEMU user emulation)")
	}
	env := setup(t)
	defer clean(env, t)
	db, err := openRoot(env, 0)
	if err != nil {
		t.Fatal(err)
	}
	began := make(chan *Txn)
	tried := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		txn, err := env.BeginTxn(nil, 0)
		if err != nil {
			t.Error(err)
			close(began)
			return
		}
		if err := txn.Put(db, []byte("k"), []byte("v"), 0); err != nil {
			t.Error(err)
		}
		began <- txn
		<-tried
		// Still open: its own thread commits it.
		if err := txn.Commit(); err != nil {
			t.Errorf("Commit on the transaction's thread: %v", err)
		}
	}()
	txn := <-began
	if txn == nil {
		t.FailNow()
	}
	panicked := make(chan interface{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer func() { panicked <- recover() }()
		txn.Abort()
	}()
	p := <-panicked
	close(tried)
	<-ended
	if p != errAbortWrongThread {
		t.Fatalf("Abort on another thread: panic %v, want errAbortWrongThread", p)
	}
	if err := env.Update(func(txn *Txn) error {
		_, err := txn.Get(db, []byte("k"))
		return err
	}); err != nil {
		t.Fatalf("after the refused Abort: %v", err)
	}
}
