// The writable data map of MDB_WRITEMAP (rlmdb os/mod.rs MapPage, the
// writable_ptr and write_meta of os/unix.rs and os/windows.rs DataMap;
// mdb.c 0.9.37 mdb_page_alloc line 2321, mdb_env_write_meta's WRITEMAP
// branch line 3974): the pages of a write transaction handed out of the
// map, and the meta page written through it. Syncing the map (msync,
// FlushViewOfFile) is in datamap_unix.go and datamap_windows.go.
//
// With MDB_WRITEMAP a write transaction's dirty pages are pages of the
// writable map instead of buffers written with pwrite at commit, the meta
// page is written through the map and both are synced with msync. That is
// also what makes the flag usable on OpenBSD, which keeps a file's mapped
// pages apart from what pwrite and pread see (MapNeedsInvalidate):
// processes with the flag, C or Go, all write through their maps, and
// lmdb.h forbids mixing them with processes without it.

package sys

import (
	"sync/atomic"
	"unsafe"
)

// Writable reports whether the map was made for writing (MDB_WRITEMAP).
func (m *DataMap) Writable() bool { return m.writable }

// WritablePage returns n bytes at off of a writable map, for a write
// transaction's dirty page or overflow run (C: me_map + pgno * psize), or
// ok false if the map is not writable, the range is empty, overlaps the
// meta pages (which are written with WriteMeta only), or reaches past the
// map or the end of the file. The slice's capacity ends with it.
//
// The caller's part of the contract (rlmdb's MapPage::claim): it asks
// only for pages the transaction owns, a page of the free list (which
// LMDB's MVCC invariant keeps out of every live snapshot), a new page past
// the end of the last snapshot, or one it wrote and spilled itself, so no
// read transaction of any process reads them while it writes; and it holds
// at most one slice of each page (the engine's dirty list refuses a page
// or run that overlaps one it holds, and the page a new one is copied
// from).
func (m *DataMap) WritablePage(off, n int) ([]byte, bool) {
	end := off + n
	if !m.writable || n <= 0 || off < m.metaEnd || end < off || end > len(m.data) {
		return nil, false
	}
	if int64(end) > m.knownSize.Load() && !m.refreshSize(end) {
		return nil, false
	}
	return m.data[off:end:end], true
}

// WriteMeta writes fields at off of the meta pages of a writable map, and
// then txnid right after them with an atomic store (mdb_env_write_meta
// with MDB_WRITEMAP: C stores the other fields, issues a barrier
// (__sync_synchronize, ITS#7969) and stores mm_txnid last, because other
// processes read the meta pages concurrently and check what they read
// against the txnid). It reports false, writing nothing, if the map is not
// writable, the range is not inside the meta pages and the file, or the
// txnid is not 8-byte aligned in the map (it always is in a meta page).
func (m *DataMap) WriteMeta(off int, fields []byte, txnid uint64) bool {
	at := off + len(fields)
	end := at + 8
	if !m.writable || off < 0 || end < off || end > min(m.metaEnd, len(m.data)) || at%8 != 0 {
		return false
	}
	if int64(end) > m.knownSize.Load() && !m.refreshSize(end) {
		return false
	}
	copy(m.data[off:at], fields)
	// unsafe: m.data[at:end] lies inside the mapping (checked above), which
	// starts on a page boundary, so with at%8 == 0 the address is 8-byte
	// aligned, as an atomic store needs; nothing else in this process
	// writes the meta pages while the writer, which holds the writer lock,
	// does, and readers copy them (ReadMeta) and check the txnid. The store
	// is a release store on arm64 (STLR): the fields copied before it reach
	// memory first, as after C's barrier. The value is native-endian, as
	// MDB_meta's fields are.
	atomic.StoreUint64((*uint64)(unsafe.Pointer(&m.data[at])), txnid)
	return true
}

// Overlap reports whether the memory of a and b overlaps (empty slices
// overlap nothing). The engine refuses to copy a page onto memory it
// overlaps: with MDB_WRITEMAP a damaged free list can make the page a
// transaction copies from the page it copies to (rlmdb page_alloc_with,
// MapPage::claim's apart).
func Overlap(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	// unsafe: only the addresses are compared, never converted back to
	// pointers; both slices are alive for the call.
	pa := uintptr(unsafe.Pointer(unsafe.SliceData(a)))
	pb := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return pa < pb+uintptr(len(b)) && pb < pa+uintptr(len(a))
}
