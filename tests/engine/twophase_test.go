// LMDB 1.0's two-phase commit in the write differential (port of rlmdb's
// cbc01d4: differential::two_phase_script, check_between, rust_end_top,
// diff_two_phase_commit and diff10_two_phase_commit). Ops that end the
// top-level transaction and begin the next one, as writeops.c's end_top
// runs them:
//
//	tc          mdb_txn_commit
//	tp          mdb_txn_prepare, a copy of the data file to prepared.mdb,
//	            mdb_txn_commit (C 0.9, without two-phase commit: a plain
//	            commit, no copy)
//	ta          mdb_txn_prepare, then mdb_txn_abort (LMDB 1.0)
//	rb:<delta>  mdb_txn_commit, then mdb_env_rollback of its txnid plus
//	            <delta> (LMDB 1.0)
//
// A prepared commit must write what a plain commit writes, and the file
// between the phases must be the committed one without its meta page: at
// every tp each side's file between the phases has the meta pages from
// before and the data pages it has after the commit, the meta pages before
// are the same on both sides, and the committed files hold the same pages
// (pagecmp). After every rb both sides' meta pages are the same byte for
// byte, so the meta page a rollback writes is C 1.0's (lmdb's
// TestRollbackMetaPage checks it against a page of its own).

package engine

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	eng "github.com/PowerDNS/lmdb-go/internal/engine"
	"github.com/PowerDNS/lmdb-go/internal/format"
)

// twoPhaseScript is a script of several write transactions ended by the
// top-level ops, most of them committed in two phases (tp): puts, deletes,
// values on overflow pages (with pages up to 4 KiB), a nested
// transaction, cursor moves, a cleared database. With v10 (C 1.0, which
// has two-phase commit), also a prepared transaction that is aborted (ta),
// a commit rolled back (rb:0) and a rollback refused (rb:1). No
// transaction ended by tp is empty: after an empty prepare, C 1.0's commit
// fails (rlmdb KNOWN_C_BUGS.md row 61). rlmdb's differential::two_phase_script.
func twoPhaseScript(v10 bool) []string {
	key := func(i int) string { return hexs([]byte(fmt.Sprintf("k%05d", i))) }
	val := func(i, n int) string { return hexs(bytes.Repeat([]byte{'a' + byte(i%26)}, n)) }
	var ops []string
	puts := func(from, to, n int) {
		for i := from; i < to; i++ {
			ops = append(ops, fmt.Sprintf("p:%s:%s:0", key(i), val(i, n)))
		}
	}
	// end ends the transaction with op, after a few small puts, which every
	// database takes (the large values are too large for MDB_DUPSORT
	// items): no transaction ends empty.
	end := func(op string) {
		n := len(ops)
		puts(2000+n, 2003+n, 8)
		ops = append(ops, op)
	}
	puts(0, 200, 50)
	end("tp")
	for i := 0; i < 200; i += 3 {
		ops = append(ops, "d:"+key(i))
	}
	puts(300, 330, 5000)
	ops = append(ops, fmt.Sprintf("g:0:%d", format.First), fmt.Sprintf("g:1:%d", format.Last))
	end("tp")
	ops = append(ops, "nb")
	puts(400, 430, 100)
	ops = append(ops, "nc")
	for i := 300; i < 320; i++ {
		ops = append(ops, "d:"+key(i))
	}
	end("tc")
	if v10 {
		puts(500, 540, 3000)
		end("ta")
	}
	puts(600, 640, 80)
	ops = append(ops, fmt.Sprintf("g:0:%d:%s", format.Set, key(610)))
	end("tp")
	if v10 {
		puts(700, 710, 6000)
		end("rb:0")
		puts(710, 720, 20)
		end("rb:1")
	}
	puts(800, 830, 40)
	end("tp")
	ops = append(ops, "dr:0")
	puts(900, 905, 10)
	end("tp")
	puts(1000, 1020, 10)
	return ops
}

// isTopOp tells whether op ends the top-level transaction and begins the
// next one.
func isTopOp(op string) bool {
	return op == "tc" || op == "tp" || op == "ta" || strings.HasPrefix(op, "rb:")
}

// metaPages are the two meta pages of the data file in dir (pages of ps
// bytes).
func metaPages(t testing.TB, dir string, ps int) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 2*ps {
		t.Fatalf("%s: data file of %d bytes", dir, len(b))
	}
	return b[:2*ps]
}

