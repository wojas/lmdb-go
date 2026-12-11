// Committing a write transaction: mdb_txn_commit (mdb.c line 3791),
// mdb_page_flush (line 3394) and mdb_env_write_meta (line 3935), and LMDB
// 1.0's two-phase commit, which splits _mdb_txn_commit before the meta
// page write (mdb_txn_prepare, mdb.c 1.0 line 4659; see Txn.Prepare)
// (rlmdb core/commit.rs).
//
// The order matters for crash safety and concurrent readers, and is C's:
//
//  1. store the MDB_db record of every named DB changed in this
//     transaction in the main DB (F_SUBDATA nodes);
//  2. save the free list (freelistSave);
//  3. write all dirty pages in page order, contiguous runs batched;
//  4. fdatasync the data file (F_FULLFSYNC on macOS), unless MDB_NOSYNC;
//  5. write the tail of meta page txnid % 2 (from mm_mapsize on) through
//     the O_DSYNC descriptor (unless MDB_NOSYNC/MDB_NOMETASYNC): only now
//     does the new snapshot exist on disk;
//  6. publish the txnid in the lock file, so new readers pick it up;
//  7. with MDB_PREVSNAPSHOT, share the exclusive lock and clear the flag
//     (Env.endPrevSnapshot).
//
// A commit that split the pages it freed over several free-list records
// (feature split-freelist, see freelist.go) does steps 5 and 6 twice: its
// meta page under its txnid P, synced also with MDB_NOMETASYNC; then the
// same snapshot once more under P+1 into the other meta page, synced too,
// so that the two meta pages hold consecutive txnids and both describe
// the committed state, as after two ordinary commits (Txn.writeMeta).
//
// Steps 1 to 4 are the prepare phase (prepare0, what mdb_txn_prepare
// does), 5 to 7 the meta phase (writeMeta, what mdb_txn_commit of a
// prepared transaction does); a plain commit runs both. Between them the
// transaction keeps the writer lock, and the file holds what a commit
// that stopped before its meta page write leaves: the new pages, which no
// meta page refers to.
//
// A transaction without dirty pages commits without writing anything.
//
// With MDB_WRITEMAP the dirty pages are pages of the writable map: step 3
// writes nothing (C's mdb_page_flush only clears the dirty flags then),
// step 4 is msync of the map up to the transaction's last page, and step 5
// writes the meta page through the map (mm_txnid last) and syncs it with
// msync (MDB_MAPASYNC: MS_ASYNC; macOS: an F_FULLFSYNC too; Windows: a
// FlushFileBuffers too, which C 0.9 lacks, rlmdb KNOWN_C_BUGS.md row 86).

package engine

