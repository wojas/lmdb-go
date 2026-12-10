package engine

// The opt-in feature split-freelist (SplitFreelist): a write transaction
// that frees more pages than one page of free-list record holds saves them
// in several records of at most one page each, under the keys T .. T+n-1
// from its own txnid T, and writes its snapshot into both meta pages,
// under P = T + (n &^ 1) and P+1; Txn.ID after Prepare is P+1, the ID the
// commit publishes (rlmdb docs/split-freelist-details.md). rlmdb's
// tests/split_freelist.rs and freelist.rs's split_free_pages_audit.
//
// Checked here, in both formats and at small 1.0 page sizes: the records
// (keys, sizes, order of the pages), the IDs a transaction reports and
// publishes, the two meta pages, that every page is used once, that a
// reader of an older snapshot keeps its pages, that the next writer reuses
// the freed pages sooner than without the feature, that the previous
// snapshot stays intact when a later writer writes pages and aborts, that
// a split commit cannot be rolled back, a pair a dying process left half
// written, failed meta writes, NoLock (with a stale reader after another
// process's split commit), and that nothing changes with the feature off
// or where one record suffices. The feature is rlmdb's own, so C has no
// equivalent; tests/lockfile/splitfreelist_test.go compares the files
// with rlmdb's and has C read them.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// splitLayout is a format and, for 1.0, a page size (0: the OS page size).
type splitLayout struct {
	f  format.Format
	ps int
}

func (c splitLayout) String() string { return fmt.Sprintf("%v/%d", c.f, c.ps) }

// splitLayouts are the formats and 1.0 page sizes the tests run in.
var splitLayouts = []splitLayout{
	{format.V09, 0},
	{format.V10, 256},
	{format.V10, 1024},
	{format.V10, 4096},
}

// splitOptions are the options of an environment of layout c with the
// feature on (split) or off, and flags; MDB_NOSYNC unless flags has
// MDB_NOMETASYNC.
func splitOptions(c splitLayout, split bool, flags uint32) Options {
	if flags&format.NoMetaSync == 0 {
		flags |= format.NoSync
	}
	o := Options{Format: c.f, PageSize: c.ps, MapSize: 256 << 20, Flags: flags, OpenLock: OpenMemLock}
	if split {
		o.Features.Enable(SplitFreelist)
	}
	return o
}

// openSplit opens the environment at dir with splitOptions; it is closed
// with the test.
func openSplit(t *testing.T, dir string, c splitLayout, split bool, flags uint32) *Env {
	t.Helper()
	env, err := Open(dir, splitOptions(c, split, flags))
	if err != nil {
		t.Fatalf("%v: %v", c, err)
	}
	t.Cleanup(func() { env.Close() })
	if env.HasFeature(SplitFreelist) != split {
		t.Fatalf("split-freelist on: %v, want %v", !split, split)
	}
	return env
}

// sKey is the key of value i.
func sKey(i uint32) []byte { return binary.BigEndian.AppendUint32(nil, i) }

// sValue is value i of n bytes, telling i and round apart.
func sValue(i uint32, round byte, n int) []byte {
	v := bytes.Repeat([]byte{round}, n)
	binary.LittleEndian.PutUint32(v, i)
	return v
}

// sBig is the length of a value that takes 4 overflow pages.
func sBig(env *Env) int { return 3 * env.pageSize }

// sMaxfree is maxfree_1pg: how many page numbers a record of one page
// holds.
func sMaxfree(env *Env) int { return env.layout.MaxFree1Pg(env.pageSize) }

// sValuesFor is how many big values to free about records records' worth
// of pages.
func sValuesFor(env *Env, records float64) uint32 {
	return uint32(math.Ceil(records * float64(sMaxfree(env)) / 4))
}

// sFill stores count big values (round round) from key from on and
// commits.
func sFill(t *testing.T, env *Env, from, count uint32, round byte) {
	t.Helper()
	n := sBig(env)
	w := beginW(t, env)
	for i := from; i < from+count; i++ {
		if err := w.Put(MainDBI, sKey(i), sValue(i, round, n), 0); err != nil {
			w.Abort()
			t.Fatal(err)
		}
	}
	must(t, w.Commit())
}

// sDelete deletes values from .. from+count-1 in w.
func sDelete(t *testing.T, w *Txn, from, count uint32) {
	t.Helper()
	for i := from; i < from+count; i++ {
		if err := w.Del(MainDBI, sKey(i), nil); err != nil {
			w.Abort()
			t.Fatalf("del %d: %v", i, err)
		}
	}
}

// deletePrepared deletes values from .. from+count-1, prepares and
// commits; it returns the ID the transaction had while open and the one
// it had after the prepare.
func deletePrepared(t *testing.T, env *Env, from, count uint32) (uint64, uint64) {
	t.Helper()
	w := beginW(t, env)
	sDelete(t, w, from, count)
	openID := w.ID()
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatalf("prepare: %v %v", ended, err)
	}
	id := w.ID()
	must(t, w.Commit())
	return openID, id
}

// lastTxnID is the environment's last committed txnid.
func lastTxnID(t *testing.T, env *Env) uint64 {
	t.Helper()
	info, err := env.Info()
	must(t, err)
	return info.LastTxnID
}

// freeRecord is a free DB record: its key and page numbers, as stored
// (descending).
type freeRecord struct {
	id    uint64
	pages []uint64
}

