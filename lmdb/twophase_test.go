package lmdb

// Two-phase commit (twophase.go): Txn.Prepare and Env.Rollback, in both
// data formats, with and without a lock file. Not in lmdb-go v1, which has
// no such API. rlmdb's tests/two_phase.rs is the model.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// twoPhaseCase is one environment shape the two-phase tests run in.
type twoPhaseCase struct {
	name  string
	f     Format
	flags uint
}

func twoPhaseCases(t *testing.T) []twoPhaseCase {
	cases := []twoPhaseCase{
		{"0.9", V09, 0}, {"1.0", V10, 0},
		{"0.9/NoLock", V09, NoLock}, {"1.0/NoLock", V10, NoLock},
	}
	if testFlags(0)&NoLock != 0 {
		// A build without shared locking runs the NoLock cases only.
		cases = cases[2:]
	}
	return cases
}

// openTwoPhase opens a new environment of c's shape in a temporary
// directory, with named databases allowed.
func openTwoPhase(t *testing.T, c twoPhaseCase) *Env {
	t.Helper()
	env, err := NewEnv()
	must(t, err)
	must(t, env.SetFormat(c.f))
	must(t, env.SetMaxDBs(8))
	must(t, env.Open(t.TempDir(), c.flags, 0o644))
	t.Cleanup(func() { env.Close() })
	return env
}

// put2 commits key = val in the main DB and returns the transaction's ID.
func put2(t *testing.T, env *Env, key, val string) uintptr {
	t.Helper()
	var id uintptr
	must(t, env.Update(func(txn *Txn) error {
		id = txn.ID()
		return txn.Put(1, []byte(key), []byte(val), 0)
	}))
	return id
}

// get2 reads key from the main DB in a new read transaction ("" if it is
// not there) and returns it with the snapshot's ID.
func get2(t *testing.T, env *Env, key string) (string, uintptr) {
	t.Helper()
	var v []byte
	var id uintptr
	must(t, env.View(func(txn *Txn) error {
		id = txn.ID()
		var err error
		v, err = txn.Get(1, []byte(key))
		if IsNotFound(err) {
			return nil
		}
		return err
	}))
	return string(v), id
}

func isErrno(err error, want Errno) bool {
	var e *OpError
	return errors.As(err, &e) && e.Errno == want
}

func isSys(err error, want syscall.Errno) bool {
	var e *OpError
	return errors.As(err, &e) && e.Errno == want
}

// TestPrepareCommit: Prepare writes the data pages but not the meta page;
// readers see the old snapshot until Commit, then the new one.
func TestPrepareCommit(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		for _, extra := range []uint{0, NoSync, NoMetaSync} {
			t.Run(fmt.Sprintf("%s/flags=%#x", c.name, extra), func(t *testing.T) {
				c := c
				c.flags |= extra
				env := openTwoPhase(t, c)
				put2(t, env, "k", "old")
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				txn, err := env.BeginTxn(nil, 0)
				must(t, err)
				must(t, txn.Put(1, []byte("k"), []byte("new"), 0))
				must(t, txn.Put(1, []byte("big"), make([]byte, 20000), 0))
				id := txn.ID()
				must(t, txn.Prepare())
				if txn.ID() != id {
					t.Errorf("ID after Prepare %d, want %d", txn.ID(), id)
				}
				if v, rid := get2(t, env, "k"); v != "old" || rid != id-1 {
					t.Errorf("between the phases: %q at %d, want old at %d", v, rid, id-1)
				}
				info, err := env.Info()
				must(t, err)
				if info.LastTxnID != int64(id-1) {
					t.Errorf("LastTxnID %d between the phases, want %d", info.LastTxnID, id-1)
				}
				must(t, txn.Commit())
				if v, rid := get2(t, env, "k"); v != "new" || rid != id {
					t.Errorf("after the commit: %q at %d, want new at %d", v, rid, id)
				}
			})
		}
	}
}

// TestPrepareAbort: an aborted prepared transaction changes nothing, and
// the next writer gets its ID again.
func TestPrepareAbort(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "old")
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			must(t, txn.Put(1, []byte("k"), []byte("new"), 0))
			id := txn.ID()
			must(t, txn.Prepare())
			txn.Abort()
			if v, _ := get2(t, env, "k"); v != "old" {
				t.Errorf("after the abort: %q, want old", v)
			}
			if next := put2(t, env, "k", "next"); next != id {
				t.Errorf("next writer's ID %d, want %d", next, id)
			}
			if v, _ := get2(t, env, "k"); v != "next" {
				t.Errorf("after the next commit: %q", v)
			}
		})
	}
}

