package lmdb

// Tests of ErrTxnWrongThread: a write transaction committed on another OS
// thread than the one that began it (DEVIATIONS.md "Write transactions and
// threads").

import (
	"errors"
	"os"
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
// of Linux and FreeBSD, Windows mutexes), Commit on another thread returns
// the error and commits nothing (rlmdb 485e1314); the mutex is recovered
// once the beginning thread ends. (illumos and Solaris: not checked, see
// ErrTxnWrongThread.)
func TestTxn_Commit_wrongThread(t *testing.T) {
	requireLockFile(t)
	switch runtime.GOOS {
	case "linux", "freebsd", "windows":
	default:
		t.Skip("the writer lock is a semaphore, which belongs to no thread, or the thread is not checked")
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
	case "linux", "freebsd", "windows":
	default:
		t.Skip("the writer lock is a semaphore, which belongs to no thread, or the thread is not checked")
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