// freeRecords are the free DB records of the newest snapshot, by key.
func freeRecords(t *testing.T, env *Env) []freeRecord {
	t.Helper()
	r := beginR(t, env)
	defer r.Abort()
	c, err := r.OpenCursor(FreeDBI)
	must(t, err)
	defer c.Close()
	var out []freeRecord
	for {
		k, v, err := c.Get(nil, nil, format.Next)
		if err == format.NotFound {
			return out
		}
		must(t, err)
		id := binary.NativeEndian.Uint64(k)
		words := make([]uint64, len(v)/8)
		for i := range words {
			words[i] = binary.NativeEndian.Uint64(v[8*i:])
		}
		if int(words[0]) != len(words)-1 {
			t.Fatalf("record %d: count %d of %d", id, words[0], len(words)-1)
		}
		out = append(out, freeRecord{id, words[1:]})
	}
}

// recordsFrom are the records with keys from from on.
func recordsFrom(recs []freeRecord, from uint64) []freeRecord {
	i := 0
	for i < len(recs) && recs[i].id < from {
		i++
	}
	return recs[i:]
}

// checkPages checks that every page of the newest snapshot is used once:
// the engine's audit (which walks the trees and the free list), and
// rlmdb's count check: the free records' pages are distinct and in range,
// and with the trees' pages and the meta pages they cover the file.
func checkPages(t *testing.T, env *Env) {
	t.Helper()
	mustAudit(t, env)
	info, err := env.Info()
	must(t, err)
	r := beginR(t, env)
	inTrees := uint64(0)
	for _, db := range []DBI{MainDBI, FreeDBI} {
		st, err := r.Stat(db)
		must(t, err)
		inTrees += st.BranchPages + st.LeafPages + st.OverflowPages
	}
	r.Abort()
	seen := map[uint64]bool{}
	for _, rec := range freeRecords(t, env) {
		for i, p := range rec.pages {
			if i > 0 && rec.pages[i-1] <= p {
				t.Fatalf("record %d is not descending", rec.id)
			}
			if p < 2 || p > info.LastPgno {
				t.Fatalf("page %d of record %d", p, rec.id)
			}
			if seen[p] {
				t.Fatalf("page %d twice in the free DB", p)
			}
			seen[p] = true
		}
	}
	if 2+inTrees+uint64(len(seen)) != info.LastPgno+1 {
		t.Fatalf("pages lost: 2 + %d + %d != %d", inTrees, len(seen), info.LastPgno+1)
	}
}

// filePages are the first n pages of the data file in dir.
func filePages(t *testing.T, dir string, ps, n int) []byte {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "data.mdb"))
	must(t, err)
	defer f.Close()
	buf := make([]byte, n*ps)
	_, err = f.ReadAt(buf, 0)
	must(t, err)
	return buf
}

// writeFilePage writes page as page pgno of the data file in dir.
func writeFilePage(t *testing.T, dir string, ps, pgno int, page []byte) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "data.mdb"), os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	_, err = f.WriteAt(page, int64(pgno*ps))
	must(t, err)
	must(t, f.Sync())
}

// fileMetas are the two meta pages in the data file of env in dir.
func fileMetas(t *testing.T, env *Env, dir string) [2]format.Meta {
	t.Helper()
	ps := env.pageSize
	file := filePages(t, dir, ps, 2)
	var m [2]format.Meta
	for i := range m {
		var ok bool
		if m[i], ok = format.ReadMeta(file[i*ps+env.layout.MetaOffset():]); !ok {
			t.Fatal("meta page", i)
		}
	}
	return m
}

// pageStamp is the txnid stamped on page pgno of the data file of a 1.0
// environment in dir (mp_txnid, at offset 8 of the page header).
func pageStamp(t *testing.T, dir string, ps int, pgno uint64) uint64 {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "data.mdb"))
	must(t, err)
	defer f.Close()
	var buf [8]byte
	_, err = f.ReadAt(buf[:], int64(pgno)*int64(ps)+8)
	must(t, err)
	return binary.NativeEndian.Uint64(buf[:])
}

// checkPair checks the meta pages after a split commit that began as tid
// and published f: meta page f&1 holds f, the other f-1, both the same
// snapshot; f-1 has tid's parity.
func checkPair(t *testing.T, env *Env, dir string, tid, f uint64) {
	t.Helper()
	m := fileMetas(t, env, dir)
	second, first := m[f&1], m[(f-1)&1]
	if second.TxnID != f || first.TxnID != f-1 {
		t.Fatalf("%d: meta pages %d and %d, want %d and %d", tid, m[0].TxnID, m[1].TxnID, f-1, f)
	}
	if first.TxnID&1 != tid&1 {
		t.Fatal("the parity of the first meta page")
	}
	if first.DBs != second.DBs || first.LastPgno != second.LastPgno || first.MapSize != second.MapSize {
		t.Fatalf("not the same snapshot twice: %+v %+v", first, second)
	}
	if got := lastTxnID(t, env); got != f {
		t.Fatalf("last txnid %d, want %d", got, f)
	}
	if env.layout.Format == format.V10 {
		// The pages carry the first txnid: a writer under MDB_PREVSNAPSHOT
		// begins as f and must not take them for its own.
		if got := pageStamp(t, dir, env.pageSize, first.DBs[format.FreeDBI].Root); got != f-1 {
			t.Fatalf("the free DB's root is stamped %d, want %d", got, f-1)
		}
	}
}

