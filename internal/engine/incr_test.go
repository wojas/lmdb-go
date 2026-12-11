package engine

// Incremental backups of LMDB 1.0 environments (incr.go; rlmdb's
// tests/incr_dump.rs): a chain of dumps turns an old copy, or an empty
// environment, into the source byte for byte at every page size; free
// pages that C's walk takes for pages, which are no records here, and
// every page of the snapshot in the dump (rlmdb KNOWN_C_BUGS.md row 72);
// malformed input to the load (row 66); what the load needs (the
// environment to itself) and leaves (the loaded snapshot current, row 65).
//
// That the bytes are C 1.0's, and that C 1.0 and this port load each
// other's dumps, is checked across processes in tests/engine
// (incr10_test.go); the load next to C processes in tests/lockfile.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// incrOpen opens a 1.0 environment of ps-byte pages at dir (which must
// exist), with the in-memory stand-in for the lock file unless flags has
// NoLock.
func incrOpen(t testing.TB, dir string, ps int, flags uint32) *Env {
	t.Helper()
	opts := Options{Format: format.V10, PageSize: ps, MaxDBs: 8, MapSize: 64 << 20, Flags: flags | format.NoSync}
	if flags&format.NoLock == 0 {
		opts.OpenLock = OpenMemLock
	}
	env, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.Close() })
	return env
}

// incrReopen opens an existing 1.0 environment with the map size of its
// file.
func incrReopen(t testing.TB, dir string, flags uint32) *Env {
	t.Helper()
	opts := Options{MaxDBs: 8, Flags: flags}
	if flags&format.NoLock == 0 {
		opts.OpenLock = OpenMemLock
	}
	env, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.Close() })
	return env
}

