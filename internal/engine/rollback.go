// Env.Rollback: LMDB 1.0's mdb_env_rollback (mdb.c 1.0 line 4668), the
// undo of the last commit for two-phase commit protocols (the first phase
// is Txn.Prepare). rlmdb core/rollback.rs.
//
// The two meta pages hold the two newest snapshots, transaction N on page
// N % 2. A rollback of N overwrites page N % 2 with a meta page that holds
// no snapshot, so the other page, N - 1, is the newest again: for every
// reader and writer that comes later, C's of either release, rlmdb's or
// ours, the commit of N never happened. The page written is C's, byte for
// byte: the tail mdb_env_write_meta writes (from mm_mapsize on) of a
// transaction whose MDB_db records are zero but for the page size and the
// environment flags kept in the free DB's record (md_pad, md_flags), with
// mm_last_pg the (pgno_t)-1 of mt_next_pgno - 1 with mt_next_pgno 0,
// mm_txnid N & 1 (C's txn.mt_txnid = txnid & 1, which selects the page)
// and the map size of a commit; magic and version stay. Then mti_txnid
// names N - 1.
//
// An environment opened with MDB_PREVSNAPSHOT that has not committed yet
// presents N - 1 already; the rollback of N writes the same page and
// publishes the same txnid, and then ends the flag, as the first commit
// would. C keeps the flag, whose rule (the older meta page) then picks the
// page the rollback wrote (rlmdb KNOWN_C_BUGS.md row 71, b629dcb).
//
// What rlmdb adds to C's checks (rlmdb KNOWN_C_BUGS.md rows 62 and 63):
// the previous meta page must hold a committed snapshot (after the
// rollback of an odd N, C's own meta page has mm_txnid 1, which C's check
// takes for a snapshot), it must hold another snapshot than the newest
// one (else the rollback would change no data), and no reader may still
// use N.
//
// The order is chosen for readers that begin meanwhile (they take no
// lock): first mti_txnid names N - 1, so new readers take that snapshot,
// whose meta page is not touched; then the reader table is checked for N;
// only then is page N % 2 written. A reader stores the txnid it read in
// its slot and reads mti_txnid again before it uses the snapshot
// (ITS#7970, LockRegion.PublishCurrentTxnID), and all of these are
// sequentially consistent: a reader that ends up using N stored it before
// mti_txnid changed, so the check sees it (and puts mti_txnid back). C
// writes the page first and publishes N & 1 on the way
// (mdb_env_write_meta), which a reader beginning then takes for its
// snapshot (row 64). The files and the lock file end up as C leaves them.

package engine