// checkSplit checks the records a split commit of a transaction that
// began as tid and published f left: keys tid .. tid+n-1 with n > 1 and
// f == tid + (n | 1), full records but the last, the lowest pages under
// the lowest key. It returns n.
func checkSplit(t *testing.T, env *Env, tid, f uint64) uint64 {
	t.Helper()
	max := sMaxfree(env)
	split := recordsFrom(freeRecords(t, env), tid)
	n := uint64(len(split))
	if n < 2 {
		t.Fatalf("%d records from %d", n, tid)
	}
	for i, rec := range split {
		if rec.id != tid+uint64(i) {
			t.Fatalf("record %d at %d, want key %d", rec.id, i, tid+uint64(i))
		}
		if i+1 < len(split) && len(rec.pages) != max {
			t.Fatalf("record %d holds %d pages, not %d", rec.id, len(rec.pages), max)
		}
		if len(rec.pages) == 0 || len(rec.pages) > max {
			t.Fatalf("record %d holds %d pages", rec.id, len(rec.pages))
		}
		if i > 0 && split[i-1].pages[0] >= rec.pages[len(rec.pages)-1] {
			t.Fatal("pages out of order")
		}
	}
	if f != tid+(n|1) {
		t.Fatalf("published %d for %d records from %d", f, n, tid)
	}
	if f&1 == tid&1 || tid+n-1 >= f {
		t.Fatalf("published %d for %d records from %d", f, n, tid)
	}
	return n
}

// cantRollback checks that Rollback(id) is refused.
func cantRollback(t *testing.T, env *Env, id uint64) {
	t.Helper()
	if err := env.Rollback(id); err != format.CantRollback {
		t.Fatalf("Rollback(%d): %v", id, err)
	}
}

// getValue is the value of key i in r, nil if there is none.
func getValue(t *testing.T, r *Txn, i uint32) []byte {
	t.Helper()
	v, err := r.Get(MainDBI, sKey(i))
	if err == format.NotFound {
		return nil
	}
	must(t, err)
	return v
}

func TestSplitFreelistOffByDefault(t *testing.T) {
	for _, c := range splitLayouts {
		env := openSplit(t, t.TempDir(), c, false, 0)
		count := sValuesFor(env, 2.5)
		sFill(t, env, 0, count, 1)
		openID, id := deletePrepared(t, env, 0, count)
		if openID != id || lastTxnID(t, env) != id {
			t.Fatalf("%v: %d, %d", c, openID, id)
		}
		recs := freeRecords(t, env)
		last := recs[len(recs)-1]
		if last.id != id || len(last.pages) <= 2*sMaxfree(env) {
			t.Fatalf("%v: not one big record: %d with %d pages", c, last.id, len(last.pages))
		}
		checkPages(t, env)
	}
}

func TestSplitFreelistRecordsAndTheCommitID(t *testing.T) {
	for _, c := range splitLayouts {
		// 0.9 at the OS page size needs megabytes per record: one size.
		sizes := []float64{1.5, 2.5, 3.5, 4.5, 7.2}
		if c.f == format.V09 {
			sizes = []float64{2.5}
		}
		parities := map[uint64]bool{}
		for _, records := range sizes {
			dir := t.TempDir()
			env := openSplit(t, dir, c, true, 0)
			count := sValuesFor(env, records)
			sFill(t, env, 0, count, 1)
			tid, f := deletePrepared(t, env, 0, count)
			n := checkSplit(t, env, tid, f)
			parities[n&1] = true
			// Both meta pages hold the snapshot: the first under T's
			// parity, the second under the next txnid, which is published.
			checkPair(t, env, dir, tid, f)
			checkPages(t, env)
			// The next transaction follows the ID published.
			w := beginW(t, env)
			if w.ID() != f+1 {
				t.Fatalf("%v %v: next writer %d, want %d", c, records, w.ID(), f+1)
			}
			w.Abort()
			r := beginR(t, env)
			if r.ID() != f {
				t.Fatalf("%v %v: reader %d, want %d", c, records, r.ID(), f)
			}
			r.Abort()
			// And so after a reopen.
			env.Close()
			env = openSplit(t, dir, c, false, 0)
			if got := lastTxnID(t, env); got != f {
				t.Fatalf("reopened at %d, want %d", got, f)
			}
			w = beginW(t, env)
			if w.ID() != f+1 {
				t.Fatalf("reopened: next writer %d, want %d", w.ID(), f+1)
			}
			w.Abort()
			checkPages(t, env)
			env.Close()
		}
		if c.f == format.V10 && len(parities) != 2 {
			t.Fatalf("%v: only one parity of n", c)
		}
	}
}

func TestSplitFreelistOneRecordWhereItFits(t *testing.T) {
	for _, c := range splitLayouts {
		env := openSplit(t, t.TempDir(), c, true, 0)
		// Well within one page of record.
		count := sValuesFor(env, 0.5)
		sFill(t, env, 0, count, 1)
		openID, id := deletePrepared(t, env, 0, count)
		if openID != id {
			t.Fatalf("%v: %d, %d", c, openID, id)
		}
		if recs := freeRecords(t, env); recs[len(recs)-1].id != id {
			t.Fatal("a record above the commit's ID")
		}
		checkPages(t, env)
		// A transaction without changes prepares as an empty commit.
		w := beginW(t, env)
		if ended, err := w.Prepare(); !ended || err != nil {
			t.Fatal(ended, err)
		}
		if got := lastTxnID(t, env); got != id {
			t.Fatalf("an empty commit published %d", got)
		}
	}
}