func incrMkdir(t testing.TB, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func dataOf(t testing.TB, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// samePages reports whether two data files hold the same pages: the same
// bytes as far as both go, and only zeros past the shorter one's end. On
// Windows a 1.0 writer grows the file by whole OS pages as it takes pages
// from the end of the map, so with pages smaller than the OS's a source
// can end in zeros past its last page, which no dump holds.
func samePages(a, b []byte) bool {
	n := min(len(a), len(b))
	if !bytes.Equal(a[:n], b[:n]) {
		return false
	}
	for _, x := range append(a[n:len(a):len(a)], b[n:]...) {
		if x != 0 {
			return false
		}
	}
	return true
}

func lastTxnID(t testing.TB, env *Env) uint64 {
	t.Helper()
	in, err := env.Info()
	if err != nil {
		t.Fatal(err)
	}
	return in.LastTxnID
}

func incrDump(t testing.TB, env *Env, txnid uint64) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := env.IncrDumpTo(&b, txnid); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// incrRecord is a page record of a dump: mp_pgno, mp_txnid and pages.
type incrRecord struct{ pgno, txnid, pages uint64 }

// incrRecords are the page records of a dump of ps-byte pages, stepping
// over overflow runs as the load does.
func incrRecords(t testing.TB, dump []byte, ps int) []incrRecord {
	t.Helper()
	l := format.LayoutV10
	var out []incrRecord
	off := 0
	for off < len(dump) {
		pgno, _ := format.Get64(dump, off)
		txnid, _ := format.Get64(dump, off+8)
		flags, _ := format.Get16(dump, off+l.FlagsOffset())
		pages := uint64(1)
		if flags&format.POverflow != 0 {
			n, _ := format.Get32(dump, off+l.PagesOffset())
			pages = uint64(n)
		}
		out = append(out, incrRecord{pgno, txnid, pages})
		off += int(max(pages, 1)) * ps
	}
	if off != len(dump) {
		t.Fatalf("the dump ends inside a record")
	}
	return out
}

// assertSane: the dump's data pages come in file order, none beginning
// inside a record before it: no stale header made a record overlap (row
// 72).
func assertSane(t testing.TB, dump []byte, ps int) {
	t.Helper()
	next := uint64(2)
	for _, r := range incrRecords(t, dump, ps) {
		if r.pgno < 2 {
			continue
		}
		if r.pgno < next {
			t.Fatalf("page %d after page %d", r.pgno, next-1)
		}
		next = r.pgno + r.pages
	}
}

// incrRng is a small deterministic generator (rlmdb's Rng).
type incrRng uint64

func (r *incrRng) next(n uint64) uint64 {
	*r = *r*6364136223846793005 + 1442695040888963407
	return (uint64(*r) >> 33) % n
}

// incrDBs are the databases of incrWork.
type incrDBs struct{ main, dup, fix DBI }

func incrCreateDBs(t testing.TB, env *Env) incrDBs {
	t.Helper()
	txn, err := env.BeginTxn(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := txn.OpenDBI([]byte("dup"), format.Create|format.DupSort)
	if err != nil {
		t.Fatal(err)
	}
	fix, err := txn.OpenDBI([]byte("fix"), format.Create|format.DupSort|format.DupFixed)
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	return incrDBs{MainDBI, dup, fix}
}

// incrWork runs txns small write transactions of puts, updates and
// deletes in three databases, with values that fit their pages and, now
// and then, a value on overflow pages under a new key. Nothing frees an
// overflow run: the big values are never overwritten or deleted, and
// transactions free few enough pages that the free list keeps its records
// on its leaves. The pages of a run freed after the copy change without a
// header of their own, so no dump holds them, and the restored file would
// differ from the source there (on pages its snapshot does not use); with
// C (row 72) the dump would also differ from this port's.
func incrWork(t testing.TB, env *Env, dbs incrDBs, rng *incrRng, txns int) {
	t.Helper()
	ps := uint64(env.PageSize())
	for i := 0; i < txns; i++ {
		txn, err := env.BeginTxn(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for j, n := uint64(0), 1+rng.next(2); j < n; j++ {
			k := rng.next(60)
			key := []byte(fmt.Sprintf("k%03d", k))
			var err error
			switch rng.next(10) {
			case 0, 1, 2, 3:
				err = txn.Put(dbs.main, key, bytes.Repeat([]byte{'a' + byte(k%26)}, 1+int(rng.next(30))), 0)
			case 4:
				err = txn.Del(dbs.main, key, nil)
			case 5, 6:
				err = txn.Put(dbs.dup, key, []byte(fmt.Sprintf("d%04d", rng.next(40))), 0)
			case 7:
				err = txn.Del(dbs.dup, key, []byte(fmt.Sprintf("d%04d", rng.next(40))))
			case 8:
				v := rng.next(1 << 20)
				err = txn.Put(dbs.fix, key, []byte{byte(v >> 56), byte(v >> 48), byte(v >> 40), byte(v >> 32), byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}, 0)
			default:
				// A new key with a value of a few pages, kept for good.
				big := []byte(fmt.Sprintf("big%06d", rng.next(1_000_000)))
				err = txn.Put(dbs.main, big, bytes.Repeat([]byte{'z'}, int(ps*(1+rng.next(3)))), format.NoOverwrite)
				if err == format.KeyExist {
					err = nil
				}
			}
			if err != nil && err != format.NotFound {
				t.Fatal(err)
			}
		}
		if err := txn.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

// incrCopy is a plain copy of env's data file into the new directory
// dir/name.
func incrCopy(t testing.TB, env *Env, dir, name string) string {
	t.Helper()
	dst := incrMkdir(t, dir, name)
	if err := env.Copy(dst, 0); err != nil {
		t.Fatal(err)
	}
	return dst
}

// incrCopyFile copies the data file of from into the new directory
// dir/name.
func incrCopyFile(t testing.TB, from, dir, name string) string {
	t.Helper()
	dst := incrMkdir(t, dir, name)
	if err := os.WriteFile(filepath.Join(dst, "data.mdb"), dataOf(t, from), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

func incrLoad(env *Env, dump []byte) error {
	return env.IncrLoadFrom(bytes.NewReader(dump))
}

// incrLoadChain loads the dumps into the environment at dir, in order.
func incrLoadChain(t testing.TB, dir string, dumps ...[]byte) {
	t.Helper()
	env := incrReopen(t, dir, 0)
	for _, d := range dumps {
		if err := incrLoad(env, d); err != nil {
			t.Fatal(err)
		}
	}
	env.Close()
}

func wantErr(t testing.TB, err, want error) {
	t.Helper()
	if err != want {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestIncrChainsRestoreTheSource(t *testing.T) {
	for _, ps := range []int{256, 1024, 4096, 65536} {
		t.Run(fmt.Sprint(ps), func(t *testing.T) {
			dir := t.TempDir()
			srcPath := incrMkdir(t, dir, "src")
			src := incrOpen(t, srcPath, ps, 0)
			dbs := incrCreateDBs(t, src)
			rng := incrRng(ps)
			incrWork(t, src, dbs, &rng, 40)

			// A base copy and a full dump at t0, then two increments.
			base := incrCopy(t, src, dir, "base")
			t0 := lastTxnID(t, src)
			full := incrDump(t, src, 0)
			incrWork(t, src, dbs, &rng, 40)
			d1 := incrDump(t, src, t0)
			t1 := lastTxnID(t, src)
			incrWork(t, src, dbs, &rng, 40)
			d2 := incrDump(t, src, t1)
			t2 := lastTxnID(t, src)
			for _, d := range [][]byte{full, d1, d2} {
				assertSane(t, d, ps)
			}
			// Every dump starts with the meta pages that changed: both, here.
			if r := incrRecords(t, d2, ps); r[0].pgno != 0 || r[1].pgno != 1 {
				t.Fatalf("records %v", r[:2])
			}
			// Nothing changed since t2.
			if d := incrDump(t, src, t2); len(d) != 0 {
				t.Fatalf("dump since t2: %d bytes", len(d))
			}
			src.Close()

			// The copy at t0 plus the increments.
			incrLoadChain(t, base, d1, d2)
			if !samePages(dataOf(t, base), dataOf(t, srcPath)) {
				t.Fatal("copy: the restored file differs")
			}

			// An empty environment plus the full dump and the increments.
			empty := incrMkdir(t, dir, "empty")
			e := incrOpen(t, empty, ps, 0)
			e.Close()
			incrLoadChain(t, empty, full, d1, d2)
			if !samePages(dataOf(t, empty), dataOf(t, srcPath)) {
				t.Fatal("full: the restored file differs")
			}

			// The restored environment opens and reads as the source.
			env := incrReopen(t, empty, 0)
			txn, err := env.BeginTxn(nil, format.ReadOnly)
			if err != nil {
				t.Fatal(err)
			}
			defer txn.Abort()
			if txn.ID() != t2 {
				t.Fatalf("txnid %d, want %d", txn.ID(), t2)
			}
			dup, err := txn.OpenDBI([]byte("dup"), 0)
			if err != nil {
				t.Fatal(err)
			}
			if st, err := txn.Stat(dup); err != nil || st.Entries == 0 {
				t.Fatal(st, err)
			}
			mustAudit(t, env)
		})
	}
}

func TestIncrDumpWritesANewFile(t *testing.T) {
	dir := t.TempDir()
	env := incrOpen(t, dir, 4096, 0)
	dbs := incrCreateDBs(t, env)
	rng := incrRng(7)
	incrWork(t, env, dbs, &rng, 10)
	out := filepath.Join(dir, "dump.1")
	if err := env.IncrDump(out, 1); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, incrDump(t, env, 1)) {
		t.Fatal("IncrDump and IncrDumpTo differ")
	}
	// The file must not exist; with NoSubdir or without, the path is the
	// file.
	exists := error(syscall.EEXIST)
	if runtime.GOOS == "windows" {
		exists = syscall.Errno(80) // ERROR_FILE_EXISTS
	}
	flags := env.Flags()
	wantErr(t, env.IncrDump(out, 1), exists)
	if env.Flags() != flags || flags&format.NoSubdir != 0 {
		t.Fatalf("flags %#x, before %#x", env.Flags(), flags)
	}
}

func TestIncrV09NotSupported(t *testing.T) {
	env, dir := openTest(t, format.V09, Options{})
	txn, err := env.BeginTxn(nil, 0)
	must(t, err)
	must(t, txn.Put(MainDBI, []byte("k"), []byte("v"), 0))
	must(t, txn.Commit())
	before := dataOf(t, dir)
	wantErr(t, env.IncrDumpTo(io.Discard, 0), syscall.ENOTSUP)
	out := filepath.Join(dir, "dump")
	wantErr(t, env.IncrDump(out, 0), syscall.ENOTSUP)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("the dump file: %v", err)
	}
	wantErr(t, env.IncrDumpFD(^uintptr(0), 0), syscall.ENOTSUP)
	wantErr(t, incrLoad(env, before), syscall.ENOTSUP)
	wantErr(t, env.IncrLoadFD(^uintptr(0)), syscall.ENOTSUP)
	if !bytes.Equal(dataOf(t, dir), before) {
		t.Fatal("the file changed")
	}
}

// incrFreedRun is an environment in dir/src whose first overflow run (a
// value of fill bytes in the named database "big", txn 1) is freed (txn 2)
// and partly reused by four small transactions, as tests/engine builds it
// with C; and a plain copy of it after txn 1 in dir/base.
func incrFreedRun(t *testing.T, dir string, fill byte) (*Env, string) {
	src := incrMkdir(t, dir, "src")
	env := incrOpen(t, src, 4096, 0)
	txn, err := env.BeginTxn(nil, 0)
	must(t, err)
	big, err := txn.OpenDBI([]byte("big"), format.Create)
	must(t, err)
	must(t, txn.Put(big, []byte("bigkey"), bytes.Repeat([]byte{fill}, 100_000), 0))
	must(t, txn.Commit())
	base := incrCopy(t, env, dir, "base")
	txn, err = env.BeginTxn(nil, 0)
	must(t, err)
	must(t, txn.Drop(big, true))
	must(t, txn.Commit())
	for i := 0; i < 4; i++ {
		txn, err := env.BeginTxn(nil, 0)
		must(t, err)
		must(t, txn.Put(MainDBI, []byte(fmt.Sprintf("k%d", i)), []byte("v"), 0))
		must(t, txn.Commit())
	}
	return env, base
}

// TestIncrStaleOverflowPagesAreNotRecords (row 72): after an overflow run
// is freed and its first pages reused, C's walk takes the rest of the old
// value for headers (records of page 0x6161616161616161 with 'a's; with
// 'e's, which set P_OVERFLOW in the bytes taken for the flags, a "run"
// past the file and EFAULT). Here those pages name no page of their own
// position: no record. The reused pages, which hold their own headers, are
// dumped, and the dump restores the source.
func TestIncrStaleOverflowPagesAreNotRecords(t *testing.T) {
	for _, fill := range []byte("ae") {
		t.Run(string(fill), func(t *testing.T) {
			dir := t.TempDir()
			env, base := incrFreedRun(t, dir, fill)
			d := incrDump(t, env, 1)
			in, err := env.Info()
			must(t, err)
			recs := incrRecords(t, d, 4096)
			data := 0
			for _, r := range recs {
				if r.pgno > in.LastPgno {
					t.Fatalf("record past the snapshot: %v", recs)
				}
				if r.pgno >= 2 {
					data++
				}
			}
			// The pages the four commits and the drop wrote.
			if data < 5 {
				t.Fatalf("records %v", recs)
			}
			assertSane(t, d, 4096)
			env.Close()
			incrLoadChain(t, base, d)
			if !samePages(dataOf(t, base), dataOf(t, filepath.Join(dir, "src"))) {
				t.Fatal("the restored file differs")
			}
		})
	}
}

// incrFreePages are the page numbers in the free list of env's newest
// snapshot.
func incrFreePages(t testing.TB, env *Env) map[uint64]bool {
	t.Helper()
	txn, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	defer txn.Abort()
	c, err := txn.OpenCursor(FreeDBI)
	must(t, err)
	free := map[uint64]bool{}
	for {
		_, v, err := c.Get(nil, nil, format.Next)
		if err == format.NotFound {
			break
		}
		must(t, err)
		n, _ := format.Get64(v, 0)
		for i := uint64(1); i <= n; i++ {
			p, _ := format.Get64(v, int(8*i))
			free[p] = true
		}
	}
	return free
}

// incrLiveRun is a source with free pages below a live overflow run
// written after its base copy. Txn 1 fills a database, txn 2 drops it (its
// pages become free), two small commits make them reusable, the copy
// follows, then a value of 64 pages, which no free range holds, goes to
// the end of the file.
type incrLiveRun struct {
	src, base             string
	baseTxnID             uint64
	head, pages, free, nx uint64
}

func incrMakeLiveRun(t *testing.T, dir string) incrLiveRun {
	src := incrMkdir(t, dir, "src")
	env := incrOpen(t, src, 4096, 0)
	txn, err := env.BeginTxn(nil, 0)
	must(t, err)
	low, err := txn.OpenDBI([]byte("low"), format.Create)
	must(t, err)
	for i := uint32(0); i < 400; i++ {
		must(t, txn.Put(low, []byte{byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i)}, bytes.Repeat([]byte{7}, 100), 0))
	}
	must(t, txn.Commit())
	txn, err = env.BeginTxn(nil, 0)
	must(t, err)
	must(t, txn.Drop(low, true))
	must(t, txn.Commit())
	for i := byte(0); i < 2; i++ {
		txn, err := env.BeginTxn(nil, 0)
		must(t, err)
		must(t, txn.Put(MainDBI, []byte{i}, []byte("v"), 0))
		must(t, txn.Commit())
	}
	base := incrCopy(t, env, dir, "base")
	baseTxnID := lastTxnID(t, env)
	txn, err = env.BeginTxn(nil, 0)
	must(t, err)
	must(t, txn.Put(MainDBI, []byte("big"), bytes.Repeat([]byte{'z'}, 64*4096-100), 0))
	must(t, txn.Commit())
	in, err := env.Info()
	must(t, err)
	next := in.LastPgno + 1
	free := incrFreePages(t, env)
	env.Close()
	file := dataOf(t, src)
	l := format.LayoutV10
	var head, pages uint64
	for p := uint64(2); p < next && head == 0; p++ {
		o := int(p) * 4096
		pgno, _ := format.Get64(file, o)
		txnid, _ := format.Get64(file, o+8)
		flags, _ := format.Get16(file, o+l.FlagsOffset())
		n, _ := format.Get32(file, o+l.PagesOffset())
		if !free[p] && pgno == p && flags&format.POverflow != 0 && txnid > baseTxnID {
			head, pages = p, uint64(n)
		}
	}
	if head == 0 || pages < 64 {
		t.Fatalf("no live overflow run written after the copy (%d, %d)", head, pages)
	}
	var below uint64
	for p := range free {
		if p < head && p > below {
			below = p
		}
	}
	if below == 0 {
		t.Fatal("no free page below the run")
	}
	return incrLiveRun{src, base, baseTxnID, head, pages, below, next}
}

// incrHeader is a page header of 1.0: mp_pgno, mp_txnid, flags and
// mp_pages.
func incrHeader(pgno, txnid uint64, flags uint16, pages uint32) []byte {
	h := make([]byte, 24)
	format.Put64(h, 0, pgno)
	format.Put64(h, 8, txnid)
	format.Put16(h, 18, flags)
	format.Put32(h, 20, pages)
	return h
}

// TestIncrEveryPageOfTheSnapshotIsDumped: free pages that hold headers
// C's walk follows (crafted here as they arise from freed and reused
// runs): every page of the snapshot written since the copy is still
// dumped, and the dump restores the source.
//
//   - A stale overflow header in the range whose run covers the head of a
//     live run that goes on past it: both runs are dumped (the live one
//     overlapping), not just the bytes up to the stale run's end.
//   - A stale overflow header older than the copy over the live run: not a
//     record, and the walk goes on page by page (C steps over the live run
//     and leaves it out).
//   - A stale header whose run ends past the snapshot, one of 0 pages (C:
//     EFAULT, an endless loop), and a page from a transaction after the
//     snapshot (a free page a writer rewrote): no record.
//
// Where the crafted page itself is no record, the restored file lacks it
// (it is free in the snapshot).
func TestIncrEveryPageOfTheSnapshotIsDumped(t *testing.T) {
	dir := t.TempDir()
	run := incrMakeLiveRun(t, dir)
	snapshot := run.baseTxnID + 1
	f, h, n := run.free, run.head, run.pages
	cases := []struct {
		name   string
		hdr    []byte
		record bool
	}{
		{"covers-head", incrHeader(f, snapshot, format.POverflow, uint32(h-f+1)), true},
		{"old-over-run", incrHeader(f, 1, format.POverflow, uint32(h+n-f)), false},
		{"past-end", incrHeader(f, snapshot, format.POverflow, uint32(run.nx-f+5)), false},
		{"empty-run", incrHeader(f, snapshot, format.POverflow, 0), false},
		{"future", incrHeader(f, snapshot+3, format.PLeaf, 0), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			file := dataOf(t, run.src)
			copy(file[f*4096:], c.hdr)
			src := incrMkdir(t, dir, c.name)
			must(t, os.WriteFile(filepath.Join(src, "data.mdb"), file, 0o644))
			env := incrReopen(t, src, 0)
			if got := lastTxnID(t, env); got != snapshot {
				t.Fatalf("txnid %d, want %d", got, snapshot)
			}
			d := incrDump(t, env, run.baseTxnID)
			env.Close()
			recs := incrRecords(t, d, 4096)
			hasF := slices.ContainsFunc(recs, func(r incrRecord) bool { return r.pgno == f })
			if hasF != c.record {
				t.Fatalf("record of page %d: %v, want %v (%v)", f, hasF, c.record, recs)
			}
			if !slices.Contains(recs, incrRecord{h, snapshot, n}) {
				t.Fatalf("the live run is not dumped: %v", recs)
			}
			restored := incrCopyFile(t, run.base, dir, c.name+"-restored")
			incrLoadChain(t, restored, d)
			got := dataOf(t, restored)
			if !c.record {
				// The crafted page is free in the snapshot: no record.
				for _, b := range [][]byte{got, file} {
					if len(b) >= int(f+1)*4096 {
						clear(b[f*4096 : (f+1)*4096])
					}
				}
			}
			if !samePages(got, file) {
				t.Fatal("the restored file differs")
			}
		})
	}
}

// incrPageRecord is a record of page pgno, or of an overflow run of pages
// pages (pages >= 0).
func incrPageRecord(ps int, pgno uint64, pages int) []byte {
	var r []byte
	if pages >= 0 {
		r = incrHeader(pgno, 9, format.POverflow, uint32(pages))
	} else {
		r = incrHeader(pgno, 9, format.PLeaf, 0)
	}
	n := ps * max(pages, 1)
	return append(r, bytes.Repeat([]byte{0x5a}, n-len(r))...)
}

// failingReader fails with ENXIO after ok bytes of data.
type failingReader struct {
	data []byte
	ok   int
}

func (f *failingReader) Read(b []byte) (int, error) {
	if f.ok == 0 {
		return 0, syscall.Errno(syscall.EIO + 1)
	}
	n := copy(b[:min(len(b), f.ok)], f.data)
	f.data, f.ok = f.data[n:], f.ok-n
	return n, nil
}

// TestIncrLoadRefusesMalformedInput (row 66): the load reports input C
// mishandles, never panics, and leaves the file alone when it fails before
// the first page.
func TestIncrLoadRefusesMalformedInput(t *testing.T) {
	const ps = 1024
	dir := t.TempDir()
	env := incrOpen(t, dir, ps, 0)
	dbs := incrCreateDBs(t, env)
	rng := incrRng(3)
	incrWork(t, env, dbs, &rng, 8)
	before := dataOf(t, dir)
	unchanged := func() {
		t.Helper()
		if !bytes.Equal(dataOf(t, dir), before) {
			t.Fatal("the file changed")
		}
	}

	// Nothing to load.
	must(t, incrLoad(env, nil))
	unchanged()
	// A short header (C: success) and a short page (C: loops for ever).
	page := incrPageRecord(ps, 5, -1)
	wantErr(t, incrLoad(env, page[:10]), syscall.EIO)
	unchanged()
	wantErr(t, incrLoad(env, page[:ps/2]), syscall.EIO)
	unchanged()
	// An overflow header of 0 pages (C: overruns its buffer), a run that
	// starts at a meta page.
	wantErr(t, incrLoad(env, incrPageRecord(ps, 5, 0)), format.Corrupted)
	wantErr(t, incrLoad(env, incrPageRecord(ps, 1, 2)), format.Corrupted)
	// Runs and pages past the map (C: writes them, or fails with EFBIG).
	wantErr(t, incrLoad(env, incrHeader(5, 9, format.POverflow, ^uint32(0))), format.Corrupted)
	for _, pgno := range []uint64{1 << 40, ^uint64(0)/ps + 1, ^uint64(0)} {
		r := append(incrHeader(pgno, 9, format.PLeaf, 0), make([]byte, ps-24)...)
		wantErr(t, incrLoad(env, r), format.Corrupted)
	}
	unchanged()
	// A read error (C: success if in a header).
	wantErr(t, env.IncrLoadFrom(&failingReader{data: page, ok: 10}), syscall.Errno(syscall.EIO+1))
	unchanged()
	// A run cut short writes what came before it, then fails.
	cut := incrPageRecord(ps, 5, 3)[:2*ps]
	wantErr(t, incrLoad(env, cut), syscall.EIO)
	if got := dataOf(t, dir)[5*ps : 6*ps]; !bytes.Equal(got, cut[:ps]) {
		t.Fatal("the run's first page was not written")
	}
}

// incrSourceBaseDump is a source in dir/src after ten commits, its plain
// copy in dir/base and, after ten more, the dump since the copy and the
// source's last txnid.
func incrSourceBaseDump(t *testing.T, dir string, seed incrRng) (src, base string, dump []byte, t0, t1 uint64) {
	src = incrMkdir(t, dir, "src")
	env := incrOpen(t, src, 4096, 0)
	dbs := incrCreateDBs(t, env)
	rng := seed
	incrWork(t, env, dbs, &rng, 10)
	base = incrCopy(t, env, dir, "base")
	t0 = lastTxnID(t, env)
	incrWork(t, env, dbs, &rng, 10)
	dump = incrDump(t, env, t0)
	t1 = lastTxnID(t, env)
	env.Close()
	return src, base, dump, t0, t1
}

// TestIncrLoadNeedsTheEnvironmentToItself: transactions of this process
// make it fail with EBUSY; a reset one may stay and sees the loaded
// snapshot when it renews, as does every later transaction.
func TestIncrLoadNeedsTheEnvironmentToItself(t *testing.T) {
	dir := t.TempDir()
	src, base, d, _, t1 := incrSourceBaseDump(t, dir, 11)
	env := incrReopen(t, base, 0)
	// A read transaction of this handle.
	txn, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	wantErr(t, incrLoad(env, d), syscall.EBUSY)
	// A write transaction, of another goroutine.
	begun, end := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		w, err := env.BeginTxn(nil, 0)
		if err != nil {
			t.Error(err)
			close(begun)
			return
		}
		close(begun)
		<-end
		w.Abort()
	}()
	<-begun
	wantErr(t, incrLoad(env, d), syscall.EBUSY)
	close(end)
	wg.Wait()
	// A reset one stays and renews on the loaded snapshot.
	txn.Reset()
	if bytes.Equal(dataOf(t, base), dataOf(t, src)) {
		t.Fatal("the copy is the source already")
	}
	must(t, incrLoad(env, d))
	if !samePages(dataOf(t, base), dataOf(t, src)) {
		t.Fatal("the restored file differs")
	}
	must(t, txn.Renew())
	if txn.ID() != t1 {
		t.Fatalf("renewed at %d, want %d", txn.ID(), t1)
	}
	txn.Abort()
	r, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	if r.ID() != t1 {
		t.Fatalf("read at %d, want %d", r.ID(), t1)
	}
	r.Abort()
	// A write transaction builds on it.
	w, err := env.BeginTxn(nil, 0)
	must(t, err)
	if w.ID() != t1+1 {
		t.Fatalf("write txn %d, want %d", w.ID(), t1+1)
	}
	must(t, w.Put(MainDBI, []byte("after"), []byte("load"), 0))
	must(t, w.Commit())
	if got := lastTxnID(t, env); got != t1+1 {
		t.Fatalf("last txnid %d, want %d", got, t1+1)
	}
	mustAudit(t, env)
}

// TestIncrLoadWithoutALockFileOtherHandlesCount: without a lock file,
// every handle of the file in this process counts: a read transaction of
// another handle makes the load fail, and so does a write transaction of
// another handle; a reset one does not (it waits at Renew; rlmdb refuses
// the load, see loadGate), and once the load is done the other handle
// sees the loaded snapshot.
func TestIncrLoadWithoutALockFileOtherHandlesCount(t *testing.T) {
	dir := t.TempDir()
	src, base, d, t0, t1 := incrSourceBaseDump(t, dir, 21)
	a := incrReopen(t, base, format.NoLock)
	b := incrReopen(t, base, format.NoLock)
	txn, err := b.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	if txn.ID() != t0 {
		t.Fatalf("read at %d, want %d", txn.ID(), t0)
	}
	wantErr(t, incrLoad(a, d), syscall.EBUSY)
	txn.Reset()
	runtime.LockOSThread()
	w, err := b.BeginTxn(nil, 0)
	must(t, err)
	wantErr(t, incrLoad(a, d), syscall.EBUSY)
	w.Abort()
	runtime.UnlockOSThread()
	must(t, incrLoad(a, d))
	must(t, txn.Renew())
	if txn.ID() != t1 {
		t.Fatalf("renewed at %d, want %d", txn.ID(), t1)
	}
	txn.Abort()
	for _, env := range []*Env{a, b} {
		r, err := env.BeginTxn(nil, format.ReadOnly)
		must(t, err)
		if r.ID() != t1 {
			t.Fatalf("read at %d, want %d", r.ID(), t1)
		}
		r.Abort()
	}
	if !samePages(dataOf(t, base), dataOf(t, src)) {
		t.Fatal("the restored file differs")
	}
}

// blockingReader hands out data and then blocks until release is closed
// (then the input ends).
type blockingReader struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingReader) Read(b []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(b, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	r.once.Do(func() { close(r.started) })
	<-r.release
	return 0, io.EOF
}

// TestIncrLoadHoldsTransactionsBack: the read and write transactions of
// the process that begin while a load runs (of every handle of a NoLock
// file) wait for it and then see the loaded snapshot (rlmdb: they wait on
// its map lock; here on loadGate and the writer lock).
func TestIncrLoadHoldsTransactionsBack(t *testing.T) {
	for _, flags := range []uint32{0, format.NoLock} {
		t.Run(fmt.Sprintf("flags=%#x", flags), func(t *testing.T) {
			dir := t.TempDir()
			_, base, d, t0, t1 := incrSourceBaseDump(t, dir, 31)
			env := incrReopen(t, base, flags)
			other := env
			if flags&format.NoLock != 0 {
				other = incrReopen(t, base, flags)
			}
			in := &blockingReader{data: d, started: make(chan struct{}), release: make(chan struct{})}
			loaded := make(chan error, 1)
			go func() { loaded <- env.IncrLoadFrom(in) }()
			<-in.started
			reads := make(chan uint64, 2)
			for _, e := range []*Env{env, other} {
				go func() {
					txn, err := e.BeginTxn(nil, format.ReadOnly)
					if err != nil {
						t.Error(err)
						reads <- 0
						return
					}
					reads <- txn.ID()
					txn.Abort()
				}()
			}
			writes := make(chan uint64, 1)
			go func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				w, err := other.BeginTxn(nil, 0)
				if err != nil {
					t.Error(err)
					writes <- 0
					return
				}
				writes <- w.ID()
				w.Abort()
			}()
			select {
			case id := <-reads:
				t.Fatalf("a read transaction began during the load, at %d (base %d)", id, t0)
			case id := <-writes:
				t.Fatalf("a write transaction began during the load, as %d", id)
			case <-time.After(200 * time.Millisecond):
			}
			close(in.release)
			must(t, <-loaded)
			for i := 0; i < 2; i++ {
				if id := <-reads; id != t1 {
					t.Fatalf("read at %d, want %d", id, t1)
				}
			}
			if id := <-writes; id != t1+1 {
				t.Fatalf("write txn %d, want %d", id, t1+1)
			}
		})
	}
}

// TestIncrLoadHoldsInfoAndStatBack: Env.Info and Env.Stat of the process
// (of every handle of a NoLock file) wait for a running load and then
// report the loaded snapshot, as rlmdb's do through its map's lock (owner
// decision; before, they read the meta pages as the load left them
// meanwhile).
func TestIncrLoadHoldsInfoAndStatBack(t *testing.T) {
	for _, flags := range []uint32{0, format.NoLock} {
		t.Run(fmt.Sprintf("flags=%#x", flags), func(t *testing.T) {
			dir := t.TempDir()
			_, base, d, t0, t1 := incrSourceBaseDump(t, dir, 37)
			env := incrReopen(t, base, flags)
			other := env
			if flags&format.NoLock != 0 {
				other = incrReopen(t, base, flags)
			}
			in := &blockingReader{data: d, started: make(chan struct{}), release: make(chan struct{})}
			loaded := make(chan error, 1)
			go func() { loaded <- env.IncrLoadFrom(in) }()
			<-in.started
			infos := make(chan uint64, 2)
			stats := make(chan error, 2)
			for _, e := range []*Env{env, other} {
				go func() {
					in, err := e.Info()
					if err != nil {
						t.Error(err)
					}
					infos <- in.LastTxnID
				}()
				go func() {
					_, err := e.Stat()
					stats <- err
				}()
			}
			select {
			case id := <-infos:
				t.Fatalf("Info returned during the load: txnid %d (base %d)", id, t0)
			case err := <-stats:
				t.Fatalf("Stat returned during the load (%v)", err)
			case <-time.After(200 * time.Millisecond):
			}
			close(in.release)
			must(t, <-loaded)
			for i := 0; i < 2; i++ {
				if id := <-infos; id != t1 {
					t.Fatalf("Info after the load: txnid %d, want %d", id, t1)
				}
				must(t, <-stats)
			}
		})
	}
}

// TestIncrLoadRacesReaders: loads and read transactions that begin at the
// same moment: each load either fails with EBUSY or runs while no reader
// of the process holds a snapshot, and every reader reads a whole
// snapshot, the base's or the loaded one.
func TestIncrLoadRacesReaders(t *testing.T) {
	dir := t.TempDir()
	_, base, d, t0, t1 := incrSourceBaseDump(t, dir, 41)
	for round := 0; round < 20; round++ {
		target := incrCopyFile(t, base, dir, fmt.Sprintf("r%d", round))
		env := incrReopen(t, target, format.NoLock)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := 0; j < 20; j++ {
					txn, err := env.BeginTxn(nil, format.ReadOnly)
					if err != nil {
						t.Error(err)
						return
					}
					if id := txn.ID(); id != t0 && id != t1 {
						t.Errorf("read at %d", id)
					}
					txn.Abort()
				}
			}()
		}
		close(start)
		var err error
		for {
			if err = incrLoad(env, d); err != syscall.EBUSY {
				break
			}
		}
		wg.Wait()
		must(t, err)
		mustAudit(t, env)
		env.Close()
	}
}

// TestIncrLoadMayGrowTheFilePastTheMap: a dump whose meta pages raise the
// map size: the load writes the pages past the loading handle's map, whose
// next transaction then fails with MDB_MAP_RESIZED until the map size is
// adopted, as for a commit of another process.
func TestIncrLoadMayGrowTheFilePastTheMap(t *testing.T) {
	dir := t.TempDir()
	srcPath := incrMkdir(t, dir, "src")
	src, err := Open(srcPath, Options{Format: format.V10, PageSize: 4096, MapSize: 1 << 20, OpenLock: OpenMemLock, Flags: format.NoSync})
	must(t, err)
	defer src.Close()
	txn, err := src.BeginTxn(nil, 0)
	must(t, err)
	for i := uint32(0); i < 100; i++ {
		must(t, txn.Put(MainDBI, []byte{byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i)}, bytes.Repeat([]byte{1}, 600), 0))
	}
	must(t, txn.Commit())
	base := incrCopy(t, src, dir, "base")
	t0 := lastTxnID(t, src)
	must(t, src.SetMapSize(16<<20))
	for chunk := uint32(0); chunk < 10; chunk++ {
		txn, err := src.BeginTxn(nil, 0)
		must(t, err)
		for i := uint32(0); i < 200; i++ {
			k := 1000 + chunk*200 + i
			must(t, txn.Put(MainDBI, []byte{byte(k >> 24), byte(k >> 16), byte(k >> 8), byte(k)}, bytes.Repeat([]byte{2}, 600), 0))
		}
		must(t, txn.Commit())
	}
	d := incrDump(t, src, t0)
	if len(dataOf(t, srcPath)) <= 1<<20 {
		t.Fatal("the source did not grow past 1 MiB")
	}

	env := incrReopen(t, base, 0)
	if env.MapSize() != 1<<20 {
		t.Fatalf("map size %d", env.MapSize())
	}
	must(t, incrLoad(env, d))
	if !samePages(dataOf(t, base), dataOf(t, srcPath)) {
		t.Fatal("the restored file differs")
	}
	if _, err := env.BeginTxn(nil, format.ReadOnly); err != format.MapResized {
		t.Fatalf("begin: %v, want MDB_MAP_RESIZED", err)
	}
	must(t, env.SetMapSize(0))
	if env.MapSize() != 16<<20 {
		t.Fatalf("map size %d", env.MapSize())
	}
	r, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	defer r.Abort()
	if st, err := r.Stat(MainDBI); err != nil || st.Entries != 2100 {
		t.Fatal(st, err)
	}
}

// TestIncrDumpWhileWritingIsASnapshot: a dump taken while another
// goroutine commits shows the snapshot of its start: loaded into the base
// copy, it gives an environment that reads whole, holding a prefix of the
// writer's records that matches its txnid.
func TestIncrDumpWhileWritingIsASnapshot(t *testing.T) {
	for _, flags := range []uint32{0, format.NoLock} {
		t.Run(fmt.Sprintf("flags=%#x", flags), func(t *testing.T) {
			dir := t.TempDir()
			srcPath := incrMkdir(t, dir, "src")
			src := incrOpen(t, srcPath, 1024, flags)
			key := func(i uint64) []byte {
				return []byte{byte(i >> 56), byte(i >> 48), byte(i >> 40), byte(i >> 32), byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i)}
			}
			txn, err := src.BeginTxn(nil, 0)
			must(t, err)
			must(t, txn.Put(MainDBI, key(0), []byte("0"), 0))
			must(t, txn.Commit())
			base := incrCopy(t, src, dir, "base")
			t0 := lastTxnID(t, src)

			// Txn t0 + i adds key i.
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				for i := uint64(1); i < 3000; i++ {
					select {
					case <-stop:
						return
					default:
					}
					txn, err := src.BeginTxn(nil, 0)
					if err != nil {
						t.Error(err)
						return
					}
					if err := txn.Put(MainDBI, key(i), []byte(fmt.Sprint(i)), 0); err != nil {
						t.Error(err)
						txn.Abort()
						return
					}
					if err := txn.Commit(); err != nil {
						t.Error(err)
						return
					}
				}
			}()
			var dumps [][]byte
			for i := 0; i < 5; i++ {
				dumps = append(dumps, incrDump(t, src, t0))
			}
			close(stop)
			<-done
			for n, d := range dumps {
				restored := incrCopyFile(t, base, dir, fmt.Sprintf("r%d", n))
				env := incrReopen(t, restored, 0)
				must(t, incrLoad(env, d))
				must(t, env.SetMapSize(0))
				txn, err := env.BeginTxn(nil, format.ReadOnly)
				must(t, err)
				c, err := txn.OpenCursor(MainDBI)
				must(t, err)
				expect := uint64(0)
				for {
					k, v, err := c.Get(nil, nil, format.Next)
					if err == format.NotFound {
						break
					}
					must(t, err)
					if !bytes.Equal(k, key(expect)) || string(v) != fmt.Sprint(expect) {
						t.Fatalf("dump %d: record %x %q, want %d", n, k, v, expect)
					}
					expect++
				}
				if txn.ID() != t0+expect-1 {
					t.Fatalf("dump %d: txnid %d with %d records", n, txn.ID(), expect)
				}
				txn.Abort()
				mustAudit(t, env)
				env.Close()
			}
		})
	}
}

