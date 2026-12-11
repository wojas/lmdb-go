package engine

// Hand-damaged data files that must fail with MDB_CORRUPTED where C reads
// or frees the wrong pages (rlmdb tests/robust_mutation.rs,
// robust_overflow_runs_past_file_end and
// robust_page_header_names_another_page; rlmdb KNOWN_C_BUGS.md rows 78
// and 79). TestRobustMutation only asks for no panic; these ask for the
// error and for the environment left as it was.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// craftedImage is a data file being damaged by hand.
type craftedImage struct {
	buf []byte
	ps  int
	l   *format.Layout
}

func (img craftedImage) npages() int { return len(img.buf) / img.ps }

func (img craftedImage) page(pgno int) format.Page {
	return format.MakePage(img.buf[pgno*img.ps:(pgno+1)*img.ps], img.l)
}

// overflowRuns is the first page of every overflow run, found by walking
// the file page by page and stepping over each run (its other pages hold
// value bytes, not headers).
func (img craftedImage) overflowRuns() []int {
	var runs []int
	for pg := format.NumMetas; pg < img.npages(); {
		p := img.page(pg)
		if p.IsOverflow() && p.OverflowPages() > 0 {
			runs = append(runs, pg)
			pg += int(p.OverflowPages())
			continue
		}
		pg++
	}
	return runs
}

// bigDataRefs is the file offset of the overflow reference of every
// F_BIGDATA node on a leaf page.
func (img craftedImage) bigDataRefs() []int {
	var refs []int
	runs := map[int]bool{}
	for _, r := range img.overflowRuns() {
		n := int(img.page(r).OverflowPages())
		for i := 0; i < n; i++ {
			runs[r+i] = true
		}
	}
	for pg := format.NumMetas; pg < img.npages(); pg++ {
		p := img.page(pg)
		if runs[pg] || !p.IsLeaf() || p.IsLeaf2() {
			continue
		}
		for i := 0; i < p.NumKeys(); i++ {
			off, ok := p.NodeOffset(i)
			n, ok2 := p.Node(i)
			if ok && ok2 && n.IsBigData() {
				refs = append(refs, pg*img.ps+off+n.DataOffset())
			}
		}
	}
	return refs
}

// metaField is the file offset of the MDB_meta field at off of meta page m.
func (img craftedImage) metaField(m, off int) int {
	return m*img.ps + img.l.MetaOffset() + off
}

// writeCrafted writes a data file into a fresh directory.
func writeCrafted(t *testing.T, buf []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.mdb"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// An overflow run must not reach past the end of the file, also when a
// damaged meta page claims thousands of pages more than the file has
// (rlmdb KNOWN_C_BUGS.md row 78): a delete, an emptied DB and a dropped DB
// fail with MDB_CORRUPTED. Without the check they would put pages that
// were never written on the free list, and with a larger claim allocate a
// free list of that size. The run length comes from the page (mp_pages) in
// both formats, in 1.0 also from the reference (op_pages), which mdb_drop
// trusts.
func TestOverflowRunsPastTheFileEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		// As rlmdb (9ddcc2e9): a writable 0.9 file is as long as its map,
		// and a 1.0 file grows as soon as a write transaction takes a page
		// from the end of the map, which the delete does when it copies
		// the leaf before it frees the run. The file is then not shorter
		// than the damaged meta page claims, so the check cannot fire.
		t.Skip("the file covers the claimed pages on Windows")
	}
	for _, c := range []struct {
		fm format.Format
		ps int // 0: the OS page size
	}{{format.V09, 0}, {format.V10, 0}, {format.V10, 4096}} {
		t.Run(fmt.Sprintf("%v/%d", c.fm, c.ps), func(t *testing.T) { overflowRunsPastTheFileEnd(t, c.fm, c.ps) })
	}
}

// overflowRunsPastTheFileEnd is TestOverflowRunsPastTheFileEnd for one
// format and page size.
func overflowRunsPastTheFileEnd(t *testing.T, fm format.Format, pageSize int) {
	dir := t.TempDir()
	env, err := Open(dir, Options{Format: fm, PageSize: pageSize, MapSize: 64 << 20, Flags: format.NoLock | format.NoSync})
	must(t, err)
	ps := env.PageSize()
	txn := beginW(t, env)
	var bigKeys [][]byte
	for i := 0; i < 200; i++ {
		k := []byte(fmt.Sprintf("key%04d", i))
		v := bytes.Repeat([]byte{byte(i)}, 1+i%50)
		if i%20 == 0 {
			v = bytes.Repeat([]byte{byte(i)}, 3*ps+i)
			bigKeys = append(bigKeys, k)
		}
		must(t, txn.Put(MainDBI, k, v, 0))
	}
	must(t, txn.Commit())
	env.Close()
	base, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
	must(t, err)

	const extra = 4096
	damaged := func(runs bool) string {
		img := craftedImage{bytes.Clone(base), ps, fm.Layout()}
		last := uint64(img.npages()-1) + extra
		for m := 0; m < format.NumMetas; m++ {
			format.Put64(img.buf, img.metaField(m, format.MetaLastPgno), last)
		}
		if runs {
			// Both are found before either is damaged: the walk steps
			// over runs by their lengths.
			r, refs := img.overflowRuns(), img.bigDataRefs()
			if len(r) != len(bigKeys) || len(refs) != len(bigKeys) {
				t.Fatalf("%d overflow runs and %d references, want %d", len(r), len(refs), len(bigKeys))
			}
			for _, pg := range r {
				format.Put32(img.buf, pg*ps+img.l.PagesOffset(), extra/2)
			}
			if fm == format.V10 {
				for _, off := range refs {
					// MDB_ovpage{op_pgno, op_txnid, op_pages}.
					format.Put64(img.buf, off+16, extra/2)
				}
			}
		}
		return writeCrafted(t, img.buf)
	}
	// Room for the claimed pages and the transaction's own.
	open := func(dir string) *Env {
		env, err := Open(dir, Options{
			MapSize: int64(2 * (len(base) + extra*ps)),
			MaxDBs:  16,
			Flags:   format.NoLock | format.NoSync,
		})
		must(t, err)
		t.Cleanup(func() { env.Close() })
		if env.Format() != fm {
			t.Fatalf("format %v, want %v", env.Format(), fm)
		}
		return env
	}

	// The meta pages alone: the runs are intact and end within the
	// file, so a delete and a drop work.
	env = open(damaged(false))
	txn = beginW(t, env)
	must(t, txn.Del(MainDBI, bigKeys[0], nil))
	must(t, txn.Drop(MainDBI, false))
	txn.Abort()
	env.Close()

	// And runs that reach past the end of the file.
	env = open(damaged(true))
	txn = beginW(t, env)
	must(t, wantCorrupted("del", txn.Del(MainDBI, bigKeys[0], nil)))
	txn.Abort()
	txn = beginW(t, env)
	must(t, wantCorrupted("drop (empty)", txn.Drop(MainDBI, false)))
	txn.Abort()
	txn = beginW(t, env)
	must(t, wantCorrupted("drop (delete)", txn.Drop(MainDBI, true)))
	txn.Abort()
}