func TestSplitFreelistPlainCommitSplitsToo(t *testing.T) {
	env := openSplit(t, t.TempDir(), splitLayout{format.V10, 512}, true, 0)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	w := beginW(t, env)
	sDelete(t, w, 0, count)
	tid := w.ID()
	must(t, w.Commit())
	f := lastTxnID(t, env)
	if f <= tid {
		t.Fatal(f, tid)
	}
	checkSplit(t, env, tid, f)
	checkPages(t, env)
}

func TestSplitFreelistNestedTransactions(t *testing.T) {
	env := openSplit(t, t.TempDir(), splitLayout{format.V10, 512}, true, 0)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	w := beginW(t, env)
	tid := w.ID()
	child, err := env.BeginTxn(w, 0)
	must(t, err)
	if child.ID() != tid {
		t.Fatal(child.ID(), tid)
	}
	sDelete(t, child, 0, count/2)
	must(t, child.Commit())
	// An aborted child frees nothing.
	child, err = env.BeginTxn(w, 0)
	must(t, err)
	sDelete(t, child, count/2, count-count/2)
	child.Abort()
	sDelete(t, w, count/2, count-count/2)
	if w.ID() != tid {
		t.Fatal(w.ID(), tid)
	}
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatal(ended, err)
	}
	f := w.ID()
	must(t, w.Commit())
	checkSplit(t, env, tid, f)
	checkPages(t, env)
}

// TestSplitFreelistReaderKeepsItsPages: a reader of the snapshot before a
// split commit keeps all its pages, however much later writers write;
// once it is gone, the pages are reused.
func TestSplitFreelistReaderKeepsItsPages(t *testing.T) {
	for _, c := range splitLayouts[1:] {
		env := openSplit(t, t.TempDir(), c, true, 0)
		n := sBig(env)
		count := sValuesFor(env, 4.5)
		sFill(t, env, 0, count, 1)
		reader := beginR(t, env)
		tid, f := deletePrepared(t, env, 0, count)
		checkSplit(t, env, tid, f)
		for round := byte(2); round < 6; round++ {
			sFill(t, env, count, count, round)
			w := beginW(t, env)
			sDelete(t, w, count, count)
			must(t, w.Commit())
			checkPages(t, env)
		}
		for i := uint32(0); i < count; i++ {
			if !bytes.Equal(getValue(t, reader, i), sValue(i, 1, n)) {
				t.Fatalf("%v: value %d changed", c, i)
			}
		}
		reader.Abort()
		// Without the reader, the pages of the old values are reused.
		info, err := env.Info()
		must(t, err)
		for round := byte(6); round < 9; round++ {
			sFill(t, env, 0, count, round)
			w := beginW(t, env)
			sDelete(t, w, 0, count)
			must(t, w.Commit())
			checkPages(t, env)
		}
		after, err := env.Info()
		must(t, err)
		if after.LastPgno != info.LastPgno {
			t.Fatalf("%v: the file grew from page %d to %d", c, info.LastPgno, after.LastPgno)
		}
	}
}

// TestSplitFreelistFreedPagesAreReusedSooner: the writer after a split
// commit may reuse the pages it freed (those below its ID), where after a
// single record it must wait a commit more: writing the same data again
// grows the file less with the feature.
func TestSplitFreelistFreedPagesAreReusedSooner(t *testing.T) {
	growth := func(split bool) uint64 {
		env := openSplit(t, t.TempDir(), splitLayout{format.V10, 1024}, split, 0)
		count := sValuesFor(env, 6)
		sFill(t, env, 0, count, 1)
		before, err := env.Info()
		must(t, err)
		deletePrepared(t, env, 0, count)
		sFill(t, env, 0, count, 2)
		checkPages(t, env)
		after, err := env.Info()
		must(t, err)
		env.Close()
		return after.LastPgno - before.LastPgno
	}
	with, without := growth(true), growth(false)
	if with*4 >= without {
		t.Fatalf("grew %d pages with the feature, %d without", with, without)
	}
}

// TestSplitFreelistCannotBeRolledBack: both meta pages hold the split
// commit's snapshot, so a rollback could only step back to the same data,
// which is refused (C 1.0's rollback would step back and report success).
// A program that needs an undo sees at the prepare that the ID rose, and
// aborts the prepared transaction instead: that always works.
func TestSplitFreelistCannotBeRolledBack(t *testing.T) {
	for _, c := range splitLayouts[1:] {
		dir := t.TempDir()
		env := openSplit(t, dir, c, true, 0)
		n := sBig(env)
		count := sValuesFor(env, 4.5)
		sFill(t, env, 0, count, 1)
		before := lastTxnID(t, env)

		// The two-phase pattern: the ID rose, so abort instead.
		w := beginW(t, env)
		sDelete(t, w, 0, count)
		tid := w.ID()
		if ended, err := w.Prepare(); ended || err != nil {
			t.Fatal(ended, err)
		}
		if w.ID() <= tid {
			t.Fatalf("%v: the ID did not rise: %d", c, w.ID())
		}
		w.Abort()
		if got := lastTxnID(t, env); got != before {
			t.Fatalf("%v: the abort published %d", c, got)
		}
		r := beginR(t, env)
		if !bytes.Equal(getValue(t, r, 0), sValue(0, 1, n)) {
			t.Fatal("the abort lost a value")
		}
		r.Abort()
		checkPages(t, env)

		// Committed: neither ID of the pair, nor the one it began with,
		// can be rolled back, and the data stays.
		tid, f := deletePrepared(t, env, 0, count)
		checkSplit(t, env, tid, f)
		for _, id := range []uint64{f, f - 1, tid, tid + 1} {
			cantRollback(t, env, id)
		}
		checkPair(t, env, dir, tid, f)
		r = beginR(t, env)
		if getValue(t, r, 0) != nil {
			t.Fatal("a deleted value is back")
		}
		r.Abort()
		checkPages(t, env)
		// The next writer follows the published ID.
		w = beginW(t, env)
		if w.ID() != f+1 {
			t.Fatal(w.ID(), f+1)
		}
		w.Abort()
	}
}

