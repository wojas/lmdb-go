// Incremental backups of LMDB 1.0 environments: Env.IncrDump,
// Env.IncrDumpFD and Env.IncrDumpTo (mdb_env_incr_dump, mdb.c 1.0 line
// 11958, and mdb_env_incr_dumpfd, line 11825) and Env.IncrLoadFD and
// Env.IncrLoadFrom (mdb_env_incr_loadfd, line 11978). rlmdb core/incr.rs.
//
// # The dump
//
// An incremental dump is a run of page records without any other framing:
// each is a page, or an overflow run, as the data file holds it, starting
// with its page header, whose page number (mp_pgno) is where the load
// writes it. First come the meta pages whose mm_txnid is above the given
// txnid (page 0 before page 1), then pages from 2 to the snapshot's last
// page in file order. From txnid 0 the dump holds every page that has been
// written (a full backup; lmdb.h asks for a txnid above zero, mdb.c takes
// 0); from the txnid of an earlier backup, the pages written since, which
// turn a copy of the file as it was then into the file as it is. LMDB 0.9
// pages have no mp_txnid, so a 0.9 environment cannot be dumped (ENOTSUP,
// as for the load).
//
// The meta pages are copied while holding the writer lock, after starting
// the read transaction that pins the snapshot, as for a plain copy
// (beginWithMetaPages); the pages follow without the lock. They are read
// with pread, not from the map, because the dump reads free pages too,
// which writers may change while it reads them.
//
// Every record is the file's own bytes at their own position, so applying
// one is never wrong: it makes those bytes of the target the source's. The
// dump looks at every page position pg of the snapshot (up to the end of
// the file: past it nothing was ever written) and takes the page there for
// a record if
//
//   - its header names it: mp_pgno == pg;
//   - txnid < mp_txnid <= snapshot: written after txnid and part of the
//     snapshot this dump pins (a larger mp_txnid is a free page that a
//     writer rewrote since, or a page of an aborted transaction);
//   - for an overflow header, its run of mp_pages pages is not empty and
//     ends by the snapshot's last page and the end of the file;
//
// and the record reaches past what earlier records hold (it is then
// written whole, overlapping them where it begins inside one). The meta
// pages follow the same bound (mm_txnid <= snapshot).
//
// Every page of the snapshot written after txnid is in the dump: C 1.0,
// rlmdb and this port stamp each page they write with the writing
// transaction's txnid, so such a page carries a txnid in the range and its
// own number, and the body of an overflow run comes with its header.
// Records for other pages (free pages, stale headers of freed runs, by a
// remote chance a page of a value that looks like a header naming its own
// position) only add bytes that the source's file holds there, which the
// snapshot does not use.
//
// C 1.0 steps from header to header instead, one page or mp_pages, from
// whatever free pages hold (rlmdb KNOWN_C_BUGS.md row 72): after an
// overflow run is freed and partly reused it takes the old value's bytes
// for headers, dumps them under the page numbers they give, steps over
// live pages, or fails (EFAULT, an endless loop). Where no such page is
// involved, and no page of a transaction after the snapshot, the two dumps
// are the same bytes. C writes a meta page once, short or not (row 73);
// here every record is written whole.
//
// # The load
//
// IncrLoadFrom reads such page records (a page header, then the rest of the
// page, or of the run of mp_pages pages) up to the end of the input and
// writes each at mp_pgno * page size into the data file, as C does through
// the environment's descriptor, but not in the stream's order: C writes
// the meta pages first, which come first in a dump, and does not sync, so
// a load that stops early leaves meta pages naming pages never written.
// Here a dump's meta pages are held back until its data pages are written
// and synced, then written and synced in turn, as a commit writes its meta
// page (a meta page that follows data pages begins the next dump of a
// stream of several, whose meta pages are then held back in the same way).
// The finished file is the same bytes. An interrupted load leaves the
// base's meta pages, and the base snapshot whole only if the dump spans at
// most two commits after it: from the third on, a commit may reuse pages
// the base tree still names, and the dump holds their new bytes. Loading
// the dump again completes the load (each record is written at its own
// position). A stream cut at a record boundary cannot be told from a whole
// one: C's format has neither a count nor a checksum. C checks nothing, and
// lmdb.h asks that no other task use the environment meanwhile. Here the
// load holds the writer lock, makes sure that no transaction of this
// process can see the file change under it (loadGate), and afterwards
// publishes the loaded snapshot as the current one in the lock file
// (mti_txnid) or, without one, to the other handles of the file in this
// process: the next transaction, here or in another process, reads it. C
// leaves mti_txnid as it was, so the loading handle's next transaction
// mixes the old txnid with the new meta pages (row 65).
//
// The input is checked where C fails to (row 66): the end of the input
// inside a page is EIO (C stops at a short header, reporting success, and
// loops for ever inside a page), so are read errors (C ignores them in a
// header); a record with mp_pages 0 (C overruns its buffer), a run that
// starts at a meta page, or one that would end past the larger of the map
// size, the file's size and the map size of the meta pages loaded so far
// is MDB_CORRUPTED (C writes it wherever its header says, also exabytes
// into the file).

