// The dirty pages of a write transaction (mt_u.dirty_list, an MDB_ID2L;
// rlmdb core/dirty.rs).
//
// C keeps malloc'ed page copies in a list sorted by page number and finds
// them with mdb_mid2l_search in mdb_page_get before falling back to the
// map. Here each dirty page (or overflow run) is a buffer of n * psize
// bytes, and the sorted index maps each page number to the slot holding
// its buffer. Txn.page consults it first, so every read sees the
// transaction's own changes.
//
// Slots: the buffers live in a slab that only grows while the transaction
// runs, with a free list of empty slots. A page keeps its slot for as long
// as it stays dirty; only the sorted index shifts. Write cursors remember
// the slot of each page on their stack (a pageSlot). A slot is only ever a
// hint: every access by slot names the page number it expects and checks
// it, falling back to the search on a mismatch, so stale hints cost a
// search and never give the wrong buffer. Slots are per list: a nested
// transaction has its own list, where a parent's slot simply misses.
//
// Pages written to the data file before commit (mdb_page_spill) leave the
// list and are recorded in the transaction's spill set (mt_spill_pgs);
// they are read back from the map.
//
// New buffers are always zeroed (as C's default !MDB_NOMEMINIT, plus the
// parts C leaves uninitialised), which only changes bytes no reader looks
// at.
//
// Pages of the writable map: with MDB_WRITEMAP a dirty page is not a
// buffer but the page itself in the writable map (C: mdb_page_alloc takes
// me_map + pgno * psize), a slice sys.DataMap.WritablePage hands out: the
// list takes it when the page becomes dirty (add) and drops it when the
// page leaves the list. Committing then has nothing to write, and a page
// spilled (0.9) is just no longer dirty. The list is where the transaction
// keeps the map's contract (sys.DataMap.WritablePage): it takes a page
// only for a page number the transaction owns, and never two that overlap.
// Pages of the map never go to the pool. C 0.9 keeps the dirty list of
// such a transaction in the order the pages became dirty
// (mdb_mid2l_append) and mdb_page_spill takes its pages from the end of
// that order, not from the highest page numbers; the list remembers the
// order for it (pgnosByAge). C 1.0 keeps no dirty list with the flag and
// never spills. rlmdb core/dirty.rs, "Pages of the writable map".

package engine