// TestSplitFreelistAbortingSuccessor is the case a single meta page would
// get wrong: after the split commit, the next writer reuses the pages of
// the snapshot before it, writes them (a prepare) and does not commit.
// The previous meta page holds the split commit's own snapshot, so
// MDB_PREVSNAPSHOT and a rollback find intact data, not the overwritten
// snapshot.
func TestSplitFreelistAbortingSuccessor(t *testing.T) {
	for _, c := range splitLayouts {
		dir := t.TempDir()
		env := openSplit(t, dir, c, true, 0)
		n := sBig(env)
		count := sValuesFor(env, 3.5)
		sFill(t, env, 0, count, 1)
		tid, f := deletePrepared(t, env, 0, count)
		checkSplit(t, env, tid, f)

		// The successor reuses the freed pages (same keys, same sizes),
		// writes them, then gives up.
		w := beginW(t, env)
		if w.ID() != f+1 {
			t.Fatal(w.ID(), f+1)
		}
		for i := uint32(0); i < count; i++ {
			must(t, w.Put(MainDBI, sKey(i), sValue(i, 2, n), 0))
		}
		if ended, err := w.Prepare(); ended || err != nil {
			t.Fatal(ended, err)
		}
		w.Abort()
		if got := lastTxnID(t, env); got != f {
			t.Fatal(got, f)
		}
		checkPages(t, env)
		cantRollback(t, env, f)
		env.Close()

		// The previous snapshot: the split commit's, with the values gone.
		prev := openSplit(t, dir, c, false, format.NoLock|format.ReadOnly|format.PrevSnapshot)
		if got := lastTxnID(t, prev); got != f-1 {
			t.Fatalf("%v: the previous snapshot is %d, want %d", c, got, f-1)
		}
		r := beginR(t, prev)
		if r.ID() != f-1 {
			t.Fatal(r.ID(), f-1)
		}
		if got := scan(t, prev, MainDBI); len(got) != 0 {
			t.Fatalf("%v: the deleted values are back (%d)", c, len(got))
		}
		r.Abort()
		prev.Close()

		// And the newest one, as before.
		env = openSplit(t, dir, c, false, 0)
		checkPair(t, env, dir, tid, f)
		checkPages(t, env)
		env.Close()
	}
}

// TestSplitFreelistHalfWrittenPair: a process died between the two meta
// writes (here: the second page is put back by hand), so the file holds
// the split commit's snapshot and the one before it, two or more txnids
// apart. Nothing repairs it: an environment opened with MDB_PREVSNAPSHOT
// reads the old snapshot, a writer begins after the newest one without
// writing anything, and its commit replaces the old page (rlmdb 04b083c).
func TestSplitFreelistHalfWrittenPair(t *testing.T) {
	for _, c := range splitLayouts {
		dir := t.TempDir()
		env := openSplit(t, dir, c, true, 0)
		n := sBig(env)
		count := sValuesFor(env, 2.5)
		sFill(t, env, 0, count, 1)
		oldID := lastTxnID(t, env)
		ps := env.pageSize
		oldPage := int(oldID & 1)
		before := bytes.Clone(filePages(t, dir, ps, 2)[oldPage*ps : (oldPage+1)*ps])
		tid, f := deletePrepared(t, env, 0, count)
		checkSplit(t, env, tid, f)
		if int(f&1) != oldPage {
			t.Fatal("the second meta page is not the old one")
		}
		env.Close()

		// Put the old snapshot back: the file as the dying process left it.
		writeFilePage(t, dir, ps, oldPage, before)

		// The old snapshot can still be read on purpose, intact.
		prev := openSplit(t, dir, c, false, format.NoLock|format.ReadOnly|format.PrevSnapshot)
		if got := lastTxnID(t, prev); got != oldID {
			t.Fatal(got, oldID)
		}
		r := beginR(t, prev)
		if !bytes.Equal(getValue(t, r, 0), sValue(0, 1, n)) {
			t.Fatal("the old snapshot is not intact")
		}
		r.Abort()
		prev.Close()

		// A writer begins after the newest snapshot and writes nothing
		// before its commit, which replaces the old page.
		env = openSplit(t, dir, c, false, 0)
		pair := func() [2]uint64 {
			m := fileMetas(t, env, dir)
			return [2]uint64{m[oldPage].TxnID, m[oldPage^1].TxnID}
		}
		if got := pair(); got != [2]uint64{oldID, f - 1} {
			t.Fatal(got)
		}
		if got := lastTxnID(t, env); got != f-1 {
			t.Fatal(got, f-1)
		}
		w := beginW(t, env)
		if w.ID() != f {
			t.Fatal(w.ID(), f)
		}
		if got := pair(); got != [2]uint64{oldID, f - 1} {
			t.Fatal("the begin wrote a meta page:", got)
		}
		must(t, w.Put(MainDBI, sKey(0), sValue(0, 2, n), 0))
		must(t, w.Commit())
		if got := pair(); got != [2]uint64{f, f - 1} {
			t.Fatal(got)
		}
		checkPages(t, env)
		env.Close()
	}
}