// TestPrepareBlocks: after Prepare only Commit, Abort and ID work.
func TestPrepareBlocks(t *testing.T) {
	c := twoPhaseCases(t)[0]
	env := openTwoPhase(t, c)
	put2(t, env, "k", "old")
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	txn, err := env.BeginTxn(nil, 0)
	must(t, err)
	db, err := txn.OpenDBI("named", Create)
	must(t, err)
	must(t, txn.Put(db, []byte("a"), []byte("b"), 0))
	cur, err := txn.OpenCursor(1)
	must(t, err)
	if _, _, err := cur.Get(nil, nil, First); err != nil {
		t.Fatal(err)
	}
	must(t, txn.Prepare())

	if err := txn.Prepare(); !isErrno(err, TxnPending) {
		t.Errorf("second Prepare: %v, want MDB_TXN_PENDING", err)
	}
	bad := map[string]error{}
	_, bad["Get"] = txn.Get(1, []byte("k"))
	bad["Put"] = txn.Put(1, []byte("x"), []byte("y"), 0)
	bad["Del"] = txn.Del(1, []byte("k"), nil)
	_, bad["OpenCursor"] = txn.OpenCursor(1)
	_, bad["Stat"] = txn.Stat(1)
	_, bad["OpenDBI"] = txn.OpenDBI("other", Create)
	bad["Drop"] = txn.Drop(db, false)
	_, bad["BeginTxn child"] = env.BeginTxn(txn, 0)
	for op, err := range bad {
		if !isErrno(err, BadTxn) {
			t.Errorf("%s after Prepare: %v, want MDB_BAD_TXN", op, err)
		}
	}
	// The cursors are detached: EINVAL, as in rlmdb's C API.
	if _, _, err := cur.Get(nil, nil, Next); !IsErrnoSys(err, syscall.EINVAL) {
		t.Errorf("cursor Get after Prepare: %v, want EINVAL", err)
	}
	if err := cur.Put([]byte("x"), []byte("y"), 0); !IsErrnoSys(err, syscall.EINVAL) {
		t.Errorf("cursor Put after Prepare: %v, want EINVAL", err)
	}
	if cur.Txn() != nil {
		t.Error("Cursor.Txn after Prepare is not nil")
	}
	cur.Close()
	must(t, txn.Commit())
	must(t, env.View(func(txn *Txn) error {
		db, err := txn.OpenDBI("named", 0)
		if err != nil {
			return err
		}
		v, err := txn.Get(db, []byte("a"))
		if err == nil && string(v) != "b" {
			err = fmt.Errorf("named: %q", v)
		}
		return err
	}))
}

// TestPrepareInUpdate: in Update, the operation's return value after
// Prepare decides.
func TestPrepareInUpdate(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "old")
			no := errors.New("vote: no")
			err := env.Update(func(txn *Txn) error {
				if err := txn.Put(1, []byte("k"), []byte("aborted"), 0); err != nil {
					return err
				}
				if err := txn.Prepare(); err != nil {
					return err
				}
				return no
			})
			if err != no {
				t.Fatalf("Update with a no vote: %v", err)
			}
			if v, _ := get2(t, env, "k"); v != "old" {
				t.Errorf("after a no vote: %q", v)
			}
			var id uintptr
			must(t, env.Update(func(txn *Txn) error {
				if err := txn.Put(1, []byte("k"), []byte("committed"), 0); err != nil {
					return err
				}
				if err := txn.Prepare(); err != nil {
					return err
				}
				id = txn.ID()
				return nil
			}))
			if v, rid := get2(t, env, "k"); v != "committed" || rid != id {
				t.Errorf("after a yes vote: %q at %d, want committed at %d", v, rid, id)
			}
		})
	}
}