// TestIncrLoadWritesTheSameWithWriteMap: lmdb.h asks for MDB_WRITEMAP;
// neither C's load nor this one needs it, and with it the load writes the
// same file (pages go through the file either way).
func TestIncrLoadWritesTheSameWithWriteMap(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("OpenBSD refuses a write open with MDB_WRITEMAP")
	}
	dir := t.TempDir()
	src, base, d, _, t1 := incrSourceBaseDump(t, dir, 51)
	for _, flags := range []uint32{0, format.WriteMap} {
		target := incrCopyFile(t, base, dir, fmt.Sprintf("t%#x", flags))
		env := incrReopen(t, target, flags)
		must(t, incrLoad(env, d))
		r, err := env.BeginTxn(nil, format.ReadOnly)
		must(t, err)
		if r.ID() != t1 {
			t.Fatalf("read at %d, want %d", r.ID(), t1)
		}
		r.Abort()
		env.Close()
		if !samePages(dataOf(t, target), dataOf(t, src)) {
			t.Fatalf("flags %#x: the restored file differs", flags)
		}
	}
}

// TestIncrLoadReadOnlyFailsAtTheFirstWrite: a read-only environment: an
// empty input loads, and the first page fails with the error of the
// write, as in C (EBADF on Unix, whose descriptor is read-only); nothing
// changes.
func TestIncrLoadReadOnlyFailsAtTheFirstWrite(t *testing.T) {
	dir := t.TempDir()
	env := incrOpen(t, dir, 4096, 0)
	dbs := incrCreateDBs(t, env)
	rng := incrRng(3)
	incrWork(t, env, dbs, &rng, 8)
	d := incrDump(t, env, 1)
	env.Close()
	before := dataOf(t, dir)
	ro := incrReopen(t, dir, format.ReadOnly)
	must(t, incrLoad(ro, nil))
	err := incrLoad(ro, d)
	if runtime.GOOS != "windows" {
		wantErr(t, err, syscall.EBADF)
	} else if err == nil {
		t.Fatal("a read-only environment loaded")
	}
	ro.Close()
	if !bytes.Equal(dataOf(t, dir), before) {
		t.Fatal("the file changed")
	}
}