// TestSplitFreelistFailedFirstMetaWrite: the first meta write of a split
// commit fails (the sync after it, injected): as for any commit, the
// error is returned, nothing is published, the data is as before, and the
// environment is unusable in this process. The next writer begins at the
// ID the failed one began with.
func TestSplitFreelistFailedFirstMetaWrite(t *testing.T) {
	c := splitLayout{format.V10, 1024}
	dir := t.TempDir()
	env := openSplit(t, dir, c, true, 0)
	n := sBig(env)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	oldID := lastTxnID(t, env)
	w := beginW(t, env)
	sDelete(t, w, 0, count)
	tid := w.ID()
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatal(ended, err)
	}
	if w.ID() <= tid {
		t.Fatal("no split")
	}
	env.FailNextMetaSync(syscall.EIO)
	if err := w.Commit(); err == nil {
		t.Fatal("the commit succeeded")
	}
	if _, err := env.BeginTxn(nil, format.ReadOnly); err != format.Panic {
		t.Fatal(err)
	}
	env.Close()
	env = openSplit(t, dir, c, true, 0)
	if got := lastTxnID(t, env); got != oldID {
		t.Fatal(got, oldID)
	}
	r := beginR(t, env)
	if !bytes.Equal(getValue(t, r, 0), sValue(0, 1, n)) {
		t.Fatal("a value changed")
	}
	r.Abort()
	w = beginW(t, env)
	if w.ID() != tid {
		t.Fatal(w.ID(), tid)
	}
	w.Abort()
	checkPages(t, env)
}

// TestSplitFreelistFailedSecondMetaWriteThatDidNotLand: the second meta
// write fails and the page did not reach the file (the hook puts the old
// page back): the commit stands under the first txnid, which stays
// published, and returns success. The environment is unusable in this
// process. A reopened environment finds the commit, and the next commit
// takes the txnid the prepare reported.
func TestSplitFreelistFailedSecondMetaWriteThatDidNotLand(t *testing.T) {
	c := splitLayout{format.V10, 1024}
	dir := t.TempDir()
	env := openSplit(t, dir, c, true, 0)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	oldID := lastTxnID(t, env)
	ps := env.pageSize
	oldPage := int(oldID & 1)
	before := bytes.Clone(filePages(t, dir, ps, 2)[oldPage*ps : (oldPage+1)*ps])
	// After the first write: the second fails, and the disk "loses" it.
	env.AfterNextMetaWrite(func() {
		env.FailNextMetaSync(syscall.EIO)
		env.AfterNextMetaWrite(func() { writeFilePage(t, dir, ps, oldPage, before) })
	})
	tid, f := deletePrepared(t, env, 0, count)
	if got := lastTxnID(t, env); got != f-1 {
		t.Fatalf("published %d, want %d", got, f-1)
	}
	pair := func(env *Env) [2]uint64 {
		m := fileMetas(t, env, dir)
		return [2]uint64{m[oldPage].TxnID, m[oldPage^1].TxnID}
	}
	if got := pair(env); got != [2]uint64{oldID, f - 1} {
		t.Fatal(got)
	}
	if _, err := env.BeginTxn(nil, 0); err != format.Panic {
		t.Fatal(err)
	}
	env.Close()
	again := openSplit(t, dir, c, true, 0)
	if got := lastTxnID(t, again); got != f-1 {
		t.Fatal(got, f-1)
	}
	checkSplit(t, again, tid, f)
	w := beginW(t, again)
	if w.ID() != f {
		t.Fatal(w.ID(), f)
	}
	must(t, w.Put(MainDBI, sKey(0), sValue(0, 2, sBig(again)), 0))
	must(t, w.Commit())
	if got := pair(again); got != [2]uint64{f, f - 1} {
		t.Fatal(got)
	}
	checkPages(t, again)
}

// TestSplitFreelistFailedSecondMetaWriteKeepsTheCommit: the second meta
// write fails (the sync after it, injected): the commit stands, returns
// success, and the environment is unusable in this process. Here the page
// did reach the file, so the second txnid is published after all; a
// reopened environment finds the pair complete.
func TestSplitFreelistFailedSecondMetaWriteKeepsTheCommit(t *testing.T) {
	c := splitLayout{format.V10, 1024}
	dir := t.TempDir()
	env := openSplit(t, dir, c, true, 0)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	// The first meta write succeeds; the hook then makes the next one (the
	// duplicate's) fail.
	env.AfterNextMetaWrite(func() { env.FailNextMetaSync(syscall.EIO) })
	tid, f := deletePrepared(t, env, 0, count)
	// The commit returned success; the environment is unusable in this
	// process, for writing and reading, until it is opened again.
	for _, flags := range []uint32{0, format.ReadOnly} {
		if _, err := env.BeginTxn(nil, flags); err != format.Panic {
			t.Fatal(flags, err)
		}
	}
	env.Close()
	again := openSplit(t, dir, c, false, 0)
	checkSplit(t, again, tid, f)
	checkPair(t, again, dir, tid, f)
	w := beginW(t, again)
	if w.ID() != f+1 {
		t.Fatal(w.ID(), f+1)
	}
	w.Abort()
	checkPages(t, again)
}

