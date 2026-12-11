// Page allocation and the free-page database: mdb_page_alloc (mdb.c line
// 2231), mdb_freelist_save (line 3169), mdb_page_loose (line 1934) and
// mdb_ovpage_free (line 5819) (rlmdb core/freelist.rs).
//
// A write transaction never overwrites a page a snapshot may still read.
// Pages it stops using go on its free list (mt_free_pgs), which commit
// stores in the free DB under the transaction's own id: txnid -> [count,
// pgno...] (descending). A later writer may reuse the pages of record T
// once every reader's snapshot is at least T (mdb_find_oldest). It reads
// such records in key order into me_pghead (wstate.pghead, descending)
// and remembers the last one it consumed in me_pglast; the records are
// only deleted when the free list is saved at commit. Pages allocated and
// freed in the same transaction are loose (P_LOOSE): still dirty, reused
// first.
//
// Writing the free DB allocates and frees pages itself, which changes the
// lists being written; mdb_freelist_save therefore loops until a pass
// makes no more changes, reserving record space first (MDB_RESERVE) and
// filling it in at the end. The port keeps C's exact sequence of
// operations, which determines which pages end up where.
//
// Splitting the pages a transaction frees (split-freelist): not in C LMDB
// 0.9 or 1.0, the opt-in feature SplitFreelist (feature.go), which changes
// what mdb_freelist_save and mdb_env_write_meta do (rlmdb freelist.rs,
// d4dbc84; rlmdb docs/split-freelist-details.md has the full account).
// A transaction whose freed pages need more than one page of record
// (maxfree1pg page numbers) saves them in n records of at most one page
// each, under the consecutive keys T .. T+n-1, where T is its own txnid.
// Its txnid then becomes P = T + (n &^ 1), the first txnid at or above the
// last key with the parity of T, and the commit writes its snapshot into
// both meta pages: under P, and once more under P+1 into the page that
// held the snapshot before (Txn.writeMeta). The format does not change
// (the free DB maps txnids to page lists): C reads, reclaims and writes
// such a free DB as any other. Why it is safe:
//
//   - C's reuse rule lets a writer W reuse a record once its key is below
//     W-1 and below every reader's snapshot. After a split commit the next
//     writer may reuse every split record, which lists the pages of the
//     snapshot before the commit. That is safe only because that snapshot
//     is on no meta page any more: both hold the committed state, as after
//     two ordinary commits. (With one meta page written, the old snapshot
//     would stay on the other, and what reads the previous snapshot on
//     purpose, MDB_PREVSNAPSHOT, the tools' -v, a rollback, could read
//     pages a later writer overwrote.)
//   - The keys are unique: records this transaction loaded for reuse
//     (pghead) are written back under keys of at most pglast, below T;
//     every split key is at most P; later transactions get txnids above
//     P+1.
//   - All keys are at least T, so a reader of a snapshot before this
//     commit keeps every split record from reuse, as always.
//   - P has the parity of T, so the first meta write goes to the page the
//     previous commit did not use, and the snapshot before stays intact
//     until the commit is on disk; P+1 then replaces it. Both writes are
//     synced also with MDB_NOMETASYNC (not with MDB_NOSYNC).
//   - The transaction's txnid changes to P only after the last put into
//     the free DB, so the save reclaims only records below T-1.
//
// A transaction whose freed pages fit one page saves them as C does, as
// does one whose txnids would come within splitIDMargin of the end of
// the range (once a save has split, it fails with EOVERFLOW instead of
// falling back).

package engine