package engine

import (
	"bufio"
	"errors"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// incrDumpChunk is the read size of the dump's walk (C reads its map; the
// size here only affects speed).
const incrDumpChunk = 4 << 20

// incrLoadChunk is the write size of the load for the rest of an overflow
// run (C reads a whole run into memory first; this bounds the memory a
// crafted mp_pages takes).
const incrLoadChunk = 1 << 20

// incrLoadBuffer is the read-ahead of the load's input (C reads the header
// and the rest of each page with separate reads).
const incrLoadBuffer = 1 << 16

// IncrDump is LMDB 1.0's mdb_env_incr_dump: IncrDumpTo into a new file
// path (the file itself: C sets MDB_NOSUBDIR for it, in the environment's
// flags, which stay as they are here, rlmdb KNOWN_C_BUGS.md row 74). The
// file must not exist yet: it is created as a copy's is (Copy: O_EXCL,
// mode 0666 before the umask; on Windows CREATE_NEW), and stays, with what
// was written, if the dump fails. ENOTSUP for an LMDB 0.9 environment,
// before the file is created.
func (e *Env) IncrDump(path string, txnid uint64) error {
	if e.layout.Format != format.V10 {
		return syscall.ENOTSUP
	}
	// A refused dump creates no file (rlmdb).
	if _, err := e.writerHeldForSnapshot(); err != nil {
		return err
	}
	f, err := sys.CreateCopyTarget(path)
	if err != nil {
		return sys.Errno(err)
	}
	err = e.IncrDumpTo(handle{f: f}, txnid)
	if cerr := f.Close(); err == nil {
		err = sys.Errno(cerr)
	}
	return err
}

// IncrDumpFD is LMDB 1.0's mdb_env_incr_dumpfd: IncrDumpTo the file
// descriptor fd (on Windows a HANDLE) from its current position; fd stays
// open and is not synced. A descriptor that cannot be used fails with the
// error of the first write, as in C: none if there is nothing to write.
func (e *Env) IncrDumpFD(fd uintptr, txnid uint64) error {
	if e.layout.Format != format.V10 {
		return syscall.ENOTSUP
	}
	h := openHandle(fd)
	defer h.close()
	return e.IncrDumpTo(h, txnid)
}

// IncrDumpTo writes an incremental dump of the environment since
// transaction txnid to w: the meta pages and the pages written by
// transactions after txnid, as they are in the data file (see the file
// comment for which pages, and where the dump differs from C 1.0's). txnid
// is normally the txnid of an earlier backup (Info's LastTxnID then, or of
// the copy that the chain starts from); 0 dumps every page (lmdb.h asks
// for more than 0, C takes it). IncrLoadFrom, or C 1.0's
// mdb_env_incr_loadfd, applies the dump to a copy of the file at txnid.
//
// Writers may continue while the dump runs; it shows the snapshot current
// when it began, which it pins with a read transaction (so a long dump
// keeps freed pages from being reused, as any reader does). Before that it
// waits for an active write transaction, as Copy does; on the thread of
// one of this handle it returns EDEADLK (on Windows with a lock file it
// works, as in C: copy.go, writerHeldForSnapshot).
//
// LMDB 1.0 environments only: ENOTSUP for an LMDB 0.9 one, whose pages do
// not record the transaction that wrote them. A write to w that writes
// nothing is MDB_SHORT_WRITE, as in C.
func (e *Env) IncrDumpTo(w io.Writer, txnid uint64) error {
	if e.layout.Format != format.V10 {
		return syscall.ENOTSUP
	}
	ps := e.pageSize
	buf := make([]byte, max(incrDumpChunk, 2*ps))
	txn := new(Txn)
	// Pins the snapshot until the walk is done.
	if err := e.beginWithMetaPages(txn, buf[:2*ps]); err != nil {
		return err
	}
	defer txn.Abort()
	snapshot := txn.txnid
	for i := 0; i < format.NumMetas; i++ {
		page := buf[i*ps : (i+1)*ps]
		metaTxnid, _ := format.Get64(page, e.layout.MetaOffset()+format.MetaTxnID)
		// A newer meta page (a commit whose meta page write failed, or
		// without a lock file one of another process) names pages the
		// dump does not hold.
		if txnid < metaTxnid && metaTxnid <= snapshot {
			if err := writeRecord(w, page); err != nil {
				return err
			}
		}
	}
	size, err := sys.FileSize(e.dataFile)
	if err != nil {
		return err
	}
	v := fileView{f: e.dataFile, ps: ps, buf: buf, size: size}
	return v.walk(e.layout, txn.nextPgno, incrRange{since: txnid, snapshot: snapshot}, w)
}

// writeRecord writes all of b to w, as C's DO_WRITE loops do for the data
// pages (C writes the meta pages once, short or not, rlmdb
// KNOWN_C_BUGS.md row 73): a write that takes nothing is MDB_SHORT_WRITE
// (C 1.0's code for it).
func writeRecord(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return format.ShortWrite
		}
		b = b[n:]
	}
	return nil
}