// incrContents is what the databases of incrWork hold in the newest
// snapshot of env.
func incrContents(t testing.TB, env *Env) []string {
	t.Helper()
	txn, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	defer txn.Abort()
	var out []string
	for i, name := range []string{"", "dup", "fix"} {
		dbi := MainDBI
		if name != "" {
			dbi, err = txn.OpenDBI([]byte(name), 0)
			must(t, err)
		}
		c, err := txn.OpenCursor(dbi)
		must(t, err)
		for {
			k, v, err := c.Get(nil, nil, format.Next)
			if err == format.NotFound {
				break
			}
			must(t, err)
			out = append(out, fmt.Sprintf("%d %x %x", i, k, v))
		}
	}
	return out
}

// incrIncrement is a source after 30 write transactions, its copy and
// contents then, and after more commits the dump since the copy and the
// source's newest txnid (the dump's snapshot).
type incrIncrement struct {
	src, base    string
	baseTxnID    uint64
	baseContents []string
	dump         []byte
	txnid        uint64
}

func incrMakeIncrement(t *testing.T, dir string, commits int) incrIncrement {
	src := incrMkdir(t, dir, "src")
	env := incrOpen(t, src, 4096, 0)
	dbs := incrCreateDBs(t, env)
	rng := incrRng(41)
	incrWork(t, env, dbs, &rng, 30)
	base := incrCopy(t, env, dir, "base")
	inc := incrIncrement{src: src, base: base, baseTxnID: lastTxnID(t, env), baseContents: incrContents(t, env)}
	incrWork(t, env, dbs, &rng, commits)
	inc.dump = incrDump(t, env, inc.baseTxnID)
	inc.txnid = lastTxnID(t, env)
	if inc.txnid <= inc.baseTxnID || inc.txnid > inc.baseTxnID+uint64(commits) {
		t.Fatalf("txnids %d %d", inc.baseTxnID, inc.txnid)
	}
	env.Close()
	return inc
}

