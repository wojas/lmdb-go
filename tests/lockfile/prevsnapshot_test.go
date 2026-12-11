// lmdb's PrevSnapshot (LMDB 1.0's MDB_PREVSNAPSHOT) against C: the files
// a commit on the previous snapshot leaves (plain, prepared, rolled back,
// a rollback while the flag lasts and a commit after it, a compacting
// copy) are C 1.0's byte for byte (cpeer10 with --prevsnapshot), and C
// 0.9 audits and reads the 0.9 ones; C peers wait for the first commit of
// a Go writer on the previous snapshot and then see it, and a Go
// read-only handle with the flag next to a C process leaves the lock file
// alone, so C's next commit builds on the latest snapshot. Where C 1.0
// behaves otherwise (rlmdb KNOWN_C_BUGS.md rows 67 to 71) the Go side is
// checked against rlmdb's decision. rlmdb's rlmdb-capi/tests/
// capi_prevsnapshot.rs and tests/prev_snapshot.rs.

package lockfiletest

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// prevData are the data options of the C fills of these tests: values big
// enough for a few pages per commit.
var prevData = []string{"--valsize", "900"}

// prevItem is one item of a C data set (cpeer gen).
type prevItem struct{ key, value []byte }

// genItems are items 0 to n-1 of seed's data set with prevData, as C's
// fill puts them (cpeer gen).
func genItems(t *testing.T, peer string, seed, n int) []prevItem {
	t.Helper()
	items := make([]prevItem, n)
	for i := range items {
		out := mustRun(t, peer, append([]string{"gen", strconv.Itoa(seed), strconv.Itoa(i)}, prevData...)...)
		k, err := hex.DecodeString(field(t, out, "key"))
		if err != nil {
			t.Fatal(err)
		}
		v, err := hex.DecodeString(field(t, out, "value0"))
		if err != nil {
			t.Fatal(err)
		}
		items[i] = prevItem{k, v}
	}
	return items
}

// prevBase is a new environment made by C: two commits, the data sets of
// seeds 1 and 2 with prevData (txnids 1 and 2).
func (c cside) prevBase(t *testing.T) string {
	t.Helper()
	env := filepath.Join(t.TempDir(), "env")
	if err := os.Mkdir(env, 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, c.peer, "create", env, "67108864", "4")
	mustRun(t, c.peer, append([]string{"fill", env, "-", "20", "1"}, prevData...)...)
	mustRun(t, c.peer, append([]string{"fill", env, "-", "20", "2"}, prevData...)...)
	if got := c.lastTxnID(t, env); got != 2 {
		t.Fatalf("%s: base at txnid %d, want 2", c.format, got)
	}
	return env
}