// fileView is the data file as the dump reads it: a window of it read
// with pread.
type fileView struct {
	f   *os.File
	ps  int
	buf []byte
	// start is the file offset of buf[0]; n how many bytes of buf hold the
	// file's.
	start int64
	n     int
	// size is the file's size when the dump began (its snapshot is all
	// below).
	size int64
}

// pages is the number of whole pages of the file.
func (v *fileView) pages() uint64 { return uint64(v.size / int64(v.ps)) }

// bytes returns n bytes of the file at pos (pos + n at most the file's
// size, n at most the buffer's size).
func (v *fileView) bytes(pos int64, n int) ([]byte, error) {
	if pos < v.start || pos+int64(n) > v.start+int64(v.n) {
		m := int(min(int64(len(v.buf)), v.size-pos))
		if err := readExactAt(v.f, v.buf[:m], pos); err != nil {
			v.n = 0
			return nil, err
		}
		v.start, v.n = pos, m
	}
	off := int(pos - v.start)
	return v.buf[off : off+n], nil
}

// copyTo writes the file's bytes from pos to end (within the file) to w.
func (v *fileView) copyTo(pos, end int64, w io.Writer) error {
	for pos < end {
		n := int(min(end-pos, int64(len(v.buf))))
		b, err := v.bytes(pos, n)
		if err != nil {
			return err
		}
		if err := writeRecord(w, b); err != nil {
			return err
		}
		pos += int64(n)
	}
	return nil
}

// incrRange is the transactions whose pages a dump holds: written after
// since, at most snapshot (the snapshot the dump pins).
type incrRange struct {
	since, snapshot uint64
}

// walk is the page walk of the dump (see the file comment): every page
// position from 2 to nextPgno - 1 (or the end of the file), writing to w
// the records recordPages finds that reach past the records before.
func (v *fileView) walk(l *format.Layout, nextPgno uint64, r incrRange, w io.Writer) error {
	ps := int64(v.ps)
	// Pages past the end of the file were never written: no page of the
	// snapshot is there, and C reads them as zeros, or dies of SIGBUS.
	last := min(nextPgno, v.pages())
	// The first page the records so far do not hold.
	covered := uint64(format.NumMetas)
	for pg := covered; pg < last; pg++ {
		hdr, err := v.bytes(int64(pg)*ps, l.PageHdr)
		if err != nil {
			return err
		}
		pages, ok := recordPages(l, hdr, pg, last, r)
		if !ok {
			continue
		}
		if end := pg + pages; end > covered {
			if err := v.copyTo(int64(pg)*ps, int64(end)*ps, w); err != nil {
				return err
			}
			covered = end
		}
	}
	return nil
}