// TestPrepareEmpty: a transaction with nothing to write ends at Prepare;
// ID is 0, Commit returns nil, the writer lock is free and Rollback(0)
// is refused.
func TestPrepareEmpty(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			id := put2(t, env, "k", "old")
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			must(t, txn.Prepare())
			if txn.ID() != 0 {
				t.Errorf("ID after an empty Prepare: %d, want 0", txn.ID())
			}
			// The writer lock is free: another write transaction begins.
			done := make(chan uintptr)
			go func() { done <- put2(t, env, "k", "other") }()
			select {
			case got := <-done:
				if got != id+1 {
					t.Errorf("next writer's ID %d, want %d", got, id+1)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("writer lock still held after an empty Prepare")
			}
			// The ID it began with now belongs to that commit; the 0 that
			// ID reports cannot roll anything back.
			if err := env.Rollback(txn.ID()); !IsErrno(err, CantRollback) {
				t.Errorf("Rollback(ID) after an empty Prepare: %v, want CantRollback", err)
			}
			if v, _ := get2(t, env, "k"); v != "other" {
				t.Errorf("after the refused rollback: %q, want other", v)
			}
			if err := txn.Commit(); err != nil {
				t.Errorf("Commit after an empty Prepare: %v", err)
			}
			if err := txn.Commit(); !isSys(err, syscall.EINVAL) {
				t.Errorf("second Commit: %v, want EINVAL", err)
			}
			// Also in Update.
			must(t, env.Update(func(txn *Txn) error { return txn.Prepare() }))
		})
	}
}

// TestPrepareRefused: nested and read transactions cannot be prepared;
// nothing changes. A parent's active child is committed first.
func TestPrepareRefused(t *testing.T) {
	c := twoPhaseCases(t)[0]
	env := openTwoPhase(t, c)
	put2(t, env, "k", "old")
	must(t, env.View(func(txn *Txn) error {
		if err := txn.Prepare(); !isSys(err, syscall.EINVAL) {
			t.Errorf("read transaction: %v, want EINVAL", err)
		}
		return nil
	}))
	must(t, env.Update(func(txn *Txn) error {
		return txn.Sub(func(child *Txn) error {
			if err := child.Put(1, []byte("k"), []byte("child"), 0); err != nil {
				return err
			}
			if err := child.Prepare(); !isSys(err, syscall.EINVAL) {
				t.Errorf("nested transaction: %v, want EINVAL", err)
			}
			return nil
		})
	}))
	if v, _ := get2(t, env, "k"); v != "child" {
		t.Errorf("after a refused nested Prepare: %q, want child", v)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	txn, err := env.BeginTxn(nil, 0)
	must(t, err)
	child, err := env.BeginTxn(txn, 0)
	must(t, err)
	must(t, child.Put(1, []byte("k"), []byte("from child"), 0))
	must(t, txn.Prepare())
	if err := child.Put(1, []byte("x"), nil, 0); !isSys(err, syscall.EINVAL) {
		t.Errorf("child after its parent's Prepare: %v, want EINVAL", err)
	}
	must(t, txn.Commit())
	if v, _ := get2(t, env, "k"); v != "from child" {
		t.Errorf("active child: %q, want from child", v)
	}
}

// TestPrepareHoldsWriter: a prepared transaction keeps the writer lock.
func TestPrepareHoldsWriter(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			must(t, txn.Put(1, []byte("k"), []byte("prepared"), 0))
			must(t, txn.Prepare())
			if err := env.SetMapSize(64 << 20); !isSys(err, syscall.EINVAL) {
				t.Errorf("SetMapSize while prepared: %v, want EINVAL", err)
			}
			done := make(chan string)
			go func() {
				put2(t, env, "k", "after")
				v, _ := get2(t, env, "k")
				done <- v
			}()
			select {
			case v := <-done:
				t.Fatalf("a writer committed (%q) while a transaction was prepared", v)
			case <-time.After(200 * time.Millisecond):
			}
			must(t, txn.Commit())
			if v := <-done; v != "after" {
				t.Errorf("waiting writer: %q", v)
			}
		})
	}
}