import (
	"os"
	"runtime"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// commitPages is MDB_COMMIT_PAGES: max pages per batched write.
const commitPages = 64

// maxWrite is MAX_WRITE: max bytes per write call.
const maxWrite = 0x40000000

// commit0 is _mdb_txn_commit for a top-level transaction, up to (not
// including) mdb_txn_end: the prepare phase, then the meta phase. A
// prepared transaction (Prepare) has only the meta phase left.
func (t *Txn) commit0() error {
	if t.w.flags&txnPrepared != 0 {
		return t.writeMeta()
	}
	ok, err := t.prepare0()
	if !ok || err != nil {
		return err
	}
	return t.writeMeta()
}

// prepare0 is the prepare phase of _mdb_txn_commit for a top-level
// transaction: everything before mdb_env_write_meta (steps 1 to 4 of the
// file comment). It returns false for a transaction without changes,
// which has nothing to write (C's goto done, an empty commit).
func (t *Txn) prepare0() (bool, error) {
	w := t.w
	if w.flags&(txnFinished|txnError|txnHasChild) != 0 {
		return false, format.BadTxn
	}
	// mdb_cursors_close.
	w.cursors.clear()
	if w.dirty.isEmpty() && w.flags&(txnDirty|txnSpills) == 0 {
		return false, nil
	}
	if err := t.updateDBRecords(); err != nil {
		return false, err
	}
	if err := t.freelistSave(); err != nil {
		return false, err
	}
	w.dropPghead()
	if err := t.pageFlush(); err != nil {
		return false, err
	}
	if err := t.env.syncPages(t.dmap, false, t.nextPgno); err != nil {
		return false, err
	}
	return true, nil
}

// updateDBRecords writes the record of each named DB this transaction
// changed into the main DB. The cursor is tracked (C's is not,
// KNOWN_C_BUGS.md row 11).
func (t *Txn) updateDBRecords() error {
	n := t.ndbs
	if n <= format.CoreDBs {
		return nil
	}
	slot := t.openSlot(format.MainDBI, true)
	mc := mainRef(slot)
	var err error
	for i := format.CoreDBs; i < n && err == nil; i++ {
		e := t.dbe(i)
		if e.state&dbDirty == 0 {
			continue
		}
		if e.seq != t.env.dbis.seqOf(i) {
			err = format.BadDBI
			break
		}
		name := t.env.dbis.nameOf(i)
		if name == nil {
			err = format.BadDBI
			break
		}
		rec := e.db.Bytes()
		_, err = t.putAt(mc, name, putBytes(rec[:]), uint32(format.FSubData))
	}
	t.closeSlot(slot)
	return err
}

// flushEntry is a prepared dirty page: page number, slot, bytes to write.
type flushEntry struct {
	pgno uint64
	slot pageSlot
	size int
}

// prepareFlush prepares dirty page page for writing as mdb_page_flush
// does: clears P_DIRTY and finalises the header for the format (1.0 stamps
// mp_txnid). Returns how many bytes to write (the whole run for overflow
// pages).
func prepareFlush(l *format.Layout, ps int, page []byte, flags uint16, txnid uint64) int {
	setFlags(l, page, flags&^format.PDirty)
	l.SetTxnID(page, txnid)
	n := 1
	if flags&format.POverflow != 0 {
		if v, ok := overflowPages(l, page); ok {
			n = int(v)
		}
	}
	return n * ps
}

// pageFlush is mdb_page_flush(txn, 0) at commit: write every dirty page,
// clearing P_DIRTY in each first. Loose pages (and P_KEEP ones, which lose
// the mark) stay dirty and in the list; written pages leave it.
func (t *Txn) pageFlush() error {
	l, ps, txnid := t.l, t.pageSize, t.txnid
	runs := t.w.runs[:0]
	t.w.dirty.forEach(func(pgno uint64, slot pageSlot, page []byte) {
		flags := pFlags(l, page)
		// Don't flush this page yet.
		if flags&(format.PLoose|format.PKeep) != 0 {
			setFlags(l, page, flags&^format.PKeep)
			return
		}
		runs = append(runs, flushEntry{pgno, slot, prepareFlush(l, ps, page, flags, txnid)})
	})
	t.w.runs = runs
	return t.writeRuns(runs)
}

// writePages is the writing part of mdb_page_flush for the dirty pages
// pgnos (ascending), used by mdb_page_spill.
func (t *Txn) writePages(pgnos []uint64) error {
	l, ps, txnid := t.l, t.pageSize, t.txnid
	runs := t.w.runs[:0]
	for _, pgno := range pgnos {
		slot, ok := t.w.dirty.find(pgno)
		if !ok {
			return format.Corrupted
		}
		page := t.w.dirty.at(slot, pgno)
		runs = append(runs, flushEntry{pgno, slot, prepareFlush(l, ps, page, pFlags(l, page), txnid)})
	}
	t.w.runs = runs
	return t.writeRuns(runs)
}

// writeRuns writes the prepared dirty pages runs (ascending), contiguous
// runs batched into one write of up to commitPages pages, then drops them
// from the dirty list (mt_dirty_room grows accordingly). With MDB_WRITEMAP
// the pages are in the map already: nothing is written (C's
// mdb_page_flush only clears the dirty flags then; Env.syncPages takes
// them to the disk).
func (t *Txn) writeRuns(runs []flushEntry) error {
	if !t.w.dirty.isMapped() {
		if err := t.writeBatches(runs); err != nil {
			return err
		}
	}
	// Drop the written pages from the dirty list (both ascending).
	j := 0
	t.w.dirty.retain(func(pgno uint64, _ []byte) bool {
		for j < len(runs) && runs[j].pgno < pgno {
			j++
		}
		return j >= len(runs) || runs[j].pgno != pgno
	})
	t.w.dirtyRoom += len(runs)
	return nil
}

// writeBatches is the writing part of writeRuns.
func (t *Txn) writeBatches(runs []flushEntry) error {
	ps := t.pageSize
	f := t.env.dataFile
	d := t.w.dirty
	var batch [commitPages][]byte
	n := 0
	var wpos uint64
	wsize := 0
	nextPos := ^uint64(0)
	for _, r := range runs {
		pos := r.pgno * uint64(ps)
		if pos != nextPos || n == commitPages || wsize+r.size > maxWrite {
			if err := t.writeBatch(f, batch[:n], wpos); err != nil {
				return err
			}
			t.invalidateMap(wpos, wsize)
			n, wpos, wsize = 0, pos, 0
		}
		buf := d.at(r.slot, r.pgno)
		if buf == nil || r.size > len(buf) {
			return format.Corrupted
		}
		batch[n] = buf[:r.size]
		n++
		nextPos = pos + uint64(r.size)
		wsize += r.size
	}
	if err := t.writeBatch(f, batch[:n], wpos); err != nil {
		return err
	}
	t.invalidateMap(wpos, wsize)
	return nil
}

// writeBatch writes one batch of contiguous pages at pos (C's pwritev;
// sys.PageWriter).
func (t *Txn) writeBatch(f *os.File, bufs [][]byte, pos uint64) error {
	return t.w.pageWriter.WriteAt(f, bufs, int64(pos))
}

// invalidateMap is MDB_Invalidate: after n bytes at pos were written to
// the data file, it drops the map's copy of them where the OS does not
// keep the two in step (OpenBSD: sys.MapNeedsInvalidate, a constant, so
// this is nothing elsewhere).
func (t *Txn) invalidateMap(pos uint64, n int) {
	invalidateMap(t.dmap, pos, n)
}

// invalidateMap is Txn.invalidateMap through map m.
func invalidateMap(m *sys.DataMap, pos uint64, n int) {
	if sys.MapNeedsInvalidate && n > 0 {
		m.Invalidate(pos, n)
	}
}

// testHookMetaWrite, if set (tests only), runs in writeMetaPage just
// before meta page page is written.
var testHookMetaWrite func(e *Env, page int)

// writeMeta is mdb_env_write_meta for this transaction: write the new
// meta page (txnid % 2) and publish the txnid. A failed write makes the
// environment unusable (see writeMetaPage); the txnid is published only
// after the write and its sync succeeded.
//
// The txnid is the one the transaction commits as: its own, or a higher
// one P of the same parity if the free-list save split the pages it freed
// (feature split-freelist, freelist.go). Such a commit (rlmdb
// RwTxn::write_meta):
//
//  1. writes its meta page under P through the synchronous descriptor,
//     also with MDB_NOMETASYNC;
//  2. publishes P;
//  3. writes the same snapshot once more, under P+1, into the other meta
//     page (the one that held the snapshot it began from), synced too;
//  4. publishes P+1.
//
// The order matters: P is published before the other page is rewritten,
// so that a reader copying that page notices (it re-checks the published
// txnid). Both writes are synced, so that no writer that takes over after
// this process dies can reuse the old snapshot's pages before the new
// snapshot is on disk in both pages. If the second write fails, the
// commit stands (P is durable and published) and returns success; the
// environment is unusable in this process, as after any failed meta
// write (writeDuplicateMeta).
func (t *Txn) writeMeta() error {
	e := t.env
	txnid := t.txnid
	beganAs := txnid
	if t.w.splitFrom != 0 {
		beganAs = t.w.splitFrom
	}
	toggle := int(txnid & 1)
	// Persist any increases of mapsize config. Meta page toggle^1 is the
	// one this transaction began from (it holds beganAs-1).
	mapsize := max(t.w.baseMapsize, uint64(e.mapSize.Load()))
	meta := format.Meta{
		Magic:    format.Magic,
		Version:  t.l.DataVersion,
		MapSize:  mapsize,
		DBs:      [2]format.DB{t.dbe(format.FreeDBI).db, t.dbe(format.MainDBI).db},
		LastPgno: t.nextPgno - 1,
		TxnID:    txnid,
	}
	// metab: what to write back if the write or the sync fails, the new
	// page with the old mm_last_pg and mm_txnid, as in C.
	var restore *format.Meta
	if oldLast, oldTxnid, ok := e.metaIDsIn(t.dmap, toggle); ok {
		r := meta
		r.LastPgno, r.TxnID = oldLast, oldTxnid
		restore = &r
	}
	if !e.lockFile {
		// The in-process stand-in for mti_txnid must not name the page
		// being rewritten while we write it (noLockSnapshot): the snapshot
		// this transaction began from, on the other page. It is that
		// already unless another process committed since our last commit.
		e.lock.SetTxnID(beganAs - 1)
	}
	split := t.w.splitFrom != 0
	if err := e.writeMetaPage(t.dmap, toggle, &meta, restore, &t.w.metaBuf, split); err != nil {
		return err
	}
	e.lock.SetTxnID(txnid)
	published := txnid
	if split {
		// The other meta page still holds the snapshot this transaction
		// began from; the split records list its pages, which the next
		// writer may reuse. Replace it with this snapshot under the next
		// txnid, so that nothing names it any more.
		dup := meta
		dup.TxnID = txnid + 1
		if e.writeDuplicateMeta(t.dmap, &dup, &t.w.metaBuf) {
			e.lock.SetTxnID(dup.TxnID)
			published = dup.TxnID
		}
	}
	// C reaches this after a plain commit's meta page write and after a
	// prepared transaction's (prepared: in _mdb_txn_commit).
	return e.endPrevSnapshot(published)
}

// commitID is the txnid the commit of this transaction publishes: its
// txnid, or one more if the free-list save split the pages it freed
// (feature split-freelist: the second meta page's, see writeMeta).
func (t *Txn) commitID() uint64 {
	if t.w != nil && t.w.splitFrom != 0 {
		return t.txnid + 1
	}
	return t.txnid
}

// writeMetaPage is mdb_env_write_meta for meta page toggle (0 or 1),
// whose new contents are meta, through map m (on which the caller holds a
// reference), with buf as scratch; used by the commit and by Rollback. It
// writes the page's tail, from mm_mapsize on, through the O_DSYNC
// descriptor unless the environment has MDB_NOSYNC or, without forceSync,
// MDB_NOMETASYNC (macOS: an F_FULLFSYNC too). forceSync is for a commit
// that split its free pages (feature split-freelist, see freelist.go). If
// the write or that sync fails, restore
// (if any) is written over it with the plain descriptor, so that the page
// in the page cache is not used, and the environment is made unusable
// (MDB_FATAL_ERROR; later transactions and copies fail with MDB_PANIC). A
// failed sync after the write is the same failure: the new page is in the
// file but the commit is not, so it gets the same treatment, where C
// returns the error and leaves the page (rlmdb KNOWN_C_BUGS.md row 41).
// Publishing a txnid is the caller's business. rlmdb's write_meta_page.
// With MDB_WRITEMAP the page is written through the map instead
// (writeMetaMapped).
func (e *Env) writeMetaPage(m *sys.DataMap, toggle int, meta, restore *format.Meta, buf *[format.MetaSize]byte, forceSync bool) error {
	if e.writeMap() {
		return e.writeMetaMapped(m, toggle, meta, restore, buf, forceSync)
	}
	ps := e.pageSize
	meta.Write(buf[:])
	off := int64(toggle*ps + e.layout.MetaOffset() + format.MetaMapSize)
	if testHookMetaWrite != nil {
		testHookMetaWrite(e, toggle)
	}
	// Write to the SYNC fd unless MDB_NOSYNC/MDB_NOMETASYNC.
	noSync := uint32(format.NoSync | format.NoMetaSync)
	if forceSync {
		noSync = format.NoSync
	}
	syncFD := e.flags.Load()&noSync == 0
	f := e.dataFile
	if syncFD && e.metaFile != nil {
		f = e.metaFile
	}
	err := sys.Pwrite(f, buf[format.MetaMapSize:], off)
	if err == nil && sys.DSyncNeedsFdatasync && syncFD && e.metaFile != nil {
		// O_DSYNC does not flush the drive cache on macOS (and iOS).
		err = sys.Fdatasync(e.metaFile)
	}
	if err == nil {
		err = e.injectedMetaSyncError()
	}
	if err != nil {
		// On a failure, the page cache still contains the new data. Write
		// some old data back, to prevent it from being used.
		if restore != nil {
			restore.Write(buf[:])
			_ = sys.WriteAt(e.dataFile, buf[format.MetaMapSize:], off)
		}
		e.fatal.Store(true)
		return err
	}
	invalidateMap(m, uint64(toggle*ps), ps)
	return nil
}

// writeDuplicateMeta writes meta, the snapshot of the newest meta page
// once more under the next txnid, into meta page meta.TxnID&1 through map
// m, with buf as scratch: through the synchronous descriptor unless the
// environment has MDB_NOSYNC (macOS: an F_FULLFSYNC too). It is the second
// meta page of a commit that split the pages it freed (feature
// split-freelist, Txn.writeMeta), and reports whether the page holds meta
// afterwards. The caller has published meta.TxnID-1, the newest snapshot,
// so no reader copies this page unchecked while it is written. rlmdb's
// write_duplicate_meta.
//
// Unlike writeMetaPage, a failure writes nothing back: the page then
// holds either the old snapshot or this one, both valid, and this one is
// the better content (the old snapshot's pages may be reused). If the
// page reads back with meta.TxnID, the write reached the file and the
// caller may publish it. Either way the environment is made unusable in
// this process (MDB_FATAL_ERROR), as after any failed meta page write:
// the disk failed a write.
func (e *Env) writeDuplicateMeta(m *sys.DataMap, meta *format.Meta, buf *[format.MetaSize]byte) bool {
	ps := e.pageSize
	toggle := int(meta.TxnID & 1)
	meta.Write(buf[:])
	off := int64(toggle*ps + e.layout.MetaOffset() + format.MetaMapSize)
	if testHookMetaWrite != nil {
		testHookMetaWrite(e, toggle)
	}
	var err error
	if e.writeMap() {
		// Through the map, as the commit's first meta page.
		if !e.storeMetaMapped(m, toggle, meta, buf) {
			err = format.Corrupted
		} else if err = e.syncMetaMapped(m, toggle, true); err == nil {
			err = e.injectedMetaSyncError()
		}
	} else {
		syncFD := e.flags.Load()&format.NoSync == 0
		f := e.dataFile
		if syncFD && e.metaFile != nil {
			f = e.metaFile
		}
		err = sys.Pwrite(f, buf[format.MetaMapSize:], off)
		if err == nil && sys.DSyncNeedsFdatasync && syncFD && e.metaFile != nil {
			// O_DSYNC does not flush the drive cache on macOS.
			err = sys.Fdatasync(e.metaFile)
		}
		if err == nil {
			err = e.injectedMetaSyncError()
		}
		invalidateMap(m, uint64(toggle*ps), ps)
	}
	if err == nil {
		return true
	}
	e.fatal.Store(true)
	_, txnid, ok := e.metaIDsIn(m, toggle)
	return ok && txnid == meta.TxnID
}

// writeMetaMapped is writeMetaPage with MDB_WRITEMAP, as the MDB_WRITEMAP
// branch of mdb_env_write_meta: the tail of the meta page, from
// mm_mapsize on, is written through the map m, mm_txnid last
// (storeMetaMapped), then synced (syncMetaMapped) unless the flags say
// not to. If the sync fails, restore is written over the page in the map,
// as the failed write is put back without the flag (C leaves the new page
// there, rlmdb KNOWN_C_BUGS.md row 41), the environment is made unusable,
// and the error is returned. rlmdb write_meta_mapped.
func (e *Env) writeMetaMapped(m *sys.DataMap, toggle int, meta, restore *format.Meta, buf *[format.MetaSize]byte, forceSync bool) error {
	if testHookMetaWrite != nil {
		testHookMetaWrite(e, toggle)
	}
	if !e.storeMetaMapped(m, toggle, meta, buf) {
		e.fatal.Store(true)
		return format.Corrupted
	}
	err := e.syncMetaMapped(m, toggle, forceSync)
	if err == nil {
		err = e.injectedMetaSyncError()
	}
	if err != nil {
		if restore != nil {
			e.storeMetaMapped(m, toggle, restore, buf)
		}
		e.fatal.Store(true)
		return err
	}
	return nil
}

// storeMetaMapped stores the tail of meta, from mm_mapsize on, in meta
// page toggle of the writable map m, with buf as scratch: mm_txnid last,
// with an atomic store after the other fields, as C does with
// MDB_WRITEMAP (sys.DataMap.WriteMeta). It reports false, storing
// nothing, if the map cannot take it (not writable, or a file shorter
// than the meta pages). rlmdb store_meta_mapped.
func (e *Env) storeMetaMapped(m *sys.DataMap, toggle int, meta *format.Meta, buf *[format.MetaSize]byte) bool {
	meta.Write(buf[:])
	off := toggle*e.pageSize + e.layout.MetaOffset() + format.MetaMapSize
	fields := buf[format.MetaMapSize:format.MetaTxnID]
	return m.WriteMeta(off, fields, meta.TxnID)
}

// syncMetaMapped syncs meta page toggle of the writable map m, as
// mdb_env_write_meta does with MDB_WRITEMAP: nothing with MDB_NOSYNC, or
// without forceSync with MDB_NOMETASYNC; otherwise msync of the page
// (MS_ASYNC with MDB_MAPASYNC, which promises as little as MDB_NOSYNC),
// then on macOS an F_FULLFSYNC (msync does not flush the drive's cache
// there) and on Windows, unless asynchronous, a FlushFileBuffers
// (FlushViewOfFile leaves the pages in the file system's cache, which C
// 0.9 does not flush there: rlmdb KNOWN_C_BUGS.md row 86). rlmdb
// sync_meta_mapped.
func (e *Env) syncMetaMapped(m *sys.DataMap, toggle int, forceSync bool) error {
	flags := e.flags.Load()
	noSync := uint32(format.NoSync | format.NoMetaSync)
	if forceSync {
		noSync = format.NoSync
	}
	if flags&noSync != 0 {
		return nil
	}
	async := flags&format.MapAsync != 0
	if err := m.Sync(toggle*e.pageSize, e.pageSize, async); err != nil {
		return err
	}
	if sys.DSyncNeedsFdatasync || (runtime.GOOS == "windows" && !async) {
		return sys.Fdatasync(e.dataFile)
	}
	return nil
}