// recordPages is the length in pages of the record that the page at pg
// with header hdr starts, if it is one: its header names it (mp_pgno), its
// mp_txnid is in r, and an overflow run is not empty and ends by page last
// (the snapshot's end or the file's). ok is false for any other page: a
// free page that holds something else (a page of a freed run's value, a
// header from a later transaction), or one of the snapshot that was not
// written in r.
func recordPages(l *format.Layout, hdr []byte, pg, last uint64, r incrRange) (pages uint64, ok bool) {
	if p, _ := format.Get64(hdr, 0); p != pg {
		return 0, false
	}
	off, ok := l.TxnIDOffset()
	if !ok {
		return 0, false
	}
	txnid, _ := format.Get64(hdr, off)
	if txnid <= r.since || txnid > r.snapshot {
		return 0, false
	}
	flags, _ := format.Get16(hdr, l.FlagsOffset())
	if flags&format.POverflow == 0 {
		return 1, true
	}
	// pg is below the file's page count and n below 2^32: no overflow.
	n, _ := format.Get32(hdr, l.PagesOffset())
	if n == 0 || pg+uint64(n) > last {
		return 0, false
	}
	return uint64(n), true
}

// IncrLoadFD is LMDB 1.0's mdb_env_incr_loadfd: IncrLoadFrom the file
// descriptor fd (on Windows a HANDLE), to its end, from its current
// position; fd stays open. A descriptor that cannot be used fails with the
// error of its first read (EBADF; on Windows ERROR_INVALID_HANDLE), where
// C takes it for an empty input (rlmdb KNOWN_C_BUGS.md row 66).
func (e *Env) IncrLoadFD(fd uintptr) error {
	if e.layout.Format != format.V10 {
		return syscall.ENOTSUP
	}
	h := openHandle(fd)
	defer h.close()
	return e.IncrLoadFrom(h)
}

// IncrLoadFrom applies an incremental dump (or several, back to back) read
// from r to the data file: each page is written where its header says, up
// to the end of the input. Applied to a copy of the file at the dump's
// txnid (a plain copy, or the result of the earlier loads of a chain), it
// makes the file the dumped environment's as it was when the dump began,
// unless the dump is C 1.0's and holds stale pages its walk took for
// headers (rlmdb KNOWN_C_BUGS.md row 72); nothing checks that the dump
// fits the file (C checks nothing either).
//
// Each dump's meta pages are written after its data pages, each step
// synced, whatever MDB_NOSYNC says (C writes the meta pages first and does
// not sync; row 65). An interrupted load (an error, a crash) leaves the
// base's meta pages, and its snapshot whole only if the dump spans at most
// two commits after the base: a third may reuse pages the base tree still
// names. Loading the same dump again completes it. A stream cut at a
// record boundary cannot be told from a whole one (C's format has neither
// a count nor a checksum) and loads as if it were.
//
// lmdb.h asks that no other task access the environment while the load
// runs, and that it be opened with MDB_WRITEMAP, which neither C's load
// nor this one needs: both write through the file, with the flag or
// without (with it, after syncing the map where the OS keeps a file's maps
// apart from its descriptors). Here:
//
//   - The load fails with EBUSY while this handle has a write transaction
//     (or SetMapSize, a copy taking its snapshot, another load runs), or
//     while a read transaction pins a snapshot: of any process in the lock
//     file's reader table (a dead process's slot counts until ReaderCheck
//     clears it), or without a lock file of any handle of the file in this
//     process. A reset read transaction may stay: it waits for the load
//     when it renews, and reads the loaded snapshot.
//   - It holds the writer lock until it is done: it waits for a write
//     transaction of another process; without a lock file, a write
//     transaction of another handle of the file makes it fail with EBUSY.
//   - The read and write transactions of this process that begin while
//     it runs wait for it, and so do Info and Stat (of every handle of the
//     file without a lock file). Processes that open the environment or begin a transaction
//     meanwhile are the caller's business, as in C.
//
// After a load that wrote meta pages, the newest of the two meta pages in
// the file is the current snapshot: it is published in the lock file
// (mti_txnid; without one, to the file's handles in this process) where C
// publishes nothing (row 65), so the next transaction of every process
// reads it, and MDB_PREVSNAPSHOT ends as at a commit. A load that wrote
// none leaves both alone. One that needs a
// larger map makes the next transaction fail with MDB_MAP_RESIZED;
// SetMapSize with 0 adopts the loaded map size.
//
// Errors: ENOTSUP for an LMDB 0.9 environment; the error of the first
// write for a read-only one, as in C (EBADF on Unix); the input's read
// errors, and EIO if it ends inside a page; MDB_CORRUPTED for a record
// with an overflow header of 0 pages, a run that starts at a meta page, or
// one that would end past the larger of the map size, the file's size and
// the map size of the meta pages loaded so far. The pages before stay
// written (as in C), and the meta pages are published as they then are.
func (e *Env) IncrLoadFrom(r io.Reader) error {
	if e.layout.Format != format.V10 {
		return syscall.ENOTSUP
	}
	pin, err := e.pin()
	if err != nil {
		return err
	}
	defer pin.Release()
	// A write transaction of this handle holds it; waiting for it on its
	// own goroutine would never end.
	if !e.writerMu.TryLock() {
		return syscall.EBUSY
	}
	defer e.writerMu.Unlock()
	if e.lockFile {
		if err := e.lockWriter(pin); err != nil {
			return err
		}
	} else if !e.mem.TryLockWriter() {
		// A write transaction of another handle, maybe on this goroutine.
		return syscall.EBUSY
	}
	// LockWriter pinned the goroutine to its thread (the mutex is the
	// thread's), so the unlock cannot fail; the in-process lock cannot.
	defer func() { _ = e.lock.UnlockWriter() }()
	// The current map: SetMapSize may have replaced the pinned one before
	// the writer lock was ours; Close may have happened (EINVAL).
	m, err := e.pin()
	if err != nil {
		return err
	}
	defer m.Release()
	// From here on no read transaction of this process (of the file's
	// handles) takes a snapshot until the gate opens again, so one that
	// has not published a snapshot yet reads the loaded one.
	e.gate.close()
	defer e.gate.open()
	if e.snapshotPinned() {
		return syscall.EBUSY
	}
	// The load writes through the descriptor, as C's does. Where a map does
	// not share the descriptor's pages (OpenBSD), what earlier commits
	// wrote through a writable map (MDB_WRITEMAP) must reach the file
	// first, or writing those pages back later would undo the load (rlmdb
	// Exclusive::take).
	if sys.MapNeedsInvalidate && e.writeMap() {
		if err := m.Sync(0, m.Len(), false); err != nil {
			return err
		}
	}
	var loaded incrLoaded
	err = e.incrLoad(m, bufio.NewReaderSize(r, incrLoadBuffer), &loaded)
	if perr := e.publishLoaded(loaded); err == nil {
		err = perr
	}
	return err
}