// TestRollback: a rollback brings the previous snapshot back, the next
// commit reuses the ID, and a second rollback in a row is refused (after
// even and odd IDs).
func TestRollback(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		for _, odd := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/odd=%v", c.name, odd), func(t *testing.T) {
				env := openTwoPhase(t, c)
				last := put2(t, env, "k", "before")
				if (last+1)&1 == 1 != odd {
					// Give the rolled-back ID the case's parity.
					last = put2(t, env, "k", "before")
				}
				var id uintptr
				must(t, env.Update(func(txn *Txn) error {
					if err := txn.Put(1, []byte("k"), []byte("rolled back"), 0); err != nil {
						return err
					}
					if _, err := txn.OpenDBI("created", Create); err != nil {
						return err
					}
					if err := txn.Prepare(); err != nil {
						return err
					}
					id = txn.ID()
					return nil
				}))
				if id != last+1 {
					t.Fatalf("ID %d, want %d", id, last+1)
				}
				if err := env.Rollback(id + 1); !isErrno(err, CantRollback) {
					t.Errorf("Rollback of a later ID: %v, want MDB_CANT_ROLLBACK", err)
				}
				if err := env.Rollback(id - 1); !isErrno(err, CantRollback) {
					t.Errorf("Rollback of an older ID: %v, want MDB_CANT_ROLLBACK", err)
				}
				if n := mainEntries(t, env); n != 2 {
					t.Fatalf("%d main DB entries before the rollback, want 2 (k and the new database)", n)
				}
				must(t, env.Rollback(id))
				if v, rid := get2(t, env, "k"); v != "before" || rid != last {
					t.Errorf("after the rollback: %q at %d, want before at %d", v, rid, last)
				}
				info, err := env.Info()
				must(t, err)
				if info.LastTxnID != int64(last) {
					t.Errorf("LastTxnID %d after the rollback, want %d", info.LastTxnID, last)
				}
				if err := env.Rollback(last); !isErrno(err, CantRollback) {
					t.Errorf("second rollback in a row: %v, want MDB_CANT_ROLLBACK", err)
				}
				if err := env.Rollback(id); !isErrno(err, CantRollback) {
					t.Errorf("same rollback again: %v, want MDB_CANT_ROLLBACK", err)
				}
				// The rolled-back database's record is gone from the main DB
				// (its handle stays open, TestRollbackHandle).
				if n := mainEntries(t, env); n != 1 {
					t.Errorf("%d main DB entries after the rollback, want 1", n)
				}
				if next := put2(t, env, "k", "next"); next != id {
					t.Errorf("next commit's ID %d, want %d", next, id)
				}
				if v, _ := get2(t, env, "k"); v != "next" {
					t.Errorf("after the next commit: %q", v)
				}
				// The next commit can be rolled back again.
				must(t, env.Rollback(id))
				if v, _ := get2(t, env, "k"); v != "before" {
					t.Errorf("after the second rollback: %q", v)
				}
			})
		}
	}
}

// TestRollbackHandle: a DBI the rolled-back transaction created stays
// open but its database is gone (MDB_BAD_DBI, as in C).
func TestRollbackHandle(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "v")
			var db DBI
			var id uintptr
			must(t, env.Update(func(txn *Txn) error {
				var err error
				if db, err = txn.OpenDBI("created", Create); err != nil {
					return err
				}
				id = txn.ID()
				return txn.Put(db, []byte("a"), []byte("b"), 0)
			}))
			must(t, env.Rollback(id))
			err := env.View(func(txn *Txn) error {
				_, err := txn.Get(db, []byte("a"))
				return err
			})
			if !isErrno(err, BadDBI) {
				t.Errorf("handle of a rolled-back database: %v, want MDB_BAD_DBI", err)
			}
		})
	}
}

// TestRollbackFirstCommit: there is nothing before the first commit.
func TestRollbackFirstCommit(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			id := put2(t, env, "k", "v")
			if err := env.Rollback(id); !isErrno(err, CantRollback) {
				t.Errorf("Rollback of the first commit: %v, want MDB_CANT_ROLLBACK", err)
			}
			if err := env.Rollback(0); !isErrno(err, CantRollback) {
				t.Errorf("Rollback(0): %v, want MDB_CANT_ROLLBACK", err)
			}
		})
	}
}

// TestRollbackReader: a reader of the snapshot stops the rollback (C does
// not check, rlmdb KNOWN_C_BUGS.md row 63); once it ends, the rollback
// works.
func TestRollbackReader(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "v1")
			id := put2(t, env, "k", "v2")
			r, err := env.BeginTxn(nil, Readonly)
			must(t, err)
			if r.ID() != id {
				t.Fatalf("reader at %d, want %d", r.ID(), id)
			}
			if err := env.Rollback(id); !isErrno(err, CantRollback) {
				t.Errorf("Rollback under a reader: %v, want MDB_CANT_ROLLBACK", err)
			}
			// Nothing changed: new readers still take id.
			if v, rid := get2(t, env, "k"); v != "v2" || rid != id {
				t.Errorf("after a refused rollback: %q at %d", v, rid)
			}
			r.Reset()
			must(t, env.Rollback(id))
			must(t, r.Renew())
			if r.ID() != id-1 {
				t.Errorf("renewed reader at %d, want %d", r.ID(), id-1)
			}
			v, err := r.Get(1, []byte("k"))
			if err != nil || string(v) != "v1" {
				t.Errorf("renewed reader: %q, %v", v, err)
			}
			r.Abort()
		})
	}
}