// cloneEnv copies the data file of env into a new directory.
func cloneEnv(t *testing.T, env string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(env, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "env")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.mdb"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// sameDataFile fails the test unless the data files of a (the reference:
// C's or rlmdb's) and b (the Go side's) are equal.
func sameDataFile(t *testing.T, what, a, b string) {
	t.Helper()
	da, err := os.ReadFile(filepath.Join(a, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := os.ReadFile(filepath.Join(b, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(da, db) {
		t.Errorf("%s: the Go side left another data file than the reference (%d and %d bytes)", what, len(db), len(da))
	}
}

// openPort opens env with the port (package lmdb).
func openPort(t *testing.T, env string, flags uint) *lmdb.Env {
	t.Helper()
	e, err := lmdb.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Open(env, flags, 0o644); err != nil {
		t.Fatalf("Open(%#x): %v", flags, err)
	}
	return e
}

// putItems puts items into the main DB of txn, in order.
func putItems(txn *lmdb.Txn, items []prevItem) error {
	for _, it := range items {
		if err := txn.Put(lmdb.DBI(1), it.key, it.value, 0); err != nil {
			return err
		}
	}
	return nil
}

// goStat is the newest txnid and the main DB's entries, as Go sees them.
func goStat(t *testing.T, env *lmdb.Env) (uint64, uint64) {
	t.Helper()
	info, err := env.Info()
	if err != nil {
		t.Fatal(err)
	}
	st, err := env.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.LastTxnID), st.Entries
}

// cAudit has C audit env and checks that C sees txnid and entries.
func (c cside) cAudit(t *testing.T, what, env string, txnid, entries uint64) {
	t.Helper()
	mustRun(t, c.peer, "check-freelist", env)
	out := mustRun(t, c.peer, "stat", env)
	if got := atoi(t, field(t, out, "last_txnid")); got != txnid {
		t.Errorf("%s %s: C sees txnid %d, want %d", c.format, what, got, txnid)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "db=- ") {
			if got := atoi(t, field(t, line, "entries")); got != entries {
				t.Errorf("%s %s: C sees %d entries, want %d", c.format, what, got, entries)
			}
		}
	}
}

// TestPrevSnapshotFilesAsC: the files a Go writer on the previous snapshot
// leaves are C 1.0's (cpeer10 --prevsnapshot) byte for byte, and C of each
// format audits and reads them: a commit, a prepared commit and its
// rollback, a rollback while the flag lasts and a commit after it, a
// compacting copy. (Plain copies differ on purpose: rlmdb row 69.)
func TestPrevSnapshotFilesAsC(t *testing.T) {
	for _, c := range sides(t) {
		base := c.prevBase(t)
		items := genItems(t, c.peer, 3, 20)
		v10 := c.format == format.V10
		// C 1.0 does each step on its clone (C 0.9 has no MDB_PREVSNAPSHOT).
		cRun := func(env string, args ...string) {
			t.Helper()
			if v10 {
				mustRun(t, c.peer, args...)
			}
		}
		fillArgs := func(env string, prev bool) []string {
			a := append([]string{"fill", env, "-", "20", "3"}, prevData...)
			if prev {
				a = append(a, "--prevsnapshot")
			}
			return a
		}

		// A commit on the previous snapshot: data sets 1 and 3.
		cEnv, gEnv := cloneEnv(t, base), cloneEnv(t, base)
		cRun(cEnv, fillArgs(cEnv, true)...)
		g := openPort(t, gEnv, lmdb.PrevSnapshot)
		if err := g.Update(func(txn *lmdb.Txn) error { return putItems(txn, items) }); err != nil {
			t.Fatal(err)
		}
		if id, n := goStat(t, g); id != 2 || n != 40 {
			t.Errorf("%s: after the commit: txnid %d, %d entries, want 2 and 40", c.format, id, n)
		}
		g.Close()
		if v10 {
			sameDataFile(t, "commit", cEnv, gEnv)
		}
		c.cAudit(t, "commit", gEnv, 2, 40)

		// A prepared commit on the previous snapshot, then its rollback.
		cEnv, gEnv = cloneEnv(t, base), cloneEnv(t, base)
		if v10 {
			p := startC(t, c.peer, append(append([]string{"prepare", cEnv, holdSecs, "-", "20", "3"}, prevData...),
				"--prevsnapshot", "--until-stdin")...).mustBeReady(t)
			if got := field(t, p.ready, "txnid"); got != "2" {
				t.Fatalf("C prepared txnid %s, want 2", got)
			}
			p.release(t)
		}
		g = openPort(t, gEnv, lmdb.PrevSnapshot)
		runtime.LockOSThread()
		txn, err := g.BeginTxn(nil, 0)
		if err == nil {
			err = putItems(txn, items)
		}
		if err == nil {
			err = txn.Prepare()
		}
		if err == nil {
			if id := txn.ID(); id != 2 {
				t.Errorf("%s: prepared ID %d, want 2", c.format, id)
			}
			err = txn.Commit()
		}
		runtime.UnlockOSThread()
		if err != nil {
			t.Fatalf("%s: prepared commit: %v", c.format, err)
		}
		if v10 {
			sameDataFile(t, "prepared commit", cEnv, gEnv)
		}
		cRun(cEnv, "rollback", cEnv, "2")
		if err := g.Rollback(2); err != nil {
			t.Fatalf("%s: rollback of the prepared commit: %v", c.format, err)
		}
		if id, n := goStat(t, g); id != 1 || n != 20 {
			t.Errorf("%s: after the rollback: txnid %d, %d entries, want 1 and 20", c.format, id, n)
		}
		g.Close()
		if v10 {
			sameDataFile(t, "prepared commit rolled back", cEnv, gEnv)
		}
		c.cAudit(t, "prepared commit rolled back", gEnv, 1, 20)

		// A rollback while the flag lasts (of the newest commit, the
		// reported txnid plus one), then a commit. C 1.0 keeps the flag
		// (row 71), so its commit runs in a new process.
		cEnv, gEnv = cloneEnv(t, base), cloneEnv(t, base)
		cRun(cEnv, "rollback", cEnv, "2", "--prevsnapshot")
		g = openPort(t, gEnv, lmdb.PrevSnapshot)
		info, err := g.Info()
		if err != nil || info.LastTxnID != 1 {
			t.Fatalf("%s: reported txnid %d (%v), want 1", c.format, info.LastTxnID, err)
		}
		if err := g.Rollback(uintptr(info.LastTxnID + 1)); err != nil {
			t.Fatalf("%s: rollback with the flag: %v", c.format, err)
		}
		if v10 {
			sameDataFile(t, "rollback with the flag", cEnv, gEnv)
		}
		c.cAudit(t, "rollback with the flag", gEnv, 1, 20)
		cRun(cEnv, fillArgs(cEnv, false)...)
		if err := g.Update(func(txn *lmdb.Txn) error { return putItems(txn, items) }); err != nil {
			t.Fatal(err)
		}
		g.Close()
		if v10 {
			sameDataFile(t, "commit after the rollback with the flag", cEnv, gEnv)
		}
		c.cAudit(t, "commit after the rollback with the flag", gEnv, 2, 40)

		// A compacting copy of the previous snapshot.
		cEnv, gEnv = cloneEnv(t, base), cloneEnv(t, base)
		cCopy, gCopy := filepath.Join(t.TempDir(), "copy"), filepath.Join(t.TempDir(), "copy")
		for _, d := range []string{cCopy, gCopy} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cRun(cEnv, "copy", cEnv, cCopy, "--compact", "--prevsnapshot")
		g = openPort(t, gEnv, lmdb.PrevSnapshot|lmdb.Readonly)
		if err := g.CopyFlag(gCopy, lmdb.CopyCompact); err != nil {
			t.Fatal(err)
		}
		g.Close()
		if v10 {
			sameDataFile(t, "compacting copy", cCopy, gCopy)
		}
		c.cAudit(t, "compacting copy", gCopy, 1, 20)
	}
}

// mutexesOutliveLastUser: the shared locks are mutexes in the lock file,
// which outlive the last process that closes the environment. On FreeBSD
// they are mutexes there too, but the kernel destroys them with the lock
// file's last mapping (rlmdb KNOWN_C_BUGS.md row 81).
var mutexesOutliveLastUser = runtime.GOOS == "linux" || runtime.GOOS == "android" ||
	runtime.GOOS == "illumos" || runtime.GOOS == "solaris"

// TestPrevSnapshotCWaitsForTheFirstCommit: a Go writer on the previous
// snapshot keeps the lock file's exclusive lock until its first commit: a
// C reader that opens meanwhile waits, then reads that commit, whose txnid
// the commit published (C 1.0 publishes the previous snapshot's: rlmdb
// row 67). Where the lock objects are mutexes in the lock file that
// outlive their last user (mutexesOutliveLastUser), a Go handle that
// closes holding the lock leaves the latest snapshot to the C reader that
// waited (C 1.0 leaves it the previous one: row 70); where the last user
// removes semaphores, C's open then fails (row 47). On FreeBSD the kernel
// destroys the mutexes with the lock file's last mapping, and the C reader
// that waited fails its first lock with EINVAL, as next to a C holder
// (row 81): skipped there, as in rlmdb.
func TestPrevSnapshotCWaitsForTheFirstCommit(t *testing.T) {
	for _, c := range sides(t) {
		env := c.prevBase(t)
		g := openPort(t, env, lmdb.PrevSnapshot)
		r := startC(t, c.peer, "hold-reader", env, holdSecs, "--until-stdin")
		if r.waitReady(t, 500*time.Millisecond) {
			t.Fatalf("%s: the C reader opened next to a PrevSnapshot writer", c.format)
		}
		items := genItems(t, c.peer, 3, 5)
		if err := g.Update(func(txn *lmdb.Txn) error { return putItems(txn, items) }); err != nil {
			t.Fatal(err)
		}
		r.mustBeReady(t)
		if got := field(t, r.ready, "txnid"); got != "2" {
			t.Errorf("%s: the C reader that waited reads txnid %s, want the commit's 2", c.format, got)
		}
		r.release(t)
		g.Close()
		c.cAudit(t, "first commit", env, 2, 25)

		if !mutexesOutliveLastUser {
			if runtime.GOOS == "freebsd" {
				t.Logf("%s: skipped the handles that close while C waits: "+
					"the kernel destroys the mutexes with the last mapping (rlmdb KNOWN_C_BUGS.md row 81)", c.format)
			}
			continue
		}
		for _, flags := range []uint{lmdb.PrevSnapshot | lmdb.Readonly, lmdb.PrevSnapshot} {
			g := openPort(t, env, flags)
			r := startC(t, c.peer, "hold-reader", env, holdSecs, "--until-stdin")
			if r.waitReady(t, 500*time.Millisecond) {
				t.Fatalf("%s %#x: the C reader opened next to the PrevSnapshot handle", c.format, flags)
			}
			if flags&lmdb.Readonly == 0 {
				runtime.LockOSThread()
				txn, err := g.BeginTxn(nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				txn.Abort()
				runtime.UnlockOSThread()
			}
			g.Close()
			r.mustBeReady(t)
			if got := field(t, r.ready, "txnid"); got != "2" {
				t.Errorf("%s %#x: after the handle closed, the C reader reads txnid %s, want the latest 2", c.format, flags, got)
			}
			r.release(t)
		}
	}
}

// TestPrevSnapshotReadOnlyNextToC: a Go writer with the flag next to a C
// process fails with MDB_ENV_BUSY; a Go read-only handle with the flag may
// share the environment: its readers take the previous snapshot and pin
// it, and it leaves the lock file alone, so C's next commit builds on the
// latest snapshot (C 1.0's read-only handle publishes the previous one,
// and that commit overwrites the latest one: rlmdb row 68).
func TestPrevSnapshotReadOnlyNextToC(t *testing.T) {
	for _, c := range sides(t) {
		env := c.prevBase(t)
		holder := startC(t, c.peer, "hold-env", env, holdSecs, "--until-stdin").mustBeReady(t)
		e, err := lmdb.NewEnv()
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Open(env, lmdb.PrevSnapshot, 0o644); !lmdb.IsErrno(err, lmdb.EnvBusy) {
			t.Fatalf("%s: a PrevSnapshot writer next to C: %v, want MDB_ENV_BUSY", c.format, err)
		}
		e.Close()
		g := openPort(t, env, lmdb.PrevSnapshot|lmdb.Readonly)
		txn, err := g.BeginTxn(nil, lmdb.Readonly)
		if err != nil {
			t.Fatal(err)
		}
		if txn.ID() != 1 {
			t.Errorf("%s: the Go reader reads txnid %d, want 1", c.format, txn.ID())
		}
		if got := readersInC(t, c.peer, env)[os.Getpid()]; got != "1" {
			t.Errorf("%s: C sees the Go reader at %q, want 1", c.format, got)
		}
		mustRun(t, c.peer, append([]string{"fill", env, "-", "20", "4"}, prevData...)...)
		c.cAudit(t, "C's commit next to a Go PrevSnapshot reader", env, 3, 60)
		st, err := txn.Stat(lmdb.DBI(1))
		if err != nil || st.Entries != 20 {
			t.Errorf("%s: the pinned snapshot: %d entries (%v), want 20", c.format, st.Entries, err)
		}
		txn.Abort()
		// Each read transaction takes the previous snapshot of the moment.
		if err := g.View(func(txn *lmdb.Txn) error {
			if txn.ID() != 2 {
				return fmt.Errorf("reader at %d, want 2", txn.ID())
			}
			return nil
		}); err != nil {
			t.Errorf("%s: %v", c.format, err)
		}
		g.Close()
		holder.release(t)
		c.cAudit(t, "after the Go reader", env, 3, 60)
	}
}