// snapshotPinned reports whether a read transaction pins a snapshot: an
// occupied slot of the reader table (without a lock file, the in-memory
// table of the file's handles in this process) holds a txnid. Not in C:
// the exclusivity check of an incremental load (rlmdb's pinning_readers
// and lock_if_unowned).
func (e *Env) snapshotPinned() bool {
	for _, r := range e.lock.ReaderList() {
		if r.InTxn {
			return true
		}
	}
	return false
}

// incrLoaded is what a load wrote.
type incrLoaded struct {
	// pages: data pages.
	pages bool
	// metas: meta pages (of at least one dump of the stream, all of its
	// data pages before them).
	metas bool
}

// publishLoaded follows a load (the caller holds writerMu, the writer lock
// and the gate): after one that wrote meta pages, it publishes the newest
// meta page in the file as the current snapshot (if both meta pages are
// valid; otherwise the next transaction fails on them) and ends
// MDB_PREVSNAPSHOT as a commit does (endPrevSnapshot: the loaded snapshot
// is current, and the lock file is shared again, so other processes can
// open the environment; rlmdb d846177); after one that wrote pages, it
// forgets the oldest reader this handle's writer saw. A load that wrote no
// meta page leaves the published txnid and the flag alone: publishing the
// newest txnid while the flag holds would move this handle's readers off
// the previous snapshot while it still reports that one.
func (e *Env) publishLoaded(loaded incrLoaded) error {
	if loaded.pages || loaded.metas {
		// It only grows otherwise, and the loaded txnids may be lower.
		e.writer.pgOldest = 0
	}
	if !loaded.metas {
		return nil
	}
	newest, err := e.newestMetaOnFile()
	if err != nil {
		return nil
	}
	e.lock.SetTxnID(newest.TxnID)
	return e.endPrevSnapshot(newest.TxnID)
}

// newestMetaOnFile is the newer of the two meta pages of the data file,
// read with pread as Open reads them; an error if either is not a valid
// meta page.
func (e *Env) newestMetaOnFile() (format.Meta, error) {
	var metas [format.NumMetas]format.Meta
	page := make([]byte, e.layout.MetaOffset()+format.MetaSize)
	for i := range metas {
		if err := readExactAt(e.dataFile, page, int64(i*e.pageSize)); err != nil {
			return format.Meta{}, err
		}
		meta, err := format.ReadMetaPage(page, e.layout)
		if err != nil {
			return format.Meta{}, err
		}
		metas[i] = meta
	}
	return metas[format.PickNewest(&metas)], nil
}

