// Two-phase commit: LMDB 1.0's mdb_txn_prepare and mdb_env_rollback, for
// both data formats (rlmdb's RwTxn::prepare and Environment::rollback;
// the engine's Txn.Prepare and Env.Rollback). lmdb-go v1 and v2 have no
// API for them; this one is lmdb-go's habit of mirroring C (DEVIATIONS.md,
// "Two-phase commit").

package lmdb

import (
	"runtime"
)

// Prepare writes the changes of a write transaction to the data file but
// does not commit them: the first phase of a two-phase commit.  The data
// pages are written and synced (unless NoSync), the meta page that would
// make them the current snapshot is not.  Read transactions keep seeing
// the snapshot txn began from.  If the process dies before Commit, nothing
// is committed and nothing is lost.
//
// After Prepare only Commit (the second phase: it writes the meta page),
// Abort and ID may be used.  Every other method fails with BadTxn, a
// second Prepare with TxnPending, and the transaction's cursors with
// EINVAL (as rlmdb's C API; Close works).  The
// transaction keeps the writer lock until it ends, so every other writer,
// in this process and in other processes, waits meanwhile; read
// transactions are not blocked.  As for any write transaction, Prepare,
// Commit and Abort must run on the OS thread that began it (see
// ErrTxnWrongThread): on another thread, where the writer mutex belongs to
// a thread, Prepare returns an error wrapping ErrTxnWrongThread and leaves
// the transaction open.
//
// Prepare does not end the transaction, so it may be called in Update,
// UpdateLocked and RunTxn: the transaction is then committed if the
// operation returns nil and aborted otherwise, which makes the
// operation's return value the vote:
//
//	err := env.Update(func(txn *lmdb.Txn) error {
//		// ... writes ...
//		if err := txn.Prepare(); err != nil {
//			return err
//		}
//		id = txn.ID()
//		return coordinator.Vote(id) // nil: committed; error: aborted
//	})
//
// After Prepare, ID is the ID the commit publishes, the one Rollback
// takes.  With the opt-in feature split-freelist (Env.EnableFeature) it
// can be higher than the ID the transaction had before: a transaction that
// freed many pages saves them in several free-list records, one ID each,
// and commits under a higher ID.  Only Prepare decides this, so a program
// that needs the ID its commit publishes reads it after Prepare; such a
// commit cannot be rolled back, so a program that needs the undo aborts
// when the ID rose (returns an error from the operation above).
//
// A transaction with nothing to write ends at Prepare as an empty commit:
// nothing is written, the writer lock is released, ID returns 0 and Commit
// returns nil.  No write transaction commits under ID 0, so 0 after a
// successful Prepare says that nothing will be committed: the ID the
// transaction began with goes to the next writer, and Rollback(0) always
// returns CantRollback, so a coordinator that passes it on cannot undo
// another commit.  (rlmdb reports the ID the transaction began with.)  A Prepare that fails (ENOSPC, EIO) aborts the transaction.
// An active nested transaction is committed first, as Commit does.  A
// nested transaction cannot be prepared (EINVAL, nothing changes; its
// changes are written with its top-level transaction), nor can a read
// transaction (EINVAL).
//
// See mdb_txn_prepare.
func (txn *Txn) Prepare() error {
	if txn.invalid() || txn.readonly {
		return errInvalid("mdb_txn_prepare")
	}
	ended, err := txn._txn.Prepare()
	switch {
	case ended:
		// Over (failed, or nothing to write): the engine ended it and its
		// children, as Commit does.
		txn.emptyPrepared = err == nil
		runtime.SetFinalizer(txn, nil)
		txn.clearTxn()
	case err == nil:
		// The engine closed the cursors (mdb_cursors_close) and committed
		// an active child.
		txn.cursors.DetachAll()
		txn.endChildren()
	}
	return operr("mdb_txn_prepare", err)
}

// Rollback undoes the most recent commit of the environment, the
// transaction whose ID is id (Txn.ID after Prepare, which is the ID the
// transaction had all along unless split-freelist raised it), so that the
// snapshot before it is the current one again.  It exists for two-phase
// commit protocols: when the local transaction has committed but another
// participant that had prepared fails to commit, the local commit is taken
// back.
//
// Rollback works only once in a row, only on the newest commit, and only
// while no read transaction (of any process using the lock file) uses the
// snapshot of id; otherwise it returns CantRollback and writes nothing.  A
// reader slot of a process that died counts until ReaderCheck clears it.
// It also returns CantRollback if the snapshot before id holds the same
// data as id's (the same database records and last page), where a
// rollback would change nothing: C rolls back to the same data and
// reports success, which a two-phase commit would take for an undo.
// That is how a commit that split its freed pages over several free-list
// records (the opt-in feature split-freelist, see Prepare) leaves the
// meta pages, so such a commit cannot be rolled back.
// Once rolled back, the pages of that commit are free again and the next
// commit gets id again.  A DBI the rolled-back transaction created stays
// open but names a database that does not exist; using it fails with
// BadDBI.
//
// Rollback takes the writer lock for its duration, so it waits while a
// write transaction of this or another process is open.  On a goroutine
// that has a write transaction of env open it returns EDEADLK, as a
// second write transaction does, as rlmdb's C API (C waits for ever with
// a lock file; with NoLock, or on Windows, it rolls back the snapshot the
// open transaction builds on).  Without a lock file on OpenBSD, illumos
// and Solaris, where threads have no ids to compare, it waits for ever.
// It returns EACCES for a read-only
// environment.  If the meta page cannot be written, the old one is put back
// and every later transaction fails with Panic, as after a failed commit.
//
// See mdb_env_rollback.
func (env *Env) Rollback(id uintptr) error {
	// No closeLock while waiting for the writer lock, as BeginTxn: Close
	// may wait for a writer, and the engine keeps the environment until
	// Rollback is done.
	e := env.eng.Load()
	if e == nil {
		env.closeLock.RLock()
		defer env.closeLock.RUnlock()
		if _, err := env.engine(); err != nil {
			return err
		}
		return errInvalid("mdb_env_rollback")
	}
	return operr("mdb_env_rollback", e.Rollback(uint64(id)))
}