// TestIncrInterruptedLoadKeepsTheBaseSnapshot (row 65): the meta pages
// are written last, after a sync, so a load that stops inside a page
// leaves the base copy's meta pages, and with an increment of two commits
// (which cannot reuse a page the base tree names) the base snapshot whole.
// A stream cut at a record boundary cannot be told from a whole one: the
// load commits the new snapshot without the dropped page. Loading the
// whole dump again completes either.
func TestIncrInterruptedLoadKeepsTheBaseSnapshot(t *testing.T) {
	dir := t.TempDir()
	inc := incrMakeIncrement(t, dir, 2)
	recs := incrRecords(t, inc.dump, 4096)
	last := recs[len(recs)-1]
	if len(recs) <= 3 || last.pgno < 2 {
		t.Fatalf("records %v", recs)
	}
	source := dataOf(t, inc.src)

	// Cut inside the last page: an error, and the base snapshot.
	path := incrCopyFile(t, inc.base, dir, "cut")
	env := incrReopen(t, path, 0)
	wantErr(t, incrLoad(env, inc.dump[:len(inc.dump)-2048]), syscall.EIO)
	env.Close()
	env = incrReopen(t, path, 0)
	if got := lastTxnID(t, env); got != inc.baseTxnID {
		t.Fatalf("last txnid %d, want %d", got, inc.baseTxnID)
	}
	if !slices.Equal(incrContents(t, env), inc.baseContents) {
		t.Fatal("the base snapshot changed")
	}
	mustAudit(t, env)
	must(t, incrLoad(env, inc.dump))
	env.Close()
	if !samePages(dataOf(t, path), source) {
		t.Fatal("the reloaded file differs")
	}

	// The last record dropped: a "whole" stream, the new snapshot, the
	// dropped page as the base copy had it.
	path = incrCopyFile(t, inc.base, dir, "dropped")
	env = incrReopen(t, path, 0)
	must(t, incrLoad(env, inc.dump[:len(inc.dump)-int(last.pages)*4096]))
	if got := lastTxnID(t, env); got != inc.txnid {
		t.Fatalf("last txnid %d, want %d", got, inc.txnid)
	}
	got := dataOf(t, path)
	at := int(last.pgno) * 4096
	if len(got) >= at+4096 && bytes.Equal(got[at:at+4096], source[at:at+4096]) {
		t.Fatal("the dropped page was loaded")
	}
	must(t, incrLoad(env, inc.dump))
	env.Close()
	if !samePages(dataOf(t, path), source) {
		t.Fatal("the reloaded file differs")
	}
}