// incrLoad is the record loop of mdb_env_incr_loadfd (see the file comment
// for what is checked, and for the order of the writes), through map m;
// loaded says what it wrote, also when it fails.
func (e *Env) incrLoad(m *sys.DataMap, r *bufio.Reader, loaded *incrLoaded) error {
	l, ps := e.layout, e.pageSize
	size, err := sys.FileSize(e.dataFile)
	if err != nil {
		return err
	}
	limit := max(uint64(e.mapSize.Load()), uint64(size))
	buf := make([]byte, max(incrLoadChunk, ps))
	metas := heldMetas{buf: make([]byte, format.NumMetas*ps), ps: ps}
	hdr := l.PageHdr
	for {
		if _, err := io.ReadFull(r, buf[:hdr]); err != nil {
			if err == io.EOF {
				break
			}
			return inputError(err)
		}
		pgno, _ := format.Get64(buf, 0)
		flags, _ := format.Get16(buf, l.FlagsOffset())
		pages := uint64(1)
		if flags&format.POverflow != 0 {
			n, _ := format.Get32(buf, l.PagesOffset())
			pages = uint64(n)
		}
		// No run is empty, and none starts at a meta page.
		if pages == 0 || (pgno < format.NumMetas && pages != 1) {
			return format.Corrupted
		}
		if pgno > math.MaxUint64/uint64(ps) || pages > (math.MaxUint64-pgno*uint64(ps))/uint64(ps) {
			return format.Corrupted
		}
		pos, end := pgno*uint64(ps), (pgno+pages)*uint64(ps)
		if end > limit {
			return format.Corrupted
		}
		if _, err := io.ReadFull(r, buf[hdr:ps]); err != nil {
			return inputError(err)
		}
		if pgno < format.NumMetas {
			// The pages of a dump whose meta pages raise the map size lie
			// past the map and the file; the meta pages come first.
			if flags&format.PMeta != 0 {
				if meta, err := format.ReadMetaPage(buf[:ps], l); err == nil {
					limit = max(limit, meta.MapSize)
				}
			}
			// A meta page after data pages begins the next dump of the
			// stream: the one before is complete.
			if metas.dataSince {
				if err := metas.commit(e, m, loaded); err != nil {
					return err
				}
			}
			metas.hold(int(pgno), buf[:ps])
			continue
		}
		if err := writePageBytes(e.dataFile, m, buf[:ps], pos); err != nil {
			return err
		}
		loaded.pages = true
		metas.dataSince = true
		for at := pos + uint64(ps); at < end; {
			n := int(min(end-at, uint64(len(buf))))
			if _, err := io.ReadFull(r, buf[:n]); err != nil {
				return inputError(err)
			}
			if err := writePageBytes(e.dataFile, m, buf[:n], at); err != nil {
				return err
			}
			at += uint64(n)
		}
	}
	return metas.commit(e, m, loaded)
}

// inputError is the error of a read of the load's input: EIO if it ended
// inside a page (rlmdb: io::ErrorKind::UnexpectedEof, EIO to C callers),
// else the read's error.
func inputError(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return syscall.EIO
	}
	return sys.Errno(err)
}

// heldMetas are the meta pages of the dump being loaded, held back until
// its data pages are written (rlmdb KNOWN_C_BUGS.md row 65).
type heldMetas struct {
	// buf holds meta pages 0 and 1, as the dump holds them, where have says.
	buf  []byte
	have [format.NumMetas]bool
	ps   int
	// dataSince: data pages were written since the meta pages arrived.
	dataSince bool
}

// hold keeps page as meta page i.
func (h *heldMetas) hold(i int, page []byte) {
	copy(h.buf[i*h.ps:(i+1)*h.ps], page)
	h.have[i] = true
}