// TestRollbackReadOnly: EACCES for a read-only environment.
func TestRollbackReadOnly(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "v1")
			id := put2(t, env, "k", "v2")
			path, err := env.Path()
			must(t, err)
			must(t, env.Close())
			ro, err := NewEnv()
			must(t, err)
			defer ro.Close()
			must(t, ro.Open(path, c.flags|Readonly, 0o644))
			if err := ro.Rollback(id); !isSys(err, syscall.EACCES) {
				t.Errorf("read-only Rollback: %v, want EACCES", err)
			}
		})
	}
}

// TestRollbackClosed: Rollback of an environment that is not open.
func TestRollbackClosed(t *testing.T) {
	env, err := NewEnv()
	must(t, err)
	if err := env.Rollback(1); err == nil {
		t.Error("Rollback before Open succeeded")
	}
	must(t, env.Open(t.TempDir(), testFlags(0), 0o644))
	must(t, env.Close())
	if err := env.Rollback(1); err == nil {
		t.Error("Rollback after Close succeeded")
	}
}

// TestRollbackMetaPage: the page a rollback writes is C 1.0's: zero DB
// records but the free DB's page size and flags, mm_last_pg 2^64-1 and
// mm_txnid txnid & 1; the other meta page is untouched.
func TestRollbackMetaPage(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "v1")
			id := put2(t, env, "k", "v2")
			path, err := env.Path()
			must(t, err)
			file := filepath.Join(path, "data.mdb")
			before, err := os.ReadFile(file)
			must(t, err)
			must(t, env.Rollback(id))
			after, err := os.ReadFile(file)
			must(t, err)
			ps := pageSizeOf(t, before)
			page := int(id & 1)
			other := page ^ 1
			if string(before[other*ps:(other+1)*ps]) != string(after[other*ps:(other+1)*ps]) {
				t.Error("the previous meta page changed")
			}
			if string(before[2*ps:]) != string(after[2*ps:]) {
				t.Error("data pages changed")
			}
			m := metaOf(t, after[page*ps:(page+1)*ps], c.f)
			if m.lastPgno != ^uint64(0) || m.txnid != uint64(id&1) {
				t.Errorf("rolled-back meta: last page %#x, txnid %d", m.lastPgno, m.txnid)
			}
			if m.mainRoot != 0 || m.freeRoot != 0 || m.mainEntries != 0 {
				t.Errorf("rolled-back meta: records not zero: %+v", m)
			}
			if m.freePad != uint32(ps) {
				t.Errorf("rolled-back meta: free DB md_pad %d, want the page size %d", m.freePad, ps)
			}
		})
	}
}

// mainEntries is the number of entries in the main DB.
func mainEntries(t *testing.T, env *Env) uint64 {
	t.Helper()
	var n uint64
	must(t, env.View(func(txn *Txn) error {
		st, err := txn.Stat(1)
		if err == nil {
			n = st.Entries
		}
		return err
	}))
	return n
}

// pageSizeOf is the page size in meta page 0 of a data file's bytes (the
// free DB's md_pad).
func pageSizeOf(t *testing.T, file []byte) int {
	t.Helper()
	for _, f := range []format.Format{format.V09, format.V10} {
		if m, ok := format.ReadMeta(file[f.Layout().MetaOffset():]); ok && m.Magic == format.Magic && m.Version == f.Layout().DataVersion {
			return int(m.DBs[format.FreeDBI].Pad)
		}
	}
	t.Fatal("no meta page")
	return 0
}

// rawMeta is what TestRollbackMetaPage checks of a meta page.
type rawMeta struct {
	lastPgno, txnid    uint64
	freeRoot, mainRoot uint64
	mainEntries        uint64
	freePad            uint32
}

func metaOf(t *testing.T, page []byte, f Format) rawMeta {
	t.Helper()
	m, ok := format.ReadMeta(page[format.Format(f).Layout().MetaOffset():])
	if !ok || m.Magic != format.Magic {
		t.Fatal("not a meta page")
	}
	return rawMeta{
		lastPgno: m.LastPgno, txnid: m.TxnID,
		freeRoot: m.DBs[format.FreeDBI].Root, mainRoot: m.DBs[format.MainDBI].Root,
		mainEntries: m.DBs[format.MainDBI].Entries,
		freePad:     m.DBs[format.FreeDBI].Pad,
	}
}

