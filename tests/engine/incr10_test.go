package engine

// Incremental backups of LMDB 1.0 environments across C 1.0 and the Go
// engine (mdb_env_incr_dumpfd, mdb_env_incr_loadfd; mdb_dump -i,
// mdb_load -i); rlmdb's interop/tests/incr10.rs:
//
//   - dumps of one environment, written in turns by C 1.0 (cpeer10) and
//     the Go engine, at several txnids and at 256 B, 1 KiB, the OS page
//     size and 64 KiB pages: mdb_dump10 -i and Env.IncrDumpTo write the
//     same bytes where no freed overflow run is involved;
//   - a chain (a C 1.0 copy, then two increments) loaded by the Go engine
//     and by C 1.0's mdb_load -i into copies of the copy: both give the
//     source's data file, byte for byte, which C 1.0's free-list audit and
//     cpeer10 verify accept;
//   - C's walk over free pages (rlmdb KNOWN_C_BUGS.md row 72): after a
//     freed overflow run is partly reused C dumps its stale pages (the Go
//     load refuses them) or fails, and steps over a live run under a stale
//     header; the Go dump holds neither, and C 1.0's mdb_load -i restores
//     the source from it.
//
// What the load checks beyond C when C processes use the environment (row
// 65) is in tests/lockfile (incr10_test.go).

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	eng "github.com/PowerDNS/lmdb-go/internal/engine"
	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/tests/internal/coracle"
)