// commit writes the held meta pages as a commit does its meta page: after
// a sync of the data pages written before them, then synced in turn
// (whatever MDB_NOSYNC says). It sets loaded.metas when it writes the
// first meta page, so that the snapshot the file then holds is published
// also when a later write or the last sync fails (rlmdb 0ce7b9af). The
// last sync honours FailNextMetaSync and AfterNextMetaWrite, as a
// commit's does.
func (h *heldMetas) commit(e *Env, m *sys.DataMap, loaded *incrLoaded) error {
	h.dataSince = false
	if !h.have[0] && !h.have[1] {
		return nil
	}
	f := e.dataFile
	if err := sys.Fdatasync(f); err != nil {
		return err
	}
	for i, held := range h.have {
		if !held {
			continue
		}
		h.have[i] = false
		// From here on the file's meta pages may have changed, even if
		// this write fails part way.
		loaded.metas = true
		if err := writePageBytes(f, m, h.buf[i*h.ps:(i+1)*h.ps], uint64(i*h.ps)); err != nil {
			return err
		}
	}
	if err := sys.Fdatasync(f); err != nil {
		return err
	}
	return e.injectedMetaSyncError()
}

// writePageBytes pwrites b at pos of the data file and drops the map's
// copy of them where it does not see such writes by itself (OpenBSD,
// MDB_Invalidate; C's load does not, its process normally exits).
func writePageBytes(f *os.File, m *sys.DataMap, b []byte, pos uint64) error {
	if err := sys.WriteAt(f, b, int64(pos)); err != nil {
		return err
	}
	invalidateMap(m, pos, len(b))
	return nil
}

// loadGate holds the read transactions of the environment's handles in
// this process back while an incremental load rewrites the data file. Not
// in C. rlmdb takes the lock of its map and, without a lock file, of its
// in-memory reader table, which every read transaction takes to begin;
// here read transactions take no lock: one that has published its txnid
// in its reader slot looks at the gate (takeSnapshot, noLockSnapshot),
// and the load, having closed the gate, looks at the reader table
// (snapshotPinned). The atomics are sequentially consistent, so one of
// them sees the other, as mdb_txn_renew0's re-check of mti_txnid sees a
// commit (ITS#7970): the reader gives its slot up and waits, or the load
// fails with EBUSY. A reset transaction holds no txnid, so it does not
// keep the load out; it waits at Renew (rlmdb refuses the load for one of
// another handle without a lock file, whose renewal would not wait).
// Env.Info and Env.Stat hold the gate's read lock while they read the meta
// pages, so that they wait for a load and report the loaded
// snapshot, as rlmdb's do through its map's lock.
type loadGate struct {
	closed atomic.Bool
	// mu is write-locked by the load while the gate is closed; waiters
	// and holders take it for reading.
	mu sync.RWMutex
}

// close closes the gate (the load begins).
func (g *loadGate) close() {
	g.mu.Lock()
	g.closed.Store(true)
}

// open opens the gate (the load is done).
func (g *loadGate) open() {
	g.closed.Store(false)
	g.mu.Unlock()
}

// wait waits until the gate is open.
func (g *loadGate) wait() {
	g.mu.RLock()
	//lint:ignore SA2001 the lock is the wait
	g.mu.RUnlock()
}

// handle is the caller's descriptor for the duration of a dump or load
// (IncrDumpFD, IncrLoadFD), or the file of IncrDump: a duplicate of it
// (sharing its position), or, for one that cannot be used, the error C's
// first write or read on it gets, so that, as in C, it only matters once
// something is written or read (rlmdb-capi's Handle).
type handle struct {
	f   *os.File
	err error
}

// openHandle is the handle of fd.
func openHandle(fd uintptr) handle {
	if sys.InvalidHandle(fd) {
		return handle{err: sys.ErrBadHandle}
	}
	f, err := sys.DupFile(fd)
	if err != nil {
		return handle{err: sys.Errno(err)}
	}
	return handle{f: f}
}

func (h handle) close() {
	if h.f != nil {
		h.f.Close()
	}
}

// Write writes with write(2) at the descriptor's position; a write that
// takes nothing is MDB_SHORT_WRITE (os.File reports it as
// io.ErrUnexpectedEOF).
func (h handle) Write(b []byte) (int, error) {
	if h.err != nil {
		return 0, h.err
	}
	n, err := h.f.Write(b)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = format.ShortWrite
	}
	return n, sys.Errno(err)
}

// Read reads with read(2) at the descriptor's position (on Windows the end
// of a pipe is its end, as for os.File).
func (h handle) Read(b []byte) (int, error) {
	if h.err != nil {
		return 0, h.err
	}
	n, err := h.f.Read(b)
	if err == io.EOF {
		return n, err
	}
	return n, sys.Errno(err)
}