// splitHelperEnv names the directory of the helper process of the NoLock
// tests (TestSplitFreelistHelper).
const splitHelperEnv = "LMDB_SPLIT_FREELIST_HELPER"

// nolockSplit is the layout and flags of the NoLock tests.
var nolockSplit = splitLayout{format.V10, 1024}

// helperSplit runs the helper process on dir: it deletes every value in
// one split commit, without a lock file. It returns the ID it published.
func helperSplit(t *testing.T, dir string) uint64 {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSplitFreelistHelper$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), splitHelperEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "helper: split "); ok {
			f, err := strconv.ParseUint(v, 10, 64)
			must(t, err)
			return f
		}
	}
	t.Fatalf("helper: no ID in\n%s", out)
	return 0
}

// TestSplitFreelistHelper is the helper process of the NoLock tests; it
// does nothing unless splitHelperEnv is set.
func TestSplitFreelistHelper(t *testing.T) {
	dir := os.Getenv(splitHelperEnv)
	if dir == "" {
		t.Skip("the helper process of the NoLock tests")
	}
	env := openSplit(t, dir, nolockSplit, true, format.NoLock)
	keys := scan(t, env, MainDBI)
	w := beginW(t, env)
	for _, kv := range keys {
		must(t, w.Del(MainDBI, []byte(kv[0]), nil))
	}
	tid := w.ID()
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatal(ended, err)
	}
	f := w.ID()
	if f <= tid {
		t.Fatal("no split")
	}
	must(t, w.Commit())
	fmt.Printf("helper: split %d\n", f)
}

// TestSplitFreelistNoLockStaleReader: another process did the split
// commit, which this process does not learn of (no lock file), so a reader
// here still starts from the txnid it last saw. Its meta page now holds
// the split commit's snapshot, not the one its txnid names, and a writer
// of this process, which reads the file's newest meta page, reuses the old
// snapshot's pages meanwhile. The reader sees intact data (the committed
// state) throughout. With a single meta write it would read the old
// snapshot while the writer overwrote it.
func TestSplitFreelistNoLockStaleReader(t *testing.T) {
	dir := t.TempDir()
	env := openSplit(t, dir, nolockSplit, true, format.NoLock)
	n := sBig(env)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	oldID := lastTxnID(t, env)
	f := helperSplit(t, dir)

	w := beginW(t, env)
	if w.ID() != f+1 {
		t.Fatalf("the writer begins at %d, not after the file's newest commit %d", w.ID(), f)
	}
	for i := uint32(0); i < count; i++ {
		must(t, w.Put(MainDBI, sKey(i), sValue(i, 2, n), 0))
	}
	r := beginR(t, env)
	if r.ID() != oldID && r.ID() != f {
		t.Fatal(r.ID())
	}
	// The committed state (the values deleted), never the old snapshot.
	for i := uint32(0); i < count; i++ {
		if getValue(t, r, i) != nil {
			t.Fatal("the reader found a deleted value")
		}
	}
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatal(ended, err)
	}
	for i := uint32(0); i < count; i++ {
		if getValue(t, r, i) != nil {
			t.Fatalf("value %d appeared", i)
		}
	}
	w.Abort()
	r.Abort()
	checkPages(t, env)
}

// TestSplitFreelistNoLockAfterAHalfWrittenPair: NoLock after another
// process's split commit stopped between its two meta writes: the old
// snapshot is still on the meta page that this process's last-seen txnid
// names, and a writer of this process reuses its pages. The writer names
// the newest snapshot in the process's shared state at its begin (rlmdb
// 9a9aef5), so a reader that starts meanwhile takes that one and sees
// intact data.
func TestSplitFreelistNoLockAfterAHalfWrittenPair(t *testing.T) {
	dir := t.TempDir()
	env := openSplit(t, dir, nolockSplit, true, format.NoLock)
	n := sBig(env)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	oldID := lastTxnID(t, env)
	ps := env.pageSize
	oldPage := int(oldID & 1)
	before := bytes.Clone(filePages(t, dir, ps, 2)[oldPage*ps : (oldPage+1)*ps])
	f := helperSplit(t, dir)
	// The other process died between its two meta writes.
	writeBehind(t, env, filepath.Join(dir, "data.mdb"), before, int64(oldPage*ps))

	w := beginW(t, env)
	if w.ID() != f {
		t.Fatalf("the writer begins at %d, not after the file's newest commit %d", w.ID(), f-1)
	}
	for i := uint32(0); i < count; i++ {
		must(t, w.Put(MainDBI, sKey(i), sValue(i, 2, n), 0))
	}
	r := beginR(t, env)
	if r.ID() != f-1 {
		t.Fatalf("the reader takes %d, not the newest snapshot %d", r.ID(), f-1)
	}
	for i := uint32(0); i < count; i++ {
		if getValue(t, r, i) != nil {
			t.Fatal("the reader found a deleted value")
		}
	}
	if ended, err := w.Prepare(); ended || err != nil {
		t.Fatal(ended, err)
	}
	for i := uint32(0); i < count; i++ {
		if getValue(t, r, i) != nil {
			t.Fatalf("value %d appeared", i)
		}
	}
	w.Abort()
	r.Abort()
	checkPages(t, env)
}