// runIO runs the C tool name with stdin and returns its exit code, its
// standard output as bytes and its standard error as text.
func runIO(t testing.TB, name string, stdin []byte, args ...string) (int, []byte, string) {
	t.Helper()
	cmd := exec.Command(tool(t, name), args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, out.Bytes(), coracle.Text(errb.String())
}

// mustIO is runIO of a tool that must succeed without a message.
func mustIO(t testing.TB, name string, stdin []byte, args ...string) []byte {
	t.Helper()
	code, out, errs := runIO(t, name, stdin, args...)
	if code != 0 || errs != "" {
		t.Fatalf("%s %v: exit %d: %s", name, args, code, errs)
	}
	return out
}

// mustPeer runs a cpeer10 command that must succeed.
func mustPeer(t testing.TB, args ...string) {
	t.Helper()
	if code, out, errs := run(t, "cpeer10", args...); code != 0 {
		t.Fatalf("cpeer10 %v: exit %d: %s%s", args, code, out, errs)
	}
}

// incrSamePages reports whether two data files hold the same pages: the
// same bytes as far as both go, and only zeros past the shorter one's end
// (a 1.0 writer on Windows grows the file by whole OS pages).
func incrSamePages(a, b []byte) bool {
	n := min(len(a), len(b))
	nonzero := func(r rune) bool { return r != 0 }
	return bytes.Equal(a[:n], b[:n]) && !bytes.ContainsFunc(a[n:], nonzero) && !bytes.ContainsFunc(b[n:], nonzero)
}

func dataFile(dir string) string { return filepath.Join(dir, "data.mdb") }

func readData(t testing.TB, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(dataFile(dir))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// openGo opens the environment at dir with the Go engine, without a lock
// file (no C process uses it meanwhile).
func openGo(t testing.TB, dir string, flags uint32) *eng.Env {
	t.Helper()
	env, err := eng.Open(dir, eng.Options{Flags: format.NoLock | flags, MaxDBs: 8})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// goIncrDump is the Go engine's dump of dir since txnid.
func goIncrDump(t testing.TB, dir string, txnid uint64) []byte {
	t.Helper()
	env := openGo(t, dir, format.ReadOnly)
	defer env.Close()
	var b bytes.Buffer
	if err := env.IncrDumpTo(&b, txnid); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// dumpBoth: mdb_dump10 -i txnid and the Go engine's dump of dir must be
// the same bytes (environments where no stale page is involved, row 72);
// it returns them.
func dumpBoth(t testing.TB, dir string, txnid uint64) []byte {
	t.Helper()
	c := mustIO(t, "mdb_dump10", nil, "-i", strconv.FormatUint(txnid, 10), dir)
	if g := goIncrDump(t, dir, txnid); !bytes.Equal(g, c) {
		t.Fatalf("mdb_dump -i %d: C 1.0's %d bytes and Go's %d differ", txnid, len(c), len(g))
	}
	return c
}

// saneDump reports whether the data pages of a dump of ps-byte pages come
// in file order, each where the one before ends: the walk read no stale
// page as a header (row 72), so the dump restores what the source holds.
func saneDump(dump []byte, ps int) bool {
	l := format.LayoutV10
	off, next := 0, uint64(2)
	for off < len(dump) {
		pgno, _ := format.Get64(dump, off)
		flags, _ := format.Get16(dump, off+l.FlagsOffset())
		pages := uint64(1)
		if flags&format.POverflow != 0 {
			n, _ := format.Get32(dump, off+l.PagesOffset())
			pages = uint64(n)
		}
		if pgno >= 2 {
			if pgno < next || pages == 0 {
				return false
			}
			next = pgno + pages
		}
		off += int(max(pages, 1)) * ps
	}
	return off == len(dump)
}

// goInfo is the newest txnid and the page size of the environment at dir.
func goInfo(t testing.TB, dir string) (txnid uint64, ps int) {
	t.Helper()
	env := openGo(t, dir, format.ReadOnly)
	defer env.Close()
	in, err := env.Info()
	if err != nil {
		t.Fatal(err)
	}
	return in.LastTxnID, env.PageSize()
}

// copy10 is a plain copy of dir by C 1.0's mdb_copy into the new
// directory name next to it.
func copy10(t testing.TB, dir, name string) string {
	t.Helper()
	dst := filepath.Join(filepath.Dir(dir), name)
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	// On Windows C opens the copy target unbuffered (rlmdb KNOWN_C_BUGS.md
	// row 34), which fails for pages smaller than the disk's sectors: the
	// base is the Go engine's copy then (the same bytes). C's failed copy
	// leaves its data file behind, and the copy target must not exist
	// (CREATE_NEW, as in C): start from an empty directory, as rlmdb's
	// copy10 does.
	code, _, errs := runIO(t, "mdb_copy10", nil, dir, dst)
	if code != 0 && runtime.GOOS == "windows" && strings.Contains(errs, "copying failed, error 87 ") {
		t.Logf("SKIPPED: C 1.0's mdb_copy cannot write these pages unbuffered (row 34); the base is Go's copy")
		if err := os.RemoveAll(dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		env := openGo(t, dir, format.ReadOnly)
		defer env.Close()
		if err := env.Copy(dst, 0); err != nil {
			t.Fatal(err)
		}
	} else if code != 0 {
		t.Fatalf("mdb_copy10: exit %d: %s", code, errs)
	}
	return dst
}

// copyOf copies the data file of the copy base into the new directory
// name next to it.
func copyOf(t testing.TB, base, name string) string {
	t.Helper()
	dst := filepath.Join(filepath.Dir(base), name)
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataFile(dst), readData(t, base), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// goKey and goValue are the records of the Go engine's data sets in
// TestIncrChain10: key i of db, its value of n bytes (n > 0) or a short
// one.
func goKey(db string, i int) []byte { return []byte(fmt.Sprintf("%s%05d", db, i)) }

func goValue(db string, i, n int) []byte {
	if n == 0 {
		n = 8 + i%40
	}
	return bytes.Repeat([]byte{db[0] + byte(i%7)}, n)
}

// goWrite runs fn for i from 0 to count-1, perTxn calls in each write
// transaction, on the environment at dir.
func goWrite(t testing.TB, dir, db string, count, perTxn int, fn func(txn *eng.Txn, dbi eng.DBI, i int) error) {
	t.Helper()
	env := openGo(t, dir, 0)
	defer env.Close()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for start := 0; start < count; start += perTxn {
		txn, err := env.BeginTxn(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		dbi, err := txn.OpenDBI([]byte(db), format.Create)
		if err != nil {
			t.Fatal(err)
		}
		for i := start; i < min(start+perTxn, count); i++ {
			if err := fn(txn, dbi, i); err != nil {
				t.Fatal(err)
			}
		}
		if err := txn.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

// incrHistory is one step of the history of TestIncrChain10: C 1.0 and
// the Go engine in turns, perTxn records per transaction. Big values are
// only ever added (a freed overflow run makes the dump read stale pages,
// row 72).
func incrHistory(t testing.TB, dir string, step int, big, perTxn string) {
	t.Helper()
	n, _ := strconv.Atoi(perTxn)
	bigN, _ := strconv.Atoi(big)
	switch step {
	case 0:
		mustPeer(t, "fill", dir, "a", "120", "1", "--big", big, "--per-txn", perTxn)
		goWrite(t, dir, "b", 150, n, func(txn *eng.Txn, dbi eng.DBI, i int) error {
			return txn.Put(dbi, goKey("b", i), goValue("b", i, 0), 0)
		})
	case 1:
		goWrite(t, dir, "b", 150, n, func(txn *eng.Txn, dbi eng.DBI, i int) error {
			if i%3 != 0 {
				return nil
			}
			return txn.Del(dbi, goKey("b", i), nil)
		})
		mustPeer(t, "fill", dir, "c", "100", "3", "--dupsort", "--per-txn", perTxn)
	default:
		mustPeer(t, "delete", dir, "c", "100", "3", "--every", "2", "--dupsort", "--per-txn", perTxn)
		goWrite(t, dir, "d", 60, n, func(txn *eng.Txn, dbi eng.DBI, i int) error {
			n := 0
			if i%4 == 0 {
				n = bigN
			}
			return txn.Put(dbi, goKey("d", i), goValue("d", i, n), 0)
		})
	}
}

// incrLoadChain10 loads the dumps into target, each with C 1.0's
// mdb_load -i from standard input (a pipe) or with the Go engine.
func incrLoadChain10(t testing.TB, cLoads bool, target string, dumps ...[]byte) {
	t.Helper()
	for _, d := range dumps {
		if cLoads {
			mustIO(t, "mdb_load10", d, "-i", target)
			continue
		}
		env := openGo(t, target, 0)
		err := env.IncrLoadFrom(bytes.NewReader(d))
		env.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// assertRestored10: target is the source byte for byte; C 1.0 audits its
// free list and reads its data sets, the Go engine audits it and reads
// its own data sets as in the source.
func assertRestored10(t testing.TB, target, src, big, what string) {
	t.Helper()
	if !incrSamePages(readData(t, target), readData(t, src)) {
		t.Fatalf("%s: the restored file differs from the source", what)
	}
	if err := compareDataFiles(dataFile(target), dataFile(src)); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	mustPeer(t, "check-freelist", target)
	mustPeer(t, "verify", target, "a", "120", "1", "--big", big)
	mustPeer(t, "verify", target, "c", "100", "3", "--dupsort", "--deleted-every", "2")
	for _, db := range []string{"b", "d"} {
		if got, want := goDump(t, target, []byte(db), true), goDump(t, src, []byte(db), true); !equalLines(got, want) {
			t.Fatalf("%s: Go's database %s differs", what, db)
		}
	}
}

func equalLines(a, b []string) bool {
	return strings.Join(a, "\n") == strings.Join(b, "\n")
}

func incrChain10(t *testing.T, ps int) {
	tool(t, "mdb_dump10")
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"create", dir, "67108864", "8"}
	if ps != 0 {
		args = append(args, "--pagesize", strconv.Itoa(ps))
	}
	mustPeer(t, args...)
	_, psize := goInfo(t, dir)
	big := strconv.Itoa(2*psize + 100)
	// Few records per transaction on small pages: a transaction that frees
	// many pages stores its free-list record on overflow pages, and once
	// that is freed the walk reads its stale pages (row 72).
	perTxn := "10"
	if psize < 1024 {
		perTxn = "2"
	}
	what := fmt.Sprintf("page size %d", psize)

	incrHistory(t, dir, 0, big, perTxn)
	base := copy10(t, dir, "base")
	t0, _ := goInfo(t, dir)
	incrHistory(t, dir, 1, big, perTxn)
	t1, _ := goInfo(t, dir)
	inc1 := dumpBoth(t, dir, t0)
	incrHistory(t, dir, 2, big, perTxn)
	t2, _ := goInfo(t, dir)
	inc2 := dumpBoth(t, dir, t1)
	if !saneDump(inc1, psize) || !saneDump(inc2, psize) {
		t.Fatalf("%s: row 72", what)
	}
	// More txnids: the first commit's, one after the base, one before the
	// last, the last and beyond (nothing), and SIZE_MAX.
	for _, id := range []uint64{1, t0 + 1, t2 - 1} {
		dumpBoth(t, dir, id)
	}
	for _, id := range []uint64{t2, t2 + 5, math.MaxUint64} {
		if d := dumpBoth(t, dir, id); len(d) != 0 {
			t.Fatalf("%s: the dump since %d holds %d bytes", what, id, len(d))
		}
	}

	// C's chain loaded by Go, and Go's by C (the dumps are the same bytes).
	for _, cLoads := range []bool{false, true} {
		name := "go-loads"
		if cLoads {
			name = "c-loads"
		}
		target := copyOf(t, base, name)
		incrLoadChain10(t, cLoads, target, inc1, inc2)
		assertRestored10(t, target, dir, big, fmt.Sprintf("%s, %s", what, name))
	}
}

func TestIncrChain10At256BytePages(t *testing.T) { incrChain10(t, 256) }
func TestIncrChain10At1KPages(t *testing.T)      { incrChain10(t, 1024) }
func TestIncrChain10AtOSPages(t *testing.T)      { incrChain10(t, 0) }
func TestIncrChain10At64KPages(t *testing.T)     { incrChain10(t, 65536) }

// noPartialWrite: a write(2) whose buffer runs past the end of a mapping
// fails with EFAULT having written none of it: Windows's WriteFile, and
// QEMU user emulation, which scripts/linux-test.sh says with
// LMDB_TEST_NO_PARTIAL_WRITE (rlmdb's INTEROP_NO_PARTIAL_WRITE, its
// bdde3a0). Native Linux and macOS write up to the fault.
func noPartialWrite() bool {
	return runtime.GOOS == "windows" || os.Getenv("LMDB_TEST_NO_PARTIAL_WRITE") != ""
}

// TestIncrC10RestoresTheSourceFromGosDumpOfAFreedRun (row 72): C 1.0's
// tools build the environment (4 KiB pages, a 25-page value in a named
// database, dropped, then four small commits that reuse the run's first
// pages). C's dump takes the rest of the old value for headers: records of
// page 0x6161616161616161 with 'a's, which the Go load refuses
// (MDB_CORRUPTED) as C's fails at them; with 'e's, whose bytes set
// P_OVERFLOW, a "run" past the file and EFAULT (ERROR_NOACCESS on
// Windows). The Go dump holds the reused pages and nothing of the old
// value, and C 1.0's mdb_load -i makes the copy the source with it.
func TestIncrC10RestoresTheSourceFromGosDumpOfAFreedRun(t *testing.T) {
	for _, fill := range []byte("ae") {
		t.Run(string(fill), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "src")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			value := strings.Repeat(fmt.Sprintf("%02x", fill), 100_000)
			input := "VERSION=3\nformat=bytevalue\ndatabase=big\ntype=btree\nmapsize=10485760\n" +
				"maxreaders=126\ndb_pagesize=4096\nHEADER=END\n 6269676b6579\n " + value + "\nDATA=END\n"
			mustIO(t, "mdb_load10", []byte(input), dir)
			base := copy10(t, dir, "base")
			mustIO(t, "mdb_drop10", nil, "-d", "-s", "big", dir)
			for i := 0; i < 4; i++ {
				mustIO(t, "mdb_load10", []byte(fmt.Sprintf("k%d\nv%d\n", i, i)), "-T", dir)
			}
			code, c, cerr := runIO(t, "mdb_dump10", nil, "-i", "1", dir)
			r := goIncrDump(t, dir, 1)
			if !saneDump(r, 4096) {
				t.Fatal("Go's dump is not sane")
			}
			pages := func(b []byte) [][]byte {
				var out [][]byte
				for len(b) >= 4096 {
					out = append(out, b[:4096])
					b = b[4096:]
				}
				return out
			}
			if fill == 'a' {
				if code != 0 || cerr != "" {
					t.Fatalf("mdb_dump10 -i 1: exit %d: %s", code, cerr)
				}
				garbage := bytes.Repeat([]byte{0x61}, 8)
				var kept []byte
				stale := false
				for _, p := range pages(c) {
					if bytes.Equal(p[:8], garbage) {
						stale = true
						continue
					}
					kept = append(kept, p...)
				}
				if !stale {
					t.Fatal("C's dump holds no stale record")
				}
				// Go's dump is C's without the stale records.
				if !bytes.Equal(kept, r) {
					t.Fatal("Go's dump is not C's without its stale records")
				}
				target := copyOf(t, base, "go-loads-c")
				env := openGo(t, target, 0)
				err := env.IncrLoadFrom(bytes.NewReader(c))
				env.Close()
				if err != format.Corrupted {
					t.Fatalf("Go's load of C's dump: %v, want MDB_CORRUPTED", err)
				}
			} else {
				// The write from the map past its end: EFAULT, on Windows
				// ERROR_NOACCESS.
				errno := 14
				if runtime.GOOS == "windows" {
					errno = 998
				}
				if code != 1 || !strings.Contains(cerr, fmt.Sprintf("mdb_env_incr_dump failed, error %d ", errno)) {
					t.Fatalf("mdb_dump10 -i 1: exit %d: %s", code, cerr)
				}
				// Before the stale "run" C wrote what Go writes. A write
				// copies the run's bytes up to the end of the map first;
				// WriteFile and QEMU's write fail without writing any.
				stale := bytes.Repeat([]byte{0x65}, 8)
				k := -1
				for i, p := range pages(c) {
					if bytes.Equal(p[:8], stale) {
						k = i * 4096
						break
					}
				}
				if k < 0 {
					if !noPartialWrite() {
						t.Fatal("C's dump holds no stale run")
					}
					k = len(c)
				}
				if k == 0 || len(r) <= k || !bytes.Equal(r[:k], c[:k]) {
					t.Fatalf("Go's dump does not begin with C's %d bytes", k)
				}
			}
			target := copyOf(t, base, "c-loads-go")
			incrLoadChain10(t, true, target, r)
			if !incrSamePages(readData(t, target), readData(t, dir)) {
				t.Fatal("C's load of Go's dump differs from the source")
			}
			mustPeer(t, "check-freelist", target)
		})
	}
}

// freePagesOf are the page numbers in the free list of the newest snapshot
// of the environment at dir.
func freePagesOf(t testing.TB, dir string) map[uint64]bool {
	t.Helper()
	env := openGo(t, dir, format.ReadOnly)
	defer env.Close()
	txn, err := env.BeginTxn(nil, format.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer txn.Abort()
	c, err := txn.OpenCursor(eng.FreeDBI)
	if err != nil {
		t.Fatal(err)
	}
	free := map[uint64]bool{}
	for {
		_, v, err := c.Get(nil, nil, format.Next)
		if err == format.NotFound {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n, _ := format.Get64(v, 0)
		for i := uint64(1); i <= n; i++ {
			p, _ := format.Get64(v, int(8*i))
			free[p] = true
		}
	}
	return free
}

// TestIncrC10RestoresALiveRunC10sDumpStepsOver (row 72's other half): a
// free page whose stale overflow header, older than the copy, covers a
// live run written after it (a freed run's head left over while the run's
// pages were reused; written into the file here). C's walk steps over the
// live run, so C's own chain restores a file without it; Go's walk goes on
// page by page, and C 1.0's mdb_load -i of Go's dump restores the source
// (but for the stale page, which is free and no record), which C 1.0
// audits and verifies.
func TestIncrC10RestoresALiveRunC10sDumpStepsOver(t *testing.T) {
	tool(t, "mdb_dump10")
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustPeer(t, "create", dir, "67108864", "8", "--pagesize", "4096")
	mustPeer(t, "fill", dir, "low", "400", "1")
	mustPeer(t, "drop", dir, "low", "--delete")
	mustPeer(t, "fill", dir, "m", "1", "2")
	mustPeer(t, "fill", dir, "n", "1", "3")
	base := copy10(t, dir, "base")
	t0, _ := goInfo(t, dir)
	goWrite(t, dir, "big", 1, 1, func(txn *eng.Txn, dbi eng.DBI, i int) error {
		return txn.Put(dbi, []byte("bigkey"), bytes.Repeat([]byte{'z'}, 262000), 0)
	})
	t1, _ := goInfo(t, dir)

	// The live run and a free page below it.
	free := freePagesOf(t, dir)
	file := readData(t, dir)
	l := format.LayoutV10
	var head, pages uint64
	for p := uint64(2); p < uint64(len(file)/4096) && head == 0; p++ {
		o := int(p) * 4096
		pgno, _ := format.Get64(file, o)
		txnid, _ := format.Get64(file, o+8)
		flags, _ := format.Get16(file, o+l.FlagsOffset())
		n, _ := format.Get32(file, o+l.PagesOffset())
		if !free[p] && pgno == p && flags&format.POverflow != 0 && txnid > t0 {
			head, pages = p, uint64(n)
		}
	}
	if head == 0 {
		t.Fatal("no live overflow run written after the copy")
	}
	var stale uint64
	for p := range free {
		if p < head && p > stale {
			stale = p
		}
	}
	if stale == 0 {
		t.Fatal("no free page below the run")
	}
	at := int(stale) * 4096
	format.Put64(file, at, stale)
	format.Put64(file, at+8, 1)
	format.Put16(file, at+16, 0)
	format.Put16(file, at+l.FlagsOffset(), format.POverflow)
	format.Put32(file, at+l.PagesOffset(), uint32(head+pages-stale))
	if err := os.WriteFile(dataFile(dir), file, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ := goInfo(t, dir); got != t1 {
		t.Fatalf("last txnid %d, want %d", got, t1)
	}

	c := mustIO(t, "mdb_dump10", nil, "-i", strconv.FormatUint(t0, 10), dir)
	r := goIncrDump(t, dir, t0)
	runStart, runEnd := int(head)*4096, int(head+pages)*4096
	// C's chain: the live run is missing.
	cTarget := copyOf(t, base, "c-loads-c")
	incrLoadChain10(t, true, cTarget, c)
	if got := readData(t, cTarget); len(got) >= runEnd && bytes.Equal(got[runStart:runEnd], file[runStart:runEnd]) {
		t.Fatal("C's dump holds the live run")
	}
	// Go's dump, loaded by C 1.0.
	rTarget := copyOf(t, base, "c-loads-go")
	incrLoadChain10(t, true, rTarget, r)
	got := readData(t, rTarget)
	clear(got[at : at+4096])
	clear(file[at : at+4096])
	if !incrSamePages(got, file) {
		t.Fatal("C's load of Go's dump differs from the source")
	}
	mustPeer(t, "check-freelist", rTarget)
	mustPeer(t, "verify", rTarget, "m", "1", "2")
	if got, want := goDump(t, rTarget, []byte("big"), true), goDump(t, dir, []byte("big"), true); !equalLines(got, want) {
		t.Fatal("Go's database big differs")
	}
}