import (
	"cmp"
	"slices"
	"sort"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// spillSet is mt_spill_pgs: page numbers this transaction wrote to the
// data file before commit.
type spillSet map[uint64]struct{}

func (s spillSet) contains(pgno uint64) bool {
	_, ok := s[pgno]
	return ok
}

// layer is the dirty and spilled pages of one ancestor of a nested
// transaction.
type layer struct {
	dirty   *dirtyPages
	spilled spillSet
}

// hints is the number of remembered positions in dirtyPages.
const hints = 16

// poolMaxBytes is the most memory a pagePool keeps between transactions.
const poolMaxBytes = 256 << 20

// pagePool keeps spare page buffers (C's me_dpages): single pages and
// overflow runs (by length; C frees those). Between write transactions it
// keeps as many single pages, and as many bytes of runs, as the last
// transaction used, each up to poolMaxBytes.
type pagePool struct {
	pageSize int
	max      int
	free     [][]byte
	used     int
	// runs are the spare overflow runs by length in pages, runBytes their
	// size; runUsed is the size of the runs taken since the last trim.
	runs              map[int][][]byte
	runBytes, runUsed int
}

func newPagePool(pageSize int) pagePool {
	return pagePool{pageSize: pageSize, max: poolMaxBytes / max(pageSize, 1)}
}

// isRun reports a buffer size of an overflow run of more than one page.
func (p *pagePool) isRun(n int) bool {
	return p.pageSize != 0 && n > p.pageSize && n%p.pageSize == 0
}

func (p *pagePool) take(n int) []byte {
	if p.isRun(n) {
		p.runUsed += n
		k := n / p.pageSize
		if l := p.runs[k]; len(l) > 0 {
			b := l[len(l)-1]
			l[len(l)-1] = nil
			p.runs[k] = l[:len(l)-1]
			p.runBytes -= n
			return b
		}
		return nil
	}
	if n != p.pageSize || p.pageSize == 0 {
		return nil
	}
	p.used++
	if k := len(p.free); k > 0 {
		b := p.free[k-1]
		p.free[k-1] = nil
		p.free = p.free[:k-1]
		return b
	}
	return nil
}

func (p *pagePool) put(b []byte) {
	if p.isRun(len(b)) {
		if p.runBytes+len(b) <= poolMaxBytes {
			if p.runs == nil {
				p.runs = make(map[int][][]byte)
			}
			k := len(b) / p.pageSize
			p.runs[k] = append(p.runs[k], b)
			p.runBytes += len(b)
		}
		return
	}
	if len(b) == p.pageSize && p.pageSize != 0 && len(p.free) < p.max {
		p.free = append(p.free, b)
	}
}

// merge adds the buffers of o (and takes its page size if p has none).
func (p *pagePool) merge(o *pagePool) {
	if p.pageSize == 0 {
		p.pageSize, p.max = o.pageSize, o.max
	}
	p.used += o.used
	p.runUsed += o.runUsed
	if len(p.free) == 0 {
		// A nested transaction borrowing its parent's spares, or giving
		// them back: take the lists themselves.
		p.free, o.free = o.free, nil
	}
	if p.runBytes == 0 {
		p.runs, p.runBytes, o.runs = o.runs, o.runBytes, nil
	}
	for _, b := range o.free {
		p.put(b)
	}
	for _, l := range o.runs {
		for _, b := range l {
			p.put(b)
		}
	}
	*o = pagePool{}
}

// trim keeps no more spare buffers than the transaction used.
func (p *pagePool) trim() {
	if len(p.free) > p.used {
		clear(p.free[p.used:])
		p.free = p.free[:p.used]
	}
	p.used = 0
	for k, l := range p.runs {
		if p.runBytes <= p.runUsed {
			break
		}
		for len(l) > 0 && p.runBytes > p.runUsed {
			l[len(l)-1] = nil
			l = l[:len(l)-1]
			p.runBytes -= k * p.pageSize
		}
		p.runs[k] = l
	}
	p.runUsed = 0
}

// scratchStack is the page-sized scratch space of the write path's
// temporary page copies (split, merge), which nest as the operations
// recurse up the tree: take returns the next buffer, release gives back
// everything taken since mark. The buffers stay for later transactions.
type scratchStack struct {
	bufs [][]byte
	n    int
}

func (s *scratchStack) mark() int { return s.n }

func (s *scratchStack) release(mark int) { s.n = mark }

// take is a scratch buffer of size bytes (not zeroed).
func (s *scratchStack) take(size int) []byte {
	if s.n == len(s.bufs) {
		s.bufs = append(s.bufs, nil)
	}
	b := s.bufs[s.n]
	if cap(b) < size {
		b = make([]byte, size)
		s.bufs[s.n] = b
	}
	s.n++
	return b[:size]
}

// pageSlot is where a dirty page's buffer is in its list's slab; only a
// hint.
type pageSlot uint32

// noSlot is no slot known: accesses through it fall back to the search.
const noSlot pageSlot = ^pageSlot(0)

type dirtyEntry struct {
	pgno uint64
	// age is when the page became dirty (pgnosByAge).
	age uint64
	buf []byte // nil: vacant
}

type dirtyIdx struct {
	pgno uint64
	slot pageSlot
}

// dirtyPages is the dirty-page list of a write transaction.
type dirtyPages struct {
	// index is mt_u.dirty_list: page number to slot, ascending.
	index  []dirtyIdx
	slots  []dirtyEntry
	vacant []pageSlot
	// hint is where pages were last found, by pgno % hints.
	hint [hints]pageSlot
	pool pagePool
	// spareIndex is the memory of an earlier index, for merge.
	spareIndex []dirtyIdx
	// m is, with MDB_WRITEMAP, the writable map that holds the dirty pages
	// (nil: buffers of the list's own; see the file comment).
	m *sys.DataMap
	// nextAge is the age the next page to become dirty gets.
	nextAge uint64
	// aged is the memory of pgnosByAge.
	aged []agedPage
}

func (d *dirtyPages) len() int { return len(d.index) }

func (d *dirtyPages) isEmpty() bool { return len(d.index) == 0 }

// at is the buffer of slot if it holds page pgno.
func (d *dirtyPages) at(slot pageSlot, pgno uint64) []byte {
	if int(slot) < len(d.slots) {
		e := &d.slots[slot]
		if e.buf != nil && e.pgno == pgno {
			return e.buf
		}
	}
	return nil
}

// searchIdx is mdb_mid2l_search: the position of the first entry whose
// pgno is >= pgno.
func (d *dirtyPages) searchIdx(pgno uint64) int {
	idx := d.index
	return sort.Search(len(idx), func(i int) bool { return idx[i].pgno >= pgno })
}

// search finds the slot of pgno by binary search and remembers it.
func (d *dirtyPages) search(pgno uint64) (pageSlot, bool) {
	i := d.searchIdx(pgno)
	if i < len(d.index) && d.index[i].pgno == pgno {
		s := d.index[i].slot
		d.hint[pgno%hints] = s
		return s, true
	}
	return noSlot, false
}

// find is the slot of dirty page pgno.
func (d *dirtyPages) find(pgno uint64) (pageSlot, bool) {
	if h := d.hint[pgno%hints]; d.at(h, pgno) != nil {
		return h, true
	}
	return d.search(pgno)
}

// lookup is the slot and buffer of pgno: through hint if it still holds
// the page, else as find finds it.
func (d *dirtyPages) lookup(hint pageSlot, pgno uint64) (pageSlot, []byte) {
	if b := d.at(hint, pgno); b != nil {
		return hint, b
	}
	s, ok := d.find(pgno)
	if !ok {
		return noSlot, nil
	}
	return s, d.at(s, pgno)
}

// get is the buffer of dirty page pgno (the whole run for overflow
// pages), nil if not dirty.
func (d *dirtyPages) get(pgno uint64) []byte {
	if b := d.at(d.hint[pgno%hints], pgno); b != nil {
		return b
	}
	s, ok := d.search(pgno)
	if !ok {
		return nil
	}
	return d.at(s, pgno)
}

// resolve is the slot of pgno: hint if it still holds the page, else by
// search.
func (d *dirtyPages) resolve(hint pageSlot, pgno uint64) (pageSlot, bool) {
	if d.at(hint, pgno) != nil {
		return hint, true
	}
	return d.find(pgno)
}

func (d *dirtyPages) contains(pgno uint64) bool {
	_, ok := d.find(pgno)
	return ok
}

// allocZeroed is mdb_page_malloc for a new page: a zero-filled buffer of n
// bytes, recycled if possible. Hand it to insert.
func (d *dirtyPages) allocZeroed(n int) []byte {
	if b := d.pool.take(n); b != nil {
		clear(b)
		return b
	}
	return make([]byte, n)
}

// allocCopy is a buffer holding a copy of src, recycled if possible.
func (d *dirtyPages) allocCopy(src []byte) []byte {
	b := d.pool.take(len(src))
	if b == nil {
		b = make([]byte, len(src))
	}
	copy(b, src)
	return b
}

// allocPageCopy is allocCopy of one page, copied as mdb_page_copy does
// (copyPage).
func (d *dirtyPages) allocPageCopy(l *format.Layout, src []byte) []byte {
	b := d.pool.take(len(src))
	if b == nil {
		b = make([]byte, len(src))
	}
	copyPage(l, b, src)
	return b
}

// allocData is a buffer of n bytes holding data at offset off and zeros
// elsewhere (a new overflow run); nil if data does not fit.
func (d *dirtyPages) allocData(n, off int, data []byte) []byte {
	if off < 0 || len(data) > n-off {
		return nil
	}
	b := d.pool.take(n)
	if b == nil {
		b = make([]byte, n)
		copy(b[off:], data)
		return b
	}
	// Zero only what data does not cover.
	end := off + copy(b[off:], data)
	clear(b[:off])
	clear(b[end:])
	return b
}

// occupy puts buf into an empty slot for pgno (not yet indexed), as the
// youngest dirty page.
func (d *dirtyPages) occupy(pgno uint64, buf []byte) pageSlot {
	var s pageSlot
	if k := len(d.vacant); k > 0 {
		s = d.vacant[k-1]
		d.vacant = d.vacant[:k-1]
	} else {
		d.slots = append(d.slots, dirtyEntry{})
		s = pageSlot(len(d.slots) - 1)
	}
	e := &d.slots[s]
	e.pgno, e.age, e.buf = pgno, d.nextAge, buf
	d.nextAge++
	return s
}

// putBuf gives buf back to the pool, unless it is a page of the writable
// map, which goes back to the map.
func (d *dirtyPages) putBuf(buf []byte) {
	if d.m == nil {
		d.pool.put(buf)
	}
}

// vacate empties slot s, recycling its buffer.
func (d *dirtyPages) vacate(s pageSlot) {
	if b := d.slots[s].buf; b != nil {
		d.putBuf(b)
		d.slots[s].buf = nil
		d.vacant = append(d.vacant, s)
	}
}

// insert is mdb_page_dirty: add a page buffer and return its slot; ok is
// false (and the buffer recycled) if the page is already dirty.
func (d *dirtyPages) insert(pgno uint64, buf []byte) (pageSlot, bool) {
	return d.insertAt(d.searchIdx(pgno), pgno, buf)
}

// insertAt is insert with i = searchIdx(pgno), found by the caller.
func (d *dirtyPages) insertAt(i int, pgno uint64, buf []byte) (pageSlot, bool) {
	if i < len(d.index) && d.index[i].pgno == pgno {
		d.putBuf(buf)
		return noSlot, false
	}
	s := d.occupy(pgno, buf)
	d.index = append(d.index, dirtyIdx{})
	copy(d.index[i+1:], d.index[i:])
	d.index[i] = dirtyIdx{pgno, s}
	d.hint[pgno%hints] = s
	return s, true
}

// remove removes a page (its buffer is recycled); false if not there.
func (d *dirtyPages) remove(pgno uint64) bool {
	i := d.searchIdx(pgno)
	if i >= len(d.index) || d.index[i].pgno != pgno {
		return false
	}
	d.vacate(d.index[i].slot)
	d.index = append(d.index[:i], d.index[i+1:]...)
	return true
}

// clear is mdb_dlist_free: removes all pages (buffers recycled).
func (d *dirtyPages) clear() {
	for _, e := range d.index {
		if b := d.slots[e.slot].buf; b != nil {
			d.putBuf(b)
		}
	}
	d.index = d.index[:0]
	clear(d.slots)
	d.slots = d.slots[:0]
	d.vacant = d.vacant[:0]
	d.hint = [hints]pageSlot{}
	for i := range d.hint {
		d.hint[i] = noSlot
	}
}

// recycle empties the list for the next write transaction and trims the
// pool to what this one used. The list keeps its pages in buffers of its
// own again (useMap).
func (d *dirtyPages) recycle() {
	d.clear()
	d.m = nil
	d.nextAge = 0
	d.pool.trim()
}

// useMap makes the list keep its pages in the writable map m (with
// MDB_WRITEMAP; see the file comment), or in buffers of its own (nil). Set
// when a write transaction begins, with the list empty; the transaction
// holds a reference on m until it ends.
func (d *dirtyPages) useMap(m *sys.DataMap) { d.m = m }

// isMapped reports whether the dirty pages are pages of the writable map
// (MDB_WRITEMAP).
func (d *dirtyPages) isMapped() bool { return d.m != nil }

// add is mdb_page_dirty for page (or run) pgno of n bytes, which starts as
// init says (initInPlace: as it is in the writable map, a spilled page
// dirty again), in a buffer of the list's own or, with a writable map, in
// the map (useMap). It returns the slot and the page, or ok false (the
// page is not added) if it is already dirty, overlaps a dirty run or, in
// the map, is not a page of the map and the file or overlaps the page it
// is copied from; also if init does not fit, or is initInPlace without a
// map. All of that would be a bug or a damaged free list. rlmdb
// DirtyPages::add.
func (d *dirtyPages) add(l *format.Layout, pgno uint64, n int, init pageInit) (pageSlot, []byte, bool) {
	ps := d.pool.pageSize
	var page []byte
	at := -1 // searchIdx(pgno), if known
	if d.m == nil {
		switch init.kind {
		case initZeroed:
			page = d.allocZeroed(n)
		case initCopy:
			if len(init.src) != n {
				return noSlot, nil, false
			}
			page = d.allocPageCopy(l, init.src)
		case initData:
			if page = d.allocData(n, l.PageHdr, init.src); page == nil {
				return noSlot, nil, false
			}
		default:
			return noSlot, nil, false
		}
	} else {
		if ps <= 0 || pgno > uint64(1<<62)/uint64(ps) {
			return noSlot, nil, false
		}
		at = d.searchIdx(pgno)
		if d.overlapsAt(at, pgno, n, ps) {
			return noSlot, nil, false
		}
		var ok bool
		if page, ok = d.m.WritablePage(int(pgno)*ps, n); !ok {
			return noSlot, nil, false
		}
		switch init.kind {
		case initZeroed:
			clear(page)
		case initCopy:
			if len(init.src) != n || sys.Overlap(page, init.src) {
				return noSlot, nil, false
			}
			copyPage(l, page, init.src)
		case initData:
			hdr := l.PageHdr
			if len(init.src) > n-hdr || sys.Overlap(page, init.src) {
				return noSlot, nil, false
			}
			end := hdr + copy(page[hdr:], init.src)
			clear(page[:hdr])
			clear(page[end:])
		case initInPlace:
		}
	}
	if at < 0 {
		at = d.searchIdx(pgno)
	}
	slot, ok := d.insertAt(at, pgno, page)
	if !ok {
		return noSlot, nil, false
	}
	return slot, page, true
}

// overlaps reports whether the run of n bytes (pages of ps bytes) at pgno
// would overlap a page or run in the list: the nearest dirty page below it
// reaches into it, or the nearest one from it on starts inside it.
func (d *dirtyPages) overlaps(pgno uint64, n, ps int) bool {
	return d.overlapsAt(d.searchIdx(pgno), pgno, n, ps)
}

// overlapsAt is overlaps with i = searchIdx(pgno), found by the caller.
func (d *dirtyPages) overlapsAt(i int, pgno uint64, n, ps int) bool {
	pages := uint64((n + ps - 1) / ps)
	if i < len(d.index) && d.index[i].pgno-pgno < pages {
		return true
	}
	if i == 0 {
		return false
	}
	below := d.index[i-1]
	return below.pgno+uint64((len(d.slots[below.slot].buf)+ps-1)/ps) > pgno
}

// pgnosByAge appends to buf the page numbers in the order the pages
// became dirty, oldest first (C 0.9's dirty list with MDB_WRITEMAP, see
// the file comment).
func (d *dirtyPages) pgnosByAge(buf []uint64) []uint64 {
	aged := d.aged[:0]
	for _, e := range d.index {
		aged = append(aged, agedPage{d.slots[e.slot].age, e.pgno})
	}
	slices.SortFunc(aged, func(a, b agedPage) int { return cmp.Compare(a.age, b.age) })
	d.aged = aged
	for _, e := range aged {
		buf = append(buf, e.pgno)
	}
	return buf
}

// agedPage is a dirty page's number and when it became dirty.
type agedPage struct{ age, pgno uint64 }

// forEach calls f with every page (number, slot, buffer) in page order.
func (d *dirtyPages) forEach(f func(pgno uint64, slot pageSlot, buf []byte)) {
	for _, e := range d.index {
		if b := d.slots[e.slot].buf; b != nil {
			f(e.pgno, e.slot, b)
		}
	}
}

// retain keeps the pages for which keep returns true (one pass, in page
// order); the others' buffers are recycled.
func (d *dirtyPages) retain(keep func(pgno uint64, buf []byte) bool) {
	out := d.index[:0]
	for _, e := range d.index {
		b := d.slots[e.slot].buf
		if b == nil {
			continue
		}
		if keep(e.pgno, b) {
			out = append(out, e)
			continue
		}
		d.vacate(e.slot)
	}
	d.index = out
}

// merge merges o (a committing child's list) in: its buffers replace ours
// for the same page, in the slot that page has here (ours are recycled),
// its other pages get slots here, and its spare buffers join ours.
func (d *dirtyPages) merge(o *dirtyPages) {
	d.pool.merge(&o.pool)
	if len(o.index) == 0 {
		return
	}
	mine := d.index
	// Merge into the spare index (the one replaced last time), so that a
	// parent merging child after child allocates nothing.
	merged := slices.Grow(d.spareIndex[:0], len(mine)+len(o.index))
	j := 0
	for _, e := range o.index {
		for j < len(mine) && mine[j].pgno < e.pgno {
			merged = append(merged, mine[j])
			j++
		}
		buf := o.slots[e.slot].buf
		if buf == nil {
			continue
		}
		var s pageSlot
		if j < len(mine) && mine[j].pgno == e.pgno {
			s = mine[j].slot
			if old := d.slots[s].buf; old != nil {
				d.putBuf(old)
			}
			d.slots[s].buf = buf
			j++
		} else {
			s = d.occupy(e.pgno, buf)
		}
		merged = append(merged, dirtyIdx{e.pgno, s})
	}
	merged = append(merged, mine[j:]...)
	d.index, d.spareIndex = merged, mine[:0]
	o.forget()
}

// forget empties the list without recycling its buffers (merge gave them
// to another list), keeping its memory.
func (d *dirtyPages) forget() {
	d.index = d.index[:0]
	clear(d.slots)
	d.slots = d.slots[:0]
	d.vacant = d.vacant[:0]
	for i := range d.hint {
		d.hint[i] = noSlot
	}
	d.pool = pagePool{}
}

// newDirtyPages is an empty list with a pool for pages of pageSize bytes.
func newDirtyPages(pageSize int) *dirtyPages {
	d := &dirtyPages{pool: newPagePool(pageSize)}
	for i := range d.hint {
		d.hint[i] = noSlot
	}
	return d
}
