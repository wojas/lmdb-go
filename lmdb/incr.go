// Incremental backups: LMDB 1.0's mdb_env_incr_dump, mdb_env_incr_dumpfd
// and mdb_env_incr_loadfd, for LMDB 1.0 environments (rlmdb's
// Environment::incr_dump, incr_dump_to_path and incr_load; the engine's
// Env.IncrDump, IncrDumpFD and IncrLoadFD). lmdb-go v1 and v2 have no API
// for them; this one follows Copy and CopyFD (DEVIATIONS.md, "Incremental
// backups").

package lmdb

// IncrDump writes an incremental dump of env since transaction txnid to a
// new file at path: the meta pages and every page that transactions after
// txnid wrote, as the data file holds them.  path names the file itself
// (not a directory, whatever NoSubdir says), which must not exist yet; if
// the dump fails, the file stays with what was written.
//
// txnid is normally the ID of the last transaction an earlier backup holds
// (Info's LastTxnID when it was taken): the dump then turns a copy of the
// environment made then (Copy), with the dumps between applied in order,
// into the environment as it is now (IncrLoadFD).  0 dumps every page, a
// full backup that IncrLoadFD applies to an empty environment.  A dump
// since the current transaction is empty.
//
// The dump shows the snapshot current when it began; write transactions
// may continue meanwhile.  It waits for an active write transaction first,
// as Copy does; on a goroutine that has a write transaction of env open
// it returns EDEADLK and creates no file, as a plain Copy and Rollback do
// (rlmdb's C API), except on Windows with a lock file, where the dump and
// the copy work, as in C.  While the environment has PrevSnapshot the dump is
// one of the previous snapshot, without the latest commit's meta page and
// pages, as a plain copy is then (C 1.0's holds them, cut off at the
// previous snapshot's end).
//
// Incremental backups need LMDB 1.0 environments (Format V10), whose pages
// record the transaction that wrote them: ENOTSUP for an LMDB 0.9 one,
// before the file is created.  The dump is C LMDB 1.0's byte for byte,
// except that C's also holds stale free pages it takes for pages, which
// this one leaves out (DEVIATIONS.md, "Incremental backups").
//
// See mdb_env_incr_dump.
func (env *Env) IncrDump(path string, txnid uintptr) error {
	e, err := env.copySource()
	if err != nil {
		return err
	}
	return operr("mdb_env_incr_dump", e.IncrDump(path, uint64(txnid)))
}

// IncrDumpFD writes an incremental dump of env since transaction txnid to
// the file descriptor fd (or Windows file handle), from its current
// position, as IncrDump writes it to a file.  fd stays open and is not
// synced.  A descriptor that cannot be used fails with the error of the
// first write, as in C: none if there is nothing to write.
//
// See mdb_env_incr_dumpfd.
func (env *Env) IncrDumpFD(fd uintptr, txnid uintptr) error {
	e, err := env.copySource()
	if err != nil {
		return err
	}
	return operr("mdb_env_incr_dumpfd", e.IncrDumpFD(fd, uint64(txnid)))
}

// IncrLoadFD applies the incremental dumps read from the file descriptor
// fd (or Windows file handle), from its current position to its end, to
// env's data file: each page is written where its header says.  Applied
// in order to a copy of an environment, the dumps of IncrDump and
// IncrDumpFD (or C LMDB 1.0's mdb_dump -i) make it that environment as it
// was when the last dump began.  fd stays open.
//
// Each dump's meta pages are written after its pages, each step synced
// whatever NoSync says, so a load that stops early (an error, a crash)
// leaves the copy's own snapshot current, whole if the dump spans at most
// two transactions after it; loading the same dumps again completes it.
// The format has neither a count nor a checksum: a dump cut at a page
// boundary loads as if it were whole.  Load onto a copy that can be thrown
// away, or keep the copy until the load has succeeded.
//
// The load needs the environment to itself.  It returns EBUSY while a
// write transaction of env is open, or while a read transaction pins a
// snapshot: of any process using the lock file (a dead process's reader
// counts until ReaderCheck clears it), and without a lock file (NoLock) of
// any Env of the file in this process.  A reset read transaction may stay:
// it renews on the loaded snapshot.  The load waits for a write
// transaction of another process to end and holds the writer lock until it
// is done; the transactions of this process that begin meanwhile wait for
// it.  Afterwards the loaded snapshot is the current one, for this process
// and for the processes that use the environment, and PrevSnapshot ends as
// at a commit (a load that wrote no meta page leaves both as they were).
// If the loaded snapshot
// needs a larger map, the next transaction fails with MapResized until
// SetMapSize(0) adopts the loaded map size.  NoLock and WriteMap need not
// be set.
//
// Errors: ENOTSUP for an LMDB 0.9 environment; the error of the first
// write for a read-only one (EBADF on Unix); the input's read errors
// (EBADF for an unusable descriptor), and EIO if it ends inside a page;
// Corrupted for a page record that cannot be one (an empty overflow run,
// a run starting at a meta page, a page past the map size of the
// environment, its file and the dump).  The pages before a failure stay
// written.
//
// See mdb_env_incr_loadfd.
func (env *Env) IncrLoadFD(fd uintptr) error {
	e, err := env.copySource()
	if err != nil {
		return err
	}
	return operr("mdb_env_incr_loadfd", e.IncrLoadFD(fd))
}