// TestIncrLongerInterruptedIncrementNeedsTheDumpAgain: with more commits
// since the base, the increment may hold pages the base tree still names
// (LMDB reuses a page from the third commit after it was freed on): a load
// cut inside a page leaves the base meta pages, but not necessarily the
// base tree. Loading the whole dump again makes the file the source's.
func TestIncrLongerInterruptedIncrementNeedsTheDumpAgain(t *testing.T) {
	dir := t.TempDir()
	inc := incrMakeIncrement(t, dir, 20)
	path := incrCopyFile(t, inc.base, dir, "cut")
	env := incrReopen(t, path, 0)
	wantErr(t, incrLoad(env, inc.dump[:len(inc.dump)-2048]), syscall.EIO)
	env.Close()
	if !bytes.Equal(dataOf(t, path)[:2*4096], dataOf(t, inc.base)[:2*4096]) {
		t.Fatal("the meta pages changed")
	}
	env = incrReopen(t, path, 0)
	if got := lastTxnID(t, env); got != inc.baseTxnID {
		t.Fatalf("last txnid %d, want %d", got, inc.baseTxnID)
	}
	must(t, incrLoad(env, inc.dump))
	env.Close()
	if !samePages(dataOf(t, path), dataOf(t, inc.src)) {
		t.Fatal("the reloaded file differs")
	}
}