// checkBetween checks the file dir held between the phases of a tp op
// (prepared.mdb) against what it held before (metasBefore, its meta pages)
// and after the commit (data.mdb): the meta pages from before, the data
// pages from after (a commit is a prepare and a meta page write). false if
// there is no such file (C 0.9 has no two-phase commit). The copy is
// removed. rlmdb's check_between.
func checkBetween(t testing.TB, dir string, metasBefore []byte, ps int, tag string) bool {
	t.Helper()
	between, err := os.ReadFile(filepath.Join(dir, "prepared.mdb"))
	if os.IsNotExist(err) {
		return false
	} else if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(between[:2*ps], metasBefore) {
		t.Fatalf("%s: meta pages after the prepare are not the ones before", tag)
	}
	if len(between) != len(after) {
		t.Fatalf("%s: file length after the prepare %d, after the commit %d", tag, len(between), len(after))
	}
	var differ []int
	for p := 2; p < len(between)/ps; p++ {
		if !bytes.Equal(between[p*ps:(p+1)*ps], after[p*ps:(p+1)*ps]) {
			differ = append(differ, p)
		}
	}
	if differ != nil {
		t.Fatalf("%s: data pages %v changed after the prepare", tag, differ)
	}
	if err := os.Remove(filepath.Join(dir, "prepared.mdb")); err != nil {
		t.Fatal(err)
	}
	return true
}

// goEndTop ends the Go side's top-level transaction txn (its cursors are
// closed) as the top-level op asks, as writeops.c's end_top does; returns
// the code of the first failure (0 if none). rlmdb's rust_end_top.
func goEndTop(t testing.TB, env *eng.Env, txn *eng.Txn, op, dir string) int {
	t.Helper()
	switch op {
	case "tc":
		return code(txn.Commit())
	case "tp", "ta":
		ended, err := txn.Prepare()
		if err != nil {
			return code(err)
		}
		if op == "ta" {
			txn.Abort()
			return 0
		}
		copyFile(t, filepath.Join(dir, "data.mdb"), filepath.Join(dir, "prepared.mdb"))
		if ended {
			// Nothing to write: the prepare was an empty commit (C 1.0's
			// commit then fails, rlmdb KNOWN_C_BUGS.md row 61; the script
			// has no such transaction).
			return 0
		}
		return code(txn.Commit())
	}
	delta, err := strconv.ParseInt(strings.TrimPrefix(op, "rb:"), 10, 64)
	if err != nil {
		t.Fatalf("bad op %s", op)
	}
	id := txn.ID()
	if err := txn.Commit(); err != nil {
		return code(err)
	}
	return code(env.Rollback(id + uint64(delta)))
}