func TestSplitFreelistWithoutALockFile(t *testing.T) {
	dir := t.TempDir()
	c := splitLayout{format.V10, 512}
	env := openSplit(t, dir, c, true, format.NoLock)
	other := openSplit(t, dir, c, true, format.NoLock)
	count := sValuesFor(env, 3.5)
	sFill(t, env, 0, count, 1)
	tid, f := deletePrepared(t, env, 0, count)
	checkSplit(t, env, tid, f)
	for _, e := range []*Env{env, other} {
		r := beginR(t, e)
		if r.ID() != f || getValue(t, r, 0) != nil {
			t.Fatal(r.ID(), f)
		}
		r.Abort()
		w := beginW(t, e)
		if w.ID() != f+1 {
			t.Fatal(w.ID(), f+1)
		}
		w.Abort()
	}
	checkPages(t, env)
}

func TestSplitFreelistWithNoMetaSync(t *testing.T) {
	dir := t.TempDir()
	c := splitLayout{format.V09, 0}
	// NoMetaSync without NoSync: the meta pages go through the plain
	// descriptor, but a split commit's through the synchronous one.
	env := openSplit(t, dir, c, true, format.NoMetaSync)
	count := sValuesFor(env, 2.5)
	sFill(t, env, 0, count, 1)
	tid, f := deletePrepared(t, env, 0, count)
	checkSplit(t, env, tid, f)
	env.Close()
	env = openSplit(t, dir, c, true, format.NoMetaSync)
	if got := lastTxnID(t, env); got != f {
		t.Fatal(got, f)
	}
	checkPages(t, env)
}

// splitmix64 is the generator of rlmdb's test data sets.
func splitmix64(state *uint64) uint64 {
	*state += 0x9e3779b97f4a7c15
	z := *state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// TestSplitFreelistChurn: many transactions that free and reclaim pages at
// once, with readers that pin snapshots across some of them; every page
// accounted for after each commit, and every reader's data (and the bytes
// of the pages it reads) intact. rlmdb's churn and split_free_pages_audit.
func TestSplitFreelistChurn(t *testing.T) {
	type pinned struct {
		r     *Txn
		model map[uint32][]byte
	}
	for _, ps := range []int{256, 1024} {
		env := openSplit(t, t.TempDir(), splitLayout{format.V10, ps}, true, 0)
		state := uint64(0x5eed)
		model := map[uint32][]byte{}
		var readers []pinned
		splits := 0
		for round := uint32(0); round < 60; round++ {
			w := beginW(t, env)
			tid := w.ID()
			n := 1 + splitmix64(&state)%400
			for range n {
				r := splitmix64(&state)
				k := uint32(r % 600)
				if _, ok := model[k]; ok && r&(1<<40) != 0 {
					must(t, w.Del(MainDBI, sKey(k), nil))
					delete(model, k)
				} else {
					v := sValue(k, byte(round), 8+int(r>>20)%(3*ps))
					must(t, w.Put(MainDBI, sKey(k), v, 0))
					model[k] = v
				}
			}
			if round%7 == 3 {
				// A big delete: half of what there is.
				keys := make([]uint32, 0, len(model))
				for k := range model {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for i := 0; i < len(keys); i += 2 {
					must(t, w.Del(MainDBI, sKey(keys[i]), nil))
					delete(model, keys[i])
				}
			}
			if ended, err := w.Prepare(); ended || err != nil {
				t.Fatal(ended, err)
			}
			f := w.ID()
			must(t, w.Commit())
			if f != tid {
				splits++
				checkSplit(t, env, tid, f)
			}
			checkPages(t, env)
			if round%5 == 0 {
				readers = append(readers, pinned{beginR(t, env), maps.Clone(model)})
			}
			if len(readers) > 3 {
				checkReader(t, readers[0].r, readers[0].model)
				readers[0].r.Abort()
				readers = readers[1:]
			}
		}
		for _, p := range readers {
			checkReader(t, p.r, p.model)
			p.r.Abort()
		}
		if splits < 5 {
			t.Fatalf("page size %d: only %d split commits", ps, splits)
		}
		env.Close()
	}
}

// checkReader checks that the reader r sees exactly model.
func checkReader(t *testing.T, r *Txn, model map[uint32][]byte) {
	t.Helper()
	c, err := r.OpenCursor(MainDBI)
	must(t, err)
	defer c.Close()
	got := 0
	for {
		k, v, err := c.Get(nil, nil, format.Next)
		if err == format.NotFound {
			break
		}
		must(t, err)
		got++
		if want, ok := model[binary.BigEndian.Uint32(k)]; !ok || !bytes.Equal(v, want) {
			t.Fatal("a reader's snapshot changed")
		}
	}
	if got != len(model) {
		t.Fatal("a reader's snapshot changed")
	}
}

// TestMaySplit: a split leaves the writer after the commit splitIDMargin
// below the end of the txnid range.
func TestMaySplit(t *testing.T) {
	for _, c := range []struct {
		txnid uint64
		n     int
		want  bool
	}{
		{1, 2, true},
		{1 << 62, 1 << 20, true},
		{math.MaxUint64 - 3 - 1 - splitIDMargin, 2, true},
		{math.MaxUint64 - 3 - 1 - splitIDMargin + 1, 2, false},
		{math.MaxUint64 - 3 - 1 - splitIDMargin, 3, true},
		{math.MaxUint64 - 3 - 1 - splitIDMargin, 4, false},
		{1 << 63, math.MaxInt, false},
	} {
		if got := maySplit(c.txnid, c.n); got != c.want {
			t.Errorf("maySplit(%d, %d) = %v", c.txnid, c.n, got)
		}
	}
}