// TestRollbackByOtherProcess: another process rolls back this process's
// commit, and then commits a transaction with the same ID or not.
//
// With a commit, this process's next write transaction builds on the
// other's, not on the meta page it wrote itself (rlmdb 328d805: the engine
// read its own last meta page again only when the lock file named another
// txnid). Without one, this process's readers take the snapshot before;
// without a lock file they adopt the older newest meta page, where they
// failed with MDB_CORRUPTED.
func TestRollbackByOtherProcess(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		for _, commit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/commit=%v", c.name, commit), func(t *testing.T) {
				if c.flags&NoLock == 0 {
					requireLockFile(t)
				}
				env := openTwoPhase(t, c)
				path, err := env.Path()
				must(t, err)
				put2(t, env, "k", "v1")
				id := put2(t, env, "mine", "rolled back")
				mode := fmt.Sprintf("rollback-only:%d", id)
				if commit {
					mode = fmt.Sprintf("rollback:%d", id)
				}
				if c.flags&NoLock != 0 {
					// NoLock leaves keeping the processes apart to the
					// caller: this one has no transaction while the other
					// runs.
					mode = "nolock-" + mode
				}
				h := startHelper(t, mode, path)
				fmt.Fprintln(h.stdin)
				if res := h.line(t, 30*time.Second); res != "RESULT <nil>" {
					t.Fatalf("helper: %s", res)
				}
				h.stdin.Close()
				<-h.done
				want, wantID := "", id-1
				if commit {
					want, wantID = "yes", id
				}
				if v, rid := get2(t, env, "helper"); v != want || rid != wantID {
					t.Errorf("reader after the other process: %q at %d, want %q at %d", v, rid, want, wantID)
				}
				if v, _ := get2(t, env, "mine"); v != "" {
					t.Errorf("rolled-back key: %q", v)
				}
				if next := put2(t, env, "k", "v2"); next != wantID+1 {
					t.Errorf("next commit %d, want %d", next, wantID+1)
				}
				if v, _ := get2(t, env, "helper"); v != want {
					t.Errorf("after this process's next commit, the other's key: %q", v)
				}
				if v, _ := get2(t, env, "mine"); v != "" {
					t.Errorf("after this process's next commit, the rolled-back key: %q", v)
				}
			})
		}
	}
}

// TestRollbackSameSnapshot: a rollback is refused (CantRollback, nothing
// written) when the previous meta page holds the same snapshot as the
// newest one, as a commit that split its free pages leaves them (rlmdb
// d4dbc84): the rollback would change no data. The file is made by hand:
// the newest meta page is copied into the other one with the txnid before.
func TestRollbackSameSnapshot(t *testing.T) {
	for _, c := range twoPhaseCases(t) {
		t.Run(c.name, func(t *testing.T) {
			env := openTwoPhase(t, c)
			put2(t, env, "k", "v1")
			id := put2(t, env, "k", "v2")
			path, err := env.Path()
			must(t, err)
			must(t, env.Close())
			file := filepath.Join(path, "data.mdb")
			b, err := os.ReadFile(file)
			must(t, err)
			ps := pageSizeOf(t, b)
			off := format.Format(c.f).Layout().MetaOffset()
			newest := int(id & 1)
			m, ok := format.ReadMeta(b[newest*ps+off:])
			if !ok || m.TxnID != uint64(id) {
				t.Fatalf("meta page %d: txnid %d, want %d", newest, m.TxnID, id)
			}
			m.TxnID--
			m.Write(b[(newest^1)*ps+off:])
			must(t, os.WriteFile(file, b, 0o644))

			env2, err := NewEnv()
			must(t, err)
			defer env2.Close()
			must(t, env2.Open(path, c.flags, 0o644))
			if err := env2.Rollback(id); !isErrno(err, CantRollback) {
				t.Errorf("Rollback to the same snapshot: %v, want MDB_CANT_ROLLBACK", err)
			}
			after, err := os.ReadFile(file)
			must(t, err)
			if string(after) != string(b) {
				t.Error("the refused rollback changed the file")
			}
			if v, rid := get2(t, env2, "k"); v != "v2" || rid != id {
				t.Errorf("after the refused rollback: %q at %d, want v2 at %d", v, rid, id)
			}
		})
	}
}