import (
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// Rollback is LMDB 1.0's mdb_env_rollback: undo the last commit,
// transaction txnid, so that the snapshot before it is the current one
// again (see the file comment). It takes the writer lock for its duration,
// as a write transaction does, so the caller must not have a write
// transaction open on its goroutine. Errors:
//
//   - MDB_CANT_ROLLBACK, nothing written: the newest snapshot is not
//     txnid, there is no committed snapshot before it (the first commit,
//     or a second rollback in a row), or a read transaction uses txnid (in
//     the lock file, also of other processes; without one, of this
//     process; a dead reader's slot counts until ReaderCheck clears it).
//   - MDB_CANT_ROLLBACK, nothing written: the previous meta page holds the
//     same snapshot as the newest one (the same DB records and last page),
//     so the rollback would change no data. Not in C, which rolls back to
//     the same data and reports success (rlmdb d4dbc84).
//   - EACCES for a read-only environment (C fails writing, with EBADF,
//     and goes MDB_PANIC).
//   - EINVAL after Close.
//   - An I/O error if the page cannot be written or synced: the old meta
//     page is written back whole (C writes back only its txnid and last
//     page, over the zeroed records: row 64) and the environment is
//     unusable (MDB_PANIC), as after a failed commit.
//
// With MDB_PREVSNAPSHOT, before the environment's first commit, it reads
// the previous snapshot and reports its txnid (Info), one less than the
// newest commit: the meta pages hold consecutive txnids, so the txnid to
// roll back is the reported one plus one. The rollback is the one without
// the flag (the same checks, the same page written, the previous txnid
// published), after which the flag ends as after the first commit: the
// exclusive lock on the lock file is shared, and the environment reports
// and reads the snapshot that is now the newest, the one it read already.
// A rollback of the reported txnid fails, as it is not the newest commit;
// a read-only handle keeps the flag (EACCES). A failed rollback puts back
// the txnid that was published before it (with the flag, N - 1). C keeps
// the flag, which then picks the page the rollback wrote, without a
// snapshot, until the next commit (rlmdb KNOWN_C_BUGS.md row 71).
func (e *Env) Rollback(txnid uint64) error {
	if e.isReadOnly() {
		return syscall.EACCES
	}
	if e.writerOnThisThread() {
		// It would wait for the writer lock of this thread's own write
		// transaction, or, where the lock lets its owner take it again,
		// undo the snapshot that transaction builds on (thread.go; rlmdb
		// 8078a0cc refuses it everywhere, also on Windows).
		return syscall.EDEADLK
	}
	pin, err := e.pin()
	if err != nil {
		return err
	}
	defer pin.Release()
	e.writerMu.Lock()
	defer e.writerMu.Unlock()
	if err := e.lockWriter(pin); err != nil {
		return err
	}
	// Same goroutine as LockWriter, so the unlock cannot fail.
	defer func() { _ = e.lock.UnlockWriter() }()
	// The current map: SetMapSize may have replaced the pinned one before
	// the writer lock was ours; Close may have happened (EINVAL).
	m, err := e.pin()
	if err != nil {
		return err
	}
	defer m.Release()
	var metas [2]format.Meta
	for i := range metas {
		if metas[i], err = e.readMetaIn(m, i); err != nil {
			return err
		}
	}
	newest := format.PickNewest(&metas)
	current, previous := metas[newest], metas[newest^1]
	// C's check.
	if previous.TxnID == 0 || current.TxnID != txnid {
		return format.CantRollback
	}
	// Not in C: the previous page must be a snapshot (not the page a
	// rollback wrote, row 62), and the newest one where its txnid puts it
	// (a damaged file could hold equal txnids, and the page written would
	// then be the previous one).
	if !holdsSnapshot(&previous) || newest != int(txnid&1) {
		return format.CantRollback
	}
	// Not in C: a rollback that would leave the data as it is (the
	// previous page holds the same snapshot) is not an undo, which a
	// two-phase commit would take for one. C rolls back and reports
	// success.
	if previous.DBs == current.DBs && previous.LastPgno == current.LastPgno {
		return format.CantRollback
	}
	// New readers take the previous snapshot from here on; then no reader
	// may be left on txnid (see the file comment). A failure puts back what
	// was published: txnid, or with MDB_PREVSNAPSHOT the previous one
	// already.
	published := e.lock.TxnID()
	e.lock.SetTxnID(previous.TxnID)
	if e.readerPins(txnid) {
		e.lock.SetTxnID(published)
		return format.CantRollback
	}
	free := current.DBs[format.FreeDBI]
	rolledBack := format.Meta{
		Magic:   format.Magic,
		Version: e.layout.DataVersion,
		// mdb_env_write_meta: the other page's map size, or this process's
		// if that is larger.
		MapSize: max(previous.MapSize, uint64(e.mapSize.Load())),
		DBs:     [2]format.DB{{Pad: free.Pad, Flags: free.Flags}},
		// mt_next_pgno - 1 with mt_next_pgno 0.
		LastPgno: ^uint64(0),
		TxnID:    txnid & 1,
	}
	var buf [format.MetaSize]byte
	if err := e.writeMetaPage(m, newest, &rolledBack, &current, &buf, false); err != nil {
		e.lock.SetTxnID(published)
		return err
	}
	// With MDB_PREVSNAPSHOT the environment stepped back from txnid
	// already, and now it is gone: the flag has done its work. End it as
	// the first commit does (share the lock, report the newest meta page);
	// C keeps it (row 71).
	return e.endPrevSnapshot(previous.TxnID)
}

// readerPins reports whether a read transaction uses snapshot txnid: an
// occupied slot of the reader table (without a lock file, the in-memory
// table of this process) holds it. The slots FindOldest looks at.
func (e *Env) readerPins(txnid uint64) bool {
	for _, r := range e.lock.ReaderList() {
		if r.TxnID == txnid {
			return true
		}
	}
	return false
}

// holdsSnapshot reports whether meta holds a snapshot a commit wrote: its
// last page covers the meta pages and is not the (pgno_t)-1 of a page a
// rollback wrote (the condition under which setSnapshot takes a snapshot,
// rlmdb KNOWN_C_BUGS.md row 49).
func holdsSnapshot(meta *format.Meta) bool {
	return meta.LastPgno >= format.NumMetas-1 && meta.LastPgno != ^uint64(0)
}