import (
	"encoding/binary"
	"math"
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// splitIDMargin is how far below the end of the txnid range the txnid of
// the writer after a split commit must stay for the commit to split:
// above 2^64-16 C 1.0's per-writer work id ((txnid | 15) + 1, mdb.c 1.0
// line 3399) wraps to 0, which would let that writer change committed
// pages in place; and the highest txnid marks a free reader slot.
const splitIDMargin = 16

// maySplit reports whether a transaction with txnid txnid may split its
// freed pages over n records: the writer after its commit,
// txnid + (n | 1) + 1, stays splitIDMargin below the end of the range.
func maySplit(txnid uint64, n int) bool {
	ids := uint64(n) | 1
	if ids > math.MaxUint64-1-splitIDMargin {
		return false
	}
	ids += 1 + splitIDMargin
	return txnid <= math.MaxUint64-ids
}

// txnidKey reads a free DB key (a native txnid_t).
func txnidKey(key []byte) (uint64, error) {
	v, ok := format.Get64(key, 0)
	if !ok {
		return 0, format.Corrupted
	}
	return v, nil
}

// nextTxnidKey reads free DB key key in a walk of the free DB, after key
// prev if hasPrev. The keys are the ids of the transactions that freed the
// pages: unique, so a walk meets them in ascending order. A key not larger
// than the one before is a damaged tree, out of order or with branch pages
// that share a child, whose records a walk would read once per path to it
// (rlmdb next_txnid_key, KNOWN_C_BUGS.md row 50): MDB_CORRUPTED.
func nextTxnidKey(prev uint64, hasPrev bool, key []byte) (uint64, error) {
	id, err := txnidKey(key)
	if err != nil {
		return 0, err
	}
	if hasPrev && id <= prev {
		return 0, format.Corrupted
	}
	return id, nil
}

// txnidBytes writes the free DB key of txnid id into buf and returns it.
// The key reaches comparators through function values, so a local array
// would escape: callers pass a buffer of their wstate (reclaimRun's and
// freelistSave's are distinct: a put of freelistSave can call reclaimRun).
func txnidBytes(buf *[8]byte, id uint64) []byte {
	binary.NativeEndian.PutUint64(buf[:], id)
	return buf[:]
}

// How the buffer of a newly allocated page starts.
const (
	initZeroed = iota // zero-filled (a reused loose page keeps its contents, as in C)
	initCopy          // a copy of a whole page (mdb_page_touch)
	initData          // this data right after the header, zeros elsewhere (a new overflow run)
	// initInPlace: as it is in the writable map (MDB_WRITEMAP: a spilled
	// page dirty again, mdb_page_unspill's np = mp; dirtyPages.add only).
	initInPlace
)

type pageInit struct {
	kind int
	src  []byte
}

// pageAlloc is mdb_page_alloc: allocate num contiguous pages and return
// the first page number. The buffer is in the dirty list, zero-filled (a
// reused loose page keeps its old contents, as in C). Order of preference
// as C: a loose page (single pages only); a run of num pages from pghead,
// preferring the tail, reading more free DB records when needed; new
// pages at the end of the file (MDB_MAP_FULL if the map is too small).
func (t *Txn) pageAlloc(num int) (uint64, error) {
	p, _, err := t.pageAllocWith(num, pageInit{})
	return p, err
}

// pageAllocCopy is pageAlloc of one page whose contents start as a copy
// of src (a whole page), for mdb_page_touch. Also returns the slot.
func (t *Txn) pageAllocCopy(src []byte) (uint64, pageSlot, error) {
	return t.pageAllocWith(1, pageInit{kind: initCopy, src: src})
}

// pageAllocWith is pageAlloc with the buffer starting as init says.
// Returns the page number and its slot (noSlot for a reused loose page not
// initialised here).
func (t *Txn) pageAllocWith(num int, init pageInit) (uint64, pageSlot, error) {
	w := t.w
	// Counted first, whatever the outcome (see Txn.walkLimit).
	t.allocations++
	// If there are any loose pages, just use them.
	if num == 1 && len(w.loose) > 0 {
		pgno := w.loose[len(w.loose)-1]
		w.loose = w.loose[:len(w.loose)-1]
		var at int
		switch init.kind {
		case initZeroed:
			return pgno, noSlot, nil
		case initCopy:
			at = 0
		case initData:
			at = t.l.PageHdr
		}
		slot, ok := w.dirty.find(pgno)
		if !ok {
			return 0, noSlot, format.Corrupted
		}
		page := w.dirty.at(slot, pgno)
		// With MDB_WRITEMAP the loose page is a page of the map: a damaged
		// file could make it the page copied from (rlmdb page_alloc_with).
		if at+len(init.src) > len(page) || sys.Overlap(page, init.src) {
			return 0, noSlot, format.Corrupted
		}
		if init.kind == initCopy && len(init.src) == len(page) {
			copyPage(t.l, page, init.src)
		} else {
			copy(page[at:], init.src)
		}
		return pgno, slot, nil
	}
	// If our dirty list is already full, we can't do anything.
	if w.dirtyRoom == 0 {
		w.flags |= txnError
		return 0, noSlot, format.TxnFull
	}
	i, found, err := t.reclaimRun(num)
	if err != nil {
		w.flags |= txnError
		return 0, noSlot, err
	}
	var pgno uint64
	if found {
		pgno = w.pghead.RemoveRun(i, num)
	} else {
		// Use new pages from the map when nothing suitable in the free DB.
		pgno = t.nextPgno
		if pgno+uint64(num) >= t.maxPgno() {
			w.flags |= txnError
			return 0, noSlot, format.MapFull
		}
		// C 1.0 on Windows commits the pages in its view, so that every
		// process's view shows them (sys.MapData; a no-op elsewhere).
		if err := t.dmap.CommitPages(int(pgno)*t.pageSize, num*t.pageSize); err != nil {
			w.flags |= txnError
			return 0, noSlot, err
		}
		t.nextPgno = pgno + uint64(num)
	}
	// mdb_page_dirty (with MDB_WRITEMAP the page in the map, which must not
	// be the one copied from: a damaged free list can name it, see
	// pageTouch).
	slot, page, ok := w.dirty.add(t.l, pgno, t.pageSize*num, init)
	if !ok {
		w.flags |= txnError
		return 0, noSlot, format.Corrupted
	}
	setPgno(page, pgno)
	w.dirtyRoom--
	return pgno, slot, nil
}

// reclaimRun is the search loop of mdb_page_alloc: find num contiguous
// pages in pghead, merging in more free DB records as long as they are
// older than every reader. Returns the 1-based C index of the run's lowest
// page in pghead.
func (t *Txn) reclaimRun(num int) (int, bool, error) {
	w := t.w
	n2 := num - 1
	retry := num * 60
	free := t.dbe(format.FreeDBI)
	m2 := &w.reclaimCur
	m2.init(free.db, free.keyCmp, 0, t.l)
	op := format.First
	foundOld := false
	var oldest, last uint64
	mopLen := len(w.pghead)
	for {
		// Seek a big enough contiguous page range. Prefer pages at the
		// tail, just truncating the list.
		if mopLen > n2 {
			if i, ok := w.pghead.FindRun(num); ok {
				return i, true, nil
			}
			retry--
			if retry < 0 {
				break
			}
		}
		if op == format.First {
			// Prepare to fetch more and coalesce.
			last = w.pglast
			oldest = w.pgOldest
			if last != 0 {
				op = format.SetRange // will look up last+1
			}
		}
		last++
		// Do not fetch more if the record will be too recent.
		if oldest <= last {
			if !foundOld {
				oldest = t.findOldest()
				w.pgOldest = oldest
				foundOld = true
			}
			if oldest <= last {
				break
			}
		}
		var k, v []byte
		var err error
		first := op == format.First
		switch op {
		case format.First:
			k, v, err = cursorFirst(t, m2, nil)
		case format.SetRange:
			key := txnidBytes(&w.reclaimKey, last)
			k, v, _, err = cursorSet(t, m2, nil, format.Comparator{}, false, key, nil, false, format.SetRange, false)
		default:
			k, v, err = cursorNext(t, m2, nil, format.Next)
		}
		op = format.Next
		if err == format.NotFound {
			break
		}
		if err != nil {
			return 0, false, err
		}
		// C reads on whatever the key. last is one past the key read before,
		// or past pglast where the search started: a smaller key is a damaged
		// tree, and with branch pages that share a child this loop would read
		// its records once per path to it, holding the writer lock (rlmdb
		// KNOWN_C_BUGS.md row 50).
		if last, err = nextTxnidKey(last-1, !first, k); err != nil {
			return 0, false, err
		}
		if oldest <= last {
			if !foundOld {
				oldest = t.findOldest()
				w.pgOldest = oldest
				foundOld = true
			}
			if oldest <= last {
				break
			}
		}
		ids, ok := format.EncodedIDs(v)
		if !ok {
			return 0, false, format.Corrupted
		}
		// C trusts the record. A meta page or a page past the snapshot
		// would be handed out and overwritten.
		for j := 0; j < len(ids); j += 8 {
			p := binary.NativeEndian.Uint64(ids[j:])
			if p < format.NumMetas || p >= t.nextPgno {
				return 0, false, format.Corrupted
			}
		}
		w.pglast = last
		// Merge in descending sorted order (straight from the record).
		if w.pghead == nil {
			w.pghead = w.emptyPghead()
		}
		if !w.pghead.XMergeEncoded(v) {
			return 0, false, format.Corrupted
		}
		mopLen = len(w.pghead)
	}
	return 0, false, nil
}

// findOldest is mdb_find_oldest: the oldest snapshot any reader uses, or
// our txnid minus one if there is none older. Without a lock file the
// in-memory reader table answers (AGENTS.md rule 2a; C and rlmdb return
// txnid-1 there, leaving reader safety to the caller).
func (t *Txn) findOldest() uint64 { return t.env.lock.FindOldest(t.txnid) }

// pageLoose is mdb_page_loose: a page mc's tree no longer uses. If it is
// dirty (allocated in this transaction) and not a free DB page, keep it
// for reuse in this transaction; otherwise put it on the free list.
func (t *Txn) pageLoose(mc cref, pgno uint64) error {
	dirty := false
	if t.w.dirty.contains(pgno) {
		p, err := t.page(pgno)
		if err != nil {
			return err
		}
		dirty = p.Flags()&format.PDirty != 0
	}
	if dirty && t.cur(mc).dbi != format.FreeDBI {
		t.w.loose = append(t.w.loose, pgno)
		page, err := t.dirtyMut(pgno)
		if err != nil {
			return err
		}
		setFlags(t.l, page, pFlags(t.l, page)|format.PLoose)
	} else {
		t.w.freePgs = append(t.w.freePgs, pgno)
	}
	return nil
}

// overflowRunPages is the length of the overflow run at pgno (mp_pages),
// checked with checkRun: a corrupt count must not make the free list grow
// by billions of entries (C fails with ENOMEM at best; rlmdb
// KNOWN_C_BUGS.md row 78).
func (t *Txn) overflowRunPages(pgno uint64) (int, error) {
	p, err := t.page(pgno)
	if err != nil {
		return 0, err
	}
	if !p.IsOverflow() {
		return 0, format.Corrupted
	}
	return t.checkRun(pgno, uint64(p.OverflowPages()))
}

// droppedRunPages is the length of the overflow run reference r points to,
// as mdb_drop0 frees it: 0.9 reads mp_pages from the run's first page; 1.0
// trusts op_pages. Either way the run is checked with checkRun.
func (t *Txn) droppedRunPages(r format.OverflowRef) (int, error) {
	if t.l.Format == format.V09 {
		return t.overflowRunPages(r.Pgno)
	}
	return t.checkRun(r.Pgno, r.Pages)
}

// checkRun checks pages as the length of the overflow run at pgno and
// returns it (rlmdb RwTxn::check_run). The run is MDB_CORRUPTED unless it
// is not empty, ends within the transaction's pages, and ends within the
// data file or was written by this transaction or an ancestor
// (runWrittenOrInFile). The last check is needed because a damaged meta
// page can claim far more pages than the file has, and a damaged run
// length would then pass the second.
func (t *Txn) checkRun(pgno, pages uint64) (int, error) {
	end := pgno + pages
	if pages == 0 || end < pgno || end > t.nextPgno || !t.runWrittenOrInFile(pgno, pages) {
		return 0, format.Corrupted
	}
	if pages > math.MaxInt {
		return 0, format.Corrupted
	}
	return int(pages), nil
}

// runWrittenOrInFile reports whether the run of pages pages at pgno can
// exist (rlmdb TxnCore::run_written_or_in_file): this transaction or an
// ancestor wrote it (it is a dirty buffer), or it ends within the data
// file. A run read from the map was written to the file before its
// snapshot was published, so a length past the end of the file is damage.
func (t *Txn) runWrittenOrInFile(pgno, pages uint64) bool {
	if t.dirtyBuf(pgno) != nil {
		return true
	}
	end := pgno + pages
	ps := uint64(t.pageSize)
	if end < pgno || end > ^uint64(0)/ps {
		return false
	}
	return t.dmap.WithinFile(end * ps)
}

// ovpageFree is mdb_ovpage_free: free the overflow run at pgno. A run
// allocated in this transaction (dirty, or spilled by it) goes straight
// back to pghead (if the free DB is in use); otherwise on the free list.
// Not in nested transactions: they would need to hide the run in their
// ancestors' lists.
func (t *Txn) ovpageFree(mc cref, pgno uint64) error {
	ovpages, err := t.overflowRunPages(pgno)
	if err != nil {
		return err
	}
	p, err := t.page(pgno)
	if err != nil {
		return err
	}
	dirty := p.Flags()&format.PDirty != 0
	spilled := !dirty && t.w.spilled.contains(pgno)
	if t.w.pghead != nil && !t.hasParent() && (dirty || spilled) {
		if spilled {
			// This page is no longer spilled.
			delete(t.w.spilled, pgno)
		} else {
			// Remove from dirty list.
			if !t.w.dirty.remove(pgno) {
				t.w.flags |= txnError
				return format.Corrupted
			}
			t.w.dirtyRoom++
		}
		// Insert in me_pghead, keeping it descending.
		t.w.pghead.InsertRun(pgno, ovpages)
	} else {
		t.w.freePgs.AppendRange(pgno, ovpages)
	}
	t.dbOf(mc).OverflowPages -= uint64(ovpages)
	return nil
}

// freelistSave is mdb_freelist_save: write the free list of this
// transaction and what is left of pghead into the free DB. Called by
// commit. The cursor is tracked (C uses an untracked one,
// KNOWN_C_BUGS.md row 11).
//
// With the feature split-freelist the pages this transaction freed may go
// into several records (see the file comment); the transaction's txnid is
// then its first meta page's, P, and wstate.splitFrom the one it began
// with.
func (t *Txn) freelistSave() error {
	split := t.env.HasFeature(SplitFreelist)
	txnid := t.txnid
	commitID := txnid
	slot := t.openSlot(format.FreeDBI, true)
	err := t.freelistSave0(mainRef(slot), split, &commitID)
	t.closeSlot(slot)
	if err != nil {
		return err
	}
	// Nothing allocates from the free DB any more: the txnid becomes
	// commitID.
	if commitID != txnid {
		t.w.splitFrom = txnid
		t.txnid = commitID
	}
	return nil
}

// freelistSave0 is the loop of mdb_freelist_save. split: the feature
// split-freelist is on; commitID is the txnid of the first meta page, the
// transaction's own unless the pages it freed were split.
func (t *Txn) freelistSave0(mc cref, split bool, commitID *uint64) error {
	w := t.w
	// pghead can grow and shrink during this call; pglast and freePgs can
	// only grow.
	maxfree1pg := t.l.MaxFree1Pg(t.pageSize)
	more := 1
	var pglast, headID uint64
	freecnt := 0
	headRoom, totalRoom := 0, 0
	txnid := t.txnid
	if w.pghead != nil {
		// Make sure first page of freeDB is touched and on freelist.
		if err := t.pageSearchModify(mc, nil, psFirst); err != nil && err != format.NotFound {
			return err
		}
	}
	if w.pghead == nil && len(w.loose) > 0 {
		// Put loose page numbers in freePgs, since we may be unable to
		// return them to pghead. They must also leave the dirty list.
		for i := len(w.loose) - 1; i >= 0; i-- {
			pgno := w.loose[i]
			w.freePgs = append(w.freePgs, pgno)
			w.dirty.remove(pgno)
		}
		w.loose = w.loose[:0]
	}
	for {
		// Come back here after each put in case the free list changed. If
		// using records from freeDB which we have not yet deleted, delete
		// them and any we reserved for pghead.
		for pglast < w.pglast {
			var key uint64
			err := t.readOp(mc, func(c, _ *rcursor) error {
				k, _, err := cursorFirst(t, c, nil)
				if err != nil {
					return err
				}
				key, err = txnidKey(k)
				return err
			})
			if err != nil {
				return err
			}
			pglast, headID = key, key
			totalRoom, headRoom = 0, 0
			if err := t.delAt(mc, 0); err != nil {
				return err
			}
		}
		if split {
			if freecnt == 0 && len(w.freePgs) > 0 {
				// Touch the last page of the free DB before deciding: the
				// pages that frees may make one record too big.
				if err := t.pageSearchModify(mc, nil, psLast); err != nil && err != format.NotFound {
					return err
				}
			}
			// Split only where one record would need more than a page and
			// the txnids stay clear of the end of the range. Write all
			// records again if the list grew since; split a single record
			// that grew past one page while it was written.
			n := (len(w.freePgs) + maxfree1pg - 1) / maxfree1pg
			started := *commitID != txnid
			if n > 1 && (freecnt < len(w.freePgs) || !started) {
				if maySplit(txnid, n) {
					var err error
					if freecnt, *commitID, err = t.saveSplitFreePgs(mc, maxfree1pg); err != nil {
						return err
					}
					continue
				}
				// Once split, never save one record instead: the split
				// records would stay and list the pages twice.
				// (Unreachable: it needs the list to grow by records after
				// the first pass, at the end of the txnid range.)
				if started {
					return syscall.EOVERFLOW
				}
			}
		}
		// Save the IDL of pages freed by this txn, to a single record.
		if freecnt < len(w.freePgs) {
			if freecnt == 0 {
				// Make sure last page of freeDB is touched and on freelist.
				if err := t.pageSearchModify(mc, nil, psLast); err != nil && err != format.NotFound {
					return err
				}
			}
			key := txnidBytes(&w.saveKey, txnid)
			for {
				freecnt = len(w.freePgs)
				size := (freecnt + 1) * 8
				if _, err := t.putAt(mc, key, putReserve(size), format.Reserve); err != nil {
					return err
				}
				// Retry if freePgs grew during the put.
				if freecnt >= len(w.freePgs) {
					break
				}
			}
			w.freePgs.Sort()
			// C writes the list as it is. A page in it twice would be handed
			// out twice (rlmdb KNOWN_C_BUGS.md row 50).
			if !w.freePgs.IsSortedDesc() {
				return format.Corrupted
			}
			out, err := t.dataLocBytes(mc)
			if err != nil {
				return err
			}
			if !w.freePgs.EncodeInto(out) {
				return format.Corrupted
			}
			continue
		}
		mopLen := len(w.pghead) + len(w.loose)
		// Reserve records for pghead. Split it if multi-page, to avoid
		// searching freeDB for a page range. Use keys in range [1,
		// pglast]: smaller than txnid of oldest reader.
		if totalRoom >= mopLen {
			if totalRoom == mopLen {
				break
			}
			more--
			if more < 0 {
				break
			}
		} else if headRoom >= maxfree1pg && headID > 1 {
			// Keep current record (overflow page), add a new one.
			headID--
			headRoom = 0
		}
		// (Re)write {key = headID, IDL length = headRoom}.
		totalRoom -= headRoom
		headRoom = mopLen - totalRoom
		if headRoom > maxfree1pg && headID > 1 {
			// Overflow multi-page for part of pghead.
			headRoom /= int(headID) // amortize page sizes
			headRoom += maxfree1pg - headRoom%(maxfree1pg+1)
		} else if headRoom < 0 {
			// Rare case, not bothering to delete this record.
			headRoom = 0
		}
		size := (headRoom + 1) * 8
		if _, err := t.putAt(mc, txnidBytes(&w.saveKey, headID), putReserve(size), format.Reserve); err != nil {
			return err
		}
		// The IDL is initially empty.
		out, err := t.dataLocBytes(mc)
		if err != nil {
			return err
		}
		clear(out)
		totalRoom += headRoom
	}
	// Return loose page numbers to pghead, though usually none are left at
	// this point. The pages themselves remain in the dirty list.
	if len(w.loose) > 0 {
		loose := format.IDL(w.loose)
		w.loose = nil
		loose.Sort()
		if w.pghead == nil {
			w.pghead = w.emptyPghead()
		}
		w.pghead.XMerge(loose)
	}
	// Fill in the reserved pghead records.
	mop := append(w.mopBuf[:0], w.pghead...)
	w.mopBuf = mop
	mopLen := len(mop)
	if mopLen == 0 {
		return nil
	}
	var id uint64
	var dsize int
	rec := func(next bool) error {
		return t.readOp(mc, func(c, _ *rcursor) error {
			var k, v []byte
			var err error
			if next {
				k, v, err = cursorNext(t, c, nil, format.Next)
			} else {
				k, v, err = cursorFirst(t, c, nil)
			}
			if err != nil {
				return err
			}
			id, err = txnidKey(k)
			dsize = len(v)
			return err
		})
	}
	err := rec(false)
	for {
		if err != nil {
			return err
		}
		n := dsize/8 - 1
		if n < 0 || id > w.pglast {
			return format.Corrupted
		}
		n = min(n, mopLen)
		// The record holds the n lowest remaining page numbers.
		ids := w.idsBuf[:0]
		if need := 8 * (n + 1); cap(ids) < need {
			ids = make([]byte, need)
		}
		ids = ids[:8*(n+1)]
		w.idsBuf = ids
		format.IDL(mop[mopLen-n : mopLen]).EncodeInto(ids)
		if _, err := t.putAt(mc, txnidBytes(&w.saveKey, id), putBytes(ids), format.Current); err != nil {
			return err
		}
		mopLen -= n
		if mopLen == 0 {
			return nil
		}
		err = rec(true)
	}
}

// saveSplitFreePgs saves the pages this transaction freed in records of
// at most maxfree page numbers (one page each), under the keys from the
// transaction's txnid T up (feature split-freelist, see the file
// comment). It returns how many pages were saved and the txnid of the
// first meta page, T + (n &^ 1) for n records (the commit publishes one
// more). rlmdb's save_split_free_pgs.
//
// The full records come first, so that a pass after the list grew
// rewrites them in place and only the last one grows. The lowest page
// numbers go under the lowest key: that record is read first, and
// mdb_page_alloc prefers low pages. A put may append to the list (when it
// touches a page of the free DB), never change the entries sorted before
// it, so each record is filled in right after its put; the caller comes
// back if the list grew.
func (t *Txn) saveSplitFreePgs(mc cref, maxfree int) (int, uint64, error) {
	w := t.w
	txnid := t.txnid
	w.freePgs.Sort()
	// As for a single record: a page in the list twice would be handed out
	// twice (rlmdb KNOWN_C_BUGS.md row 50).
	if !w.freePgs.IsSortedDesc() {
		return 0, 0, format.Corrupted
	}
	freecnt := len(w.freePgs)
	n := uint64((freecnt + maxfree - 1) / maxfree)
	id := txnid
	for end := freecnt; end > 0; id++ {
		size := min(end, maxfree)
		if _, err := t.putAt(mc, txnidBytes(&w.saveKey, id), putReserve((size+1)*8), format.Reserve); err != nil {
			return 0, 0, err
		}
		out, err := t.dataLocBytes(mc)
		if err != nil {
			return 0, 0, err
		}
		if !w.freePgs[end-size : end].EncodeInto(out) {
			return 0, 0, format.Corrupted
		}
		end -= size
	}
	return freecnt, txnid + (n &^ 1), nil
}