// copyFile copies the file src to dst.
func copyFile(t testing.TB, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err == nil {
		err = os.WriteFile(dst, b, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// endTop ends the Go side's top-level transaction txn as d.topOp asks, C's
// line for it being cl, and begins the next one with the database dbi and
// the cursors cur opened again, as writeops.c does. Then the step's lines
// are compared, and after a tp the files between the phases and the
// committed files, after an rb the meta pages. It returns the new
// transaction; false if C stopped on a known C bug and the round must
// stop.
func (d *driver) endTop(env *eng.Env, txn *eng.Txn, dbi *eng.DBI, cur *[]*eng.Cursor, cl string) (*eng.Txn, bool) {
	t, op := d.t, d.topOp
	for _, c := range *cur {
		c.Close()
	}
	rc := goEndTop(t, env, txn, op, d.gdir)
	next, err := env.BeginTxn(nil, 0)
	if err != nil {
		t.Fatalf("%s: next txn: %v", d.tag, err)
	}
	if *dbi, err = next.OpenDBI([]byte("t"), d.p.dbflags|format.Create); err != nil {
		t.Fatalf("%s: next txn: %v", d.tag, err)
	}
	*cur = (*cur)[:0]
	for i := 0; i < d.ncur; i++ {
		c, err := next.OpenCursor(*dbi)
		if err != nil {
			t.Fatalf("%s: next txn: %v", d.tag, err)
		}
		*cur = append(*cur, c)
	}
	step := fmt.Sprintf("%s: step %d %s", d.tag, d.i, op)
	name, _, _ := strings.Cut(op, ":")
	if !d.compare(op, cl, line(name, rc, *cur, d.dupsort)) {
		return next, false
	}
	switch {
	case op == "tp":
		// Each side's file between the phases is its committed file with
		// the meta pages from before; those are the same on both sides, and
		// so are (as the end of a round compares files) the committed
		// files: so the prepare wrote the same pages on both. (Byte for
		// byte the files may differ where neither side reads: the gap
		// between the nodes and their pointers holds what the page held
		// before, which pagecmp leaves out too.)
		cm, gm := d.metasBefore[0], d.metasBefore[1]
		if !checkBetween(t, d.gdir, gm, d.pageSize, step+", Go") {
			t.Fatalf("%s: Go left no file between the phases", step)
		}
		if checkBetween(t, d.cdir, cm, d.pageSize, step+", C") != (d.o.f == format.V10) {
			t.Fatalf("%s: C 1.0 copies the file between the phases, C 0.9 commits in one", step)
		}
		if !bytes.Equal(cm, gm) {
			t.Fatalf("%s: the meta pages before differ", step)
		}
		if err := compareDataFiles(filepath.Join(d.cdir, "data.mdb"), filepath.Join(d.gdir, "data.mdb")); err != nil {
			t.Fatalf("%s: files differ: %v", step, err)
		}
	case strings.HasPrefix(op, "rb:"):
		// The meta page a rollback writes (or, refused, does not write) is
		// C 1.0's byte for byte.
		if !bytes.Equal(metaPages(t, d.cdir, d.pageSize), metaPages(t, d.gdir, d.pageSize)) {
			t.Fatalf("%s: the meta pages after the rollback differ", step)
		}
	}
	return next, true
}

// requireTopOps skips t if the writeops of o predates rlmdb's cbc01d4
// (no ops that end the top-level transaction).
func requireTopOps(t testing.TB, o *oracle) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(o.writeops, dir, "t", "0", "1", strconv.Itoa(1<<20), strconv.Itoa(o.pageSize))
	cmd.Stdin = strings.NewReader("tc\n")
	out, _ := cmd.Output()
	if !strings.HasPrefix(string(out), "tc rc=0") {
		t.Skipf("%s predates rlmdb cbc01d4 (no tc op); rebuild the C oracles", o.writeops)
	}
}

// twoPhaseVariants are the database flags and Go-side dirty limits the
// two-phase scripts run with: plain, DUPSORT, and plain with Go-side
// spills.
var twoPhaseVariants = []struct {
	dbflags    uint32
	dirtyLimit int
}{{0, 0}, {format.DupSort, 0}, {0, 64}}

// TestDifferential09TwoPhaseCommit: LMDB 1.0's two-phase commit on 0.9
// files, against C 0.9's plain commits. Transactions ended by tp (prepare,
// then commit) leave the pages C 0.9's mdb_txn_commit leaves (compared
// page by page at every tp), and the file between the two phases is the
// committed one with the meta pages from before. Also when the Go side
// spills. rlmdb's diff_two_phase_commit.
func TestDifferential09TwoPhaseCommit(t *testing.T) {
	o := oracle09(t)
	requireTopOps(t, o)
	for _, v := range twoPhaseVariants {
		o := *o
		o.dirtyLimit = v.dirtyLimit
		p := profile{dbflags: v.dbflags, keys: 300}
		tag := fmt.Sprintf("2pc-%d-%d", v.dbflags, v.dirtyLimit)
		if !runRound(t, &o, &p, 2, nil, 0, twoPhaseScript(false), tag, 64<<20) {
			t.Fatalf("%s: C stopped", tag)
		}
	}
}

// TestDifferential10TwoPhaseCommit: two-phase commit against C 1.0:
// transactions ended by mdb_txn_prepare and then mdb_txn_commit (tp) or
// mdb_txn_abort (ta), and by a commit that mdb_env_rollback takes back
// (rb:0; a refused one, rb:1), at 256 B to 64 KiB pages. Every step
// agrees; at every tp each side's file between the phases is its committed
// file with the meta pages from before, and the committed files hold the
// same pages; after every rollback the meta pages are the same. Also when
// the Go side spills. rlmdb's diff10_two_phase_commit.
func TestDifferential10TwoPhaseCommit(t *testing.T) {
	for _, ps := range []int{256, 1024, 4096, 65536} {
		o := oracle10(t, ps)
		requireTopOps(t, o)
		for _, v := range twoPhaseVariants {
			o := *o
			o.dirtyLimit = v.dirtyLimit
			p := profile{dbflags: v.dbflags, keys: 300, appenddupNodemax: nodemax10(ps)}
			tag := fmt.Sprintf("2pc-%d-%d-%d", ps, v.dbflags, v.dirtyLimit)
			if !runRound(t, &o, &p, 2, nil, 0, twoPhaseScript(true), tag, 64<<20) {
				t.Fatalf("%s: C stopped", tag)
			}
		}
	}
}