// TestIncrDumpsBackToBackCommitOneByOne: two dumps back to back in one
// stream: each dump's meta pages are written once its data pages are (a
// meta page after data pages begins the next dump), so a stream cut inside
// the second leaves the first loaded; the whole stream gives what the two
// loads in turn give.
func TestIncrDumpsBackToBackCommitOneByOne(t *testing.T) {
	dir := t.TempDir()
	src := incrMkdir(t, dir, "src")
	env := incrOpen(t, src, 4096, 0)
	dbs := incrCreateDBs(t, env)
	rng := incrRng(51)
	incrWork(t, env, dbs, &rng, 30)
	base := incrCopy(t, env, dir, "base")
	t0 := lastTxnID(t, env)
	incrWork(t, env, dbs, &rng, 2)
	t1, atT1 := lastTxnID(t, env), incrContents(t, env)
	d1 := incrDump(t, env, t0)
	incrWork(t, env, dbs, &rng, 2)
	d2 := incrDump(t, env, t1)
	env.Close()
	both := append(slices.Clip(d1), d2...)

	cut := incrCopyFile(t, base, dir, "cut")
	e := incrReopen(t, cut, 0)
	wantErr(t, incrLoad(e, both[:len(both)-2048]), syscall.EIO)
	e.Close()
	e = incrReopen(t, cut, 0)
	if got := lastTxnID(t, e); got != t1 {
		t.Fatalf("last txnid %d, want %d", got, t1)
	}
	if !slices.Equal(incrContents(t, e), atT1) {
		t.Fatal("the first dump is not loaded")
	}
	e.Close()
	whole := incrCopyFile(t, base, dir, "whole")
	incrLoadChain(t, whole, both)
	if !samePages(dataOf(t, whole), dataOf(t, src)) {
		t.Fatal("the restored file differs")
	}
}