// A write transaction refuses a page whose header names another page
// number (mp_pgno) with MDB_CORRUPTED (rlmdb KNOWN_C_BUGS.md row 79): a
// write cursor takes a page's number from its header and would copy and
// free the page the header names, not the page the tree references. Read
// transactions do not use the header's number and still read every key.
// One leaf gets its sibling's number; in a separate run the root branch
// page does.
func TestPageHeaderNamesAnotherPage(t *testing.T) {
	forFormats(t, func(t *testing.T, fm format.Format) {
		dir := t.TempDir()
		opts := Options{Format: fm, MapSize: 16 << 20, Flags: format.NoLock | format.NoSync}
		if fm == format.V10 {
			opts.PageSize = 4096
		}
		env, err := Open(dir, opts)
		must(t, err)
		ps := env.PageSize()
		type item struct{ k, v []byte }
		var items []item
		txn := beginW(t, env)
		for i := 0; i < 1000; i++ {
			it := item{[]byte(fmt.Sprintf("key%06d", i)), bytes.Repeat([]byte{byte(i)}, 100)}
			items = append(items, it)
			must(t, txn.Put(MainDBI, it.k, it.v, 0))
		}
		must(t, txn.Commit())
		env.Close()
		base, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
		must(t, err)

		img := craftedImage{base, ps, fm.Layout()}
		var newest format.Meta
		for m := 0; m < format.NumMetas; m++ {
			meta, err := format.ReadMetaPage(img.buf[m*ps:(m+1)*ps], img.l)
			must(t, err)
			if meta.TxnID >= newest.TxnID {
				newest = meta
			}
		}
		root := int(newest.DBs[format.MainDBI].Root)
		rp := img.page(root)
		if !rp.IsBranch() || rp.NumKeys() < 3 {
			t.Fatalf("root %d: flags %#x, %d keys; want a branch over 3 leaves or more", root, rp.Flags(), rp.NumKeys())
		}
		child := func(i int) int {
			n, ok := rp.Node(i)
			if !ok {
				t.Fatal("no branch node", i)
			}
			return int(n.ChildPgno())
		}
		leaf, sibling := child(1), uint64(child(2))
		lp := img.page(leaf)
		if !lp.IsLeaf() {
			t.Fatalf("page %d is not a leaf", leaf)
		}
		leafKey, ok := lp.NodeKey(0)
		if !ok {
			t.Fatal("no key on the leaf")
		}
		leafKey = bytes.Clone(leafKey)

		for _, d := range []struct {
			what string
			page int
		}{{"leaf", leaf}, {"root", root}} {
			t.Run(d.what, func(t *testing.T) {
				buf := bytes.Clone(base)
				format.Put64(buf, d.page*ps, sibling)
				env, err := Open(writeCrafted(t, buf), Options{MapSize: 16 << 20, Flags: format.NoLock | format.NoSync})
				must(t, err)
				defer env.Close()

				txn := beginW(t, env)
				must(t, wantCorrupted("put", txn.Put(MainDBI, leafKey, []byte("new"), 0)))
				// The failed put leaves the transaction unusable.
				if err := txn.Commit(); err == nil {
					t.Fatal("commit after the failed put succeeded")
				}
				txn = beginW(t, env)
				must(t, wantCorrupted("del", txn.Del(MainDBI, leafKey, nil)))
				// A failed delete leaves the transaction usable (as in C);
				// its commit changes nothing.
				must(t, txn.Commit())

				rtxn, err := env.BeginTxn(nil, format.ReadOnly)
				must(t, err)
				defer rtxn.Abort()
				for _, it := range items {
					v, err := rtxn.Get(MainDBI, it.k)
					if err != nil || !bytes.Equal(v, it.v) {
						t.Fatalf("key %s: %x, %v", it.k, v, err)
					}
				}
				c, err := rtxn.OpenCursor(MainDBI)
				must(t, err)
				defer c.Close()
				n := 0
				for op := format.First; ; op = format.Next {
					if _, _, err := c.Get(nil, nil, op); err == format.NotFound {
						break
					} else {
						must(t, err)
					}
					n++
				}
				if n != len(items) {
					t.Fatalf("%d keys, want %d", n, len(items))
				}
			})
		}
	})
}