// TestIncrLoadOfAnOlderHistoryKeepsReadersSafe: a load that makes an
// older snapshot the current one (a full dump of another environment
// loaded where more transactions had committed) under NoLock, with
// another handle of the file whose writer had seen readers at the newer
// txnids: that writer must not take the loaded history's newest free
// pages for reusable while a reader holds the loaded snapshot (its
// me_pgoldest is bounded by the snapshot it begins from; beginWrite).
func TestIncrLoadOfAnOlderHistoryKeepsReadersSafe(t *testing.T) {
	dir := t.TempDir()
	// The older history: a few commits.
	old := incrMkdir(t, dir, "old")
	src := incrOpen(t, old, 4096, 0)
	dbs := incrCreateDBs(t, src)
	rng := incrRng(61)
	incrWork(t, src, dbs, &rng, 5)
	full := incrDump(t, src, 0)
	oldTxnID := lastTxnID(t, src)
	src.Close()

	// The target: a longer history, written by handle b.
	target := incrMkdir(t, dir, "target")
	b := incrOpen(t, target, 4096, format.NoLock)
	bdbs := incrCreateDBs(t, b)
	rng2 := incrRng(62)
	incrWork(t, b, bdbs, &rng2, 60)
	a := incrReopen(t, target, format.NoLock)
	must(t, incrLoad(a, full))

	// A reader of the loaded snapshot, then b commits on it.
	r, err := a.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	defer r.Abort()
	if r.ID() != oldTxnID {
		t.Fatalf("read at %d, want %d", r.ID(), oldTxnID)
	}
	want := incrContents(t, a)
	read := func() []string {
		var out []string
		for i, name := range []string{"", "dup", "fix"} {
			dbi := MainDBI
			if name != "" {
				var err error
				dbi, err = r.OpenDBI([]byte(name), 0)
				must(t, err)
			}
			c, err := r.OpenCursor(dbi)
			must(t, err)
			for {
				k, v, err := c.Get(nil, nil, format.Next)
				if err == format.NotFound {
					break
				}
				must(t, err)
				out = append(out, fmt.Sprintf("%d %x %x", i, k, v))
			}
			c.Close()
		}
		return out
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := 0; i < 10; i++ {
		w, err := b.BeginTxn(nil, 0)
		must(t, err)
		dbi, err := w.OpenDBI([]byte("dup"), 0)
		must(t, err)
		for j := 0; j < 50; j++ {
			must(t, w.Put(dbi, []byte(fmt.Sprintf("new%02d-%02d", i, j)), bytes.Repeat([]byte{'n'}, 40), 0))
		}
		must(t, w.Commit())
		if got := read(); !slices.Equal(got, want) {
			t.Fatalf("commit %d: the reader's snapshot changed", i)
		}
	}
	mustAudit(t, b)
}

// TestIncrFailedSyncAfterTheMetaPagesStillPublishesThem (rlmdb 0ce7b9af): a
// load whose meta pages reached the file but whose last sync failed
// returns the error, and still publishes the snapshot the file now holds:
// the handle's next transactions build on the loaded txnid, not the old
// one.
func TestIncrFailedSyncAfterTheMetaPagesStillPublishesThem(t *testing.T) {
	dir := t.TempDir()
	inc := incrMakeIncrement(t, dir, 10)
	path := incrCopyFile(t, inc.base, dir, "target")
	env := incrReopen(t, path, 0)
	defer env.Close()
	if got := lastTxnID(t, env); got != inc.baseTxnID {
		t.Fatalf("last txnid %d, want %d", got, inc.baseTxnID)
	}
	env.FailNextMetaSync(syscall.EIO)
	wantErr(t, incrLoad(env, inc.dump), syscall.EIO)
	if !samePages(dataOf(t, path), dataOf(t, inc.src)) {
		t.Fatal("the loaded file differs from the source")
	}
	if got := lastTxnID(t, env); got != inc.txnid {
		t.Fatalf("last txnid %d, want %d", got, inc.txnid)
	}
	r, err := env.BeginTxn(nil, format.ReadOnly)
	must(t, err)
	if r.ID() != inc.txnid {
		t.Fatalf("read transaction %d, want %d", r.ID(), inc.txnid)
	}
	r.Abort()
	w := beginW(t, env)
	if w.ID() != inc.txnid+1 {
		t.Fatalf("write transaction %d, want %d", w.ID(), inc.txnid+1)
	}
	must(t, w.Put(MainDBI, []byte("after"), []byte("load"), 0))
	must(t, w.Commit())
	if got := lastTxnID(t, env); got != inc.txnid+1 {
		t.Fatalf("last txnid %d, want %d", got, inc.txnid+1)
	}
}

// TestIncrLoadBackToAnOlderSnapshotKeepsItsReadersPages (rlmdb ed965a9a,
// a_load_back_to_an_older_snapshot_keeps_its_readers_pages): handle b
// writes up to a high txnid, so its writer remembers a high oldest reader
// (me_pgoldest); handle a, NoLock on the same file, then loads a full dump
// taken at a low txnid, and a reader pins that snapshot. b's writes must
// not hand out the pages of the reader's value. rlmdb shares the value
// between the NoLock handles of a file and the load resets it; here
// beginWrite bounds it by the snapshot the writer begins from (see
// TestIncrLoadOfAnOlderHistoryKeepsReadersSafe).
func TestIncrLoadBackToAnOlderSnapshotKeepsItsReadersPages(t *testing.T) {
	const size = 20000
	path := incrMkdir(t, t.TempDir(), "env")
	a := incrOpen(t, path, 4096, format.NoLock)
	b := incrReopen(t, path, format.NoLock)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	put := func(env *Env, x byte) {
		t.Helper()
		w := beginW(t, env)
		must(t, w.Put(MainDBI, []byte("big"), bytes.Repeat([]byte{x}, size), 0))
		must(t, w.Commit())
	}
	for x := byte(1); x <= 4; x++ {
		put(a, x)
	}
	old := lastTxnID(t, a)
	full := incrDump(t, a, 0)
	for x := byte(5); x <= 30; x++ {
		put(b, x)
	}
	if got := lastTxnID(t, b); got <= old+20 {
		t.Fatalf("last txnid %d after the writes, from %d", got, old)
	}

	must(t, incrLoad(a, full))
	r := beginR(t, b)
	defer r.Abort()
	if r.ID() != old {
		t.Fatalf("read at %d, want %d", r.ID(), old)
	}
	seen, err := r.Get(MainDBI, []byte("big"))
	must(t, err)
	unchanged := func() bool {
		return len(seen) == size && bytes.Count(seen, []byte{4}) == size
	}
	if !unchanged() {
		t.Fatal("the reader does not see the loaded value")
	}
	for x := byte(100); x < 110; x++ {
		put(b, x)
		if !unchanged() {
			t.Fatalf("changed by the write of %d", x)
		}
	}
}
