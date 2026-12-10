// Incremental loads (lmdb's Env.IncrLoadFD) next to C 1.0 processes:
// what the load checks that C's does not (rlmdb KNOWN_C_BUGS.md row 65).
// A C 1.0 reader pinning a snapshot makes the load fail with EBUSY, a C
// 1.0 process that only has the environment open does not, and reads the
// loaded snapshot afterwards (the load publishes it in the lock file); a
// C 1.0 writer makes the load wait. rlmdb's interop/tests/incr10.rs. The
// dumps' bytes against C 1.0's are in tests/engine (incr10_test.go).

package lockfiletest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/lmdb"
	"github.com/PowerDNS/lmdb-go/tests/internal/coracle"
)

// side10 is the C side of LMDB 1.0, for a test whose Go side uses the
// lock file.
func side10(t *testing.T) cside {
	t.Helper()
	for _, c := range sides(t) {
		if c.format == format.V10 {
			return c
		}
	}
	t.Fatal("no C 1.0 side")
	return cside{}
}

// openLmdb10 opens the 1.0 environment at dir with a lock file.
func openLmdb10(t *testing.T, dir string) *lmdb.Env {
	t.Helper()
	env, err := lmdb.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := env.SetMaxDBs(8); err != nil {
		t.Fatal(err)
	}
	if err := env.Open(dir, 0, 0o644); err != nil {
		t.Fatal(err)
	}
	return env
}

// incrSource is a source written by C 1.0 and Go in turns, a C 1.0 copy
// of it, and the Go dump that brings the copy up to date (also written to
// a file) with the source's txnid after it, for the exclusivity tests.
type incrSource struct {
	src, base, dumpFile string
	dump                []byte
	txnid               uint64
}

func makeIncrSource(t *testing.T, c cside) incrSource {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	base := filepath.Join(dir, "base")
	for _, d := range []string{src, base} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, c.peer, "create", src, "67108864", "8")
	mustRun(t, c.peer, "fill", src, "a", "300", "1", "--per-txn", "50")
	mustRun(t, filepath.Join(oracleDir(t), coracle.Exe("mdb_copy10")), src, base)
	t0 := c.lastTxnID(t, src)
	env := openLmdb10(t, src)
	for start := 0; start < 300; start += 50 {
		err := env.Update(func(txn *lmdb.Txn) error {
			db, err := txn.OpenDBI("b", lmdb.Create)
			if err != nil {
				return err
			}
			for i := start; i < start+50; i++ {
				if err := txn.Put(db, []byte(fmt.Sprintf("b%05d", i)), bytes.Repeat([]byte{'b'}, 20+i%100), 0); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	s := incrSource{src: src, base: base, dumpFile: filepath.Join(dir, "dump")}
	if err := env.IncrDump(s.dumpFile, uintptr(t0)); err != nil {
		t.Fatal(err)
	}
	env.Close()
	var err error
	if s.dump, err = os.ReadFile(s.dumpFile); err != nil {
		t.Fatal(err)
	}
	s.txnid = c.lastTxnID(t, src)
	if s.txnid <= t0 {
		t.Fatalf("txnids %d %d", t0, s.txnid)
	}
	return s
}

// target is a copy of the base's data file in a new directory.
func (s incrSource) target(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.base, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.mdb"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// loadFile loads the dump file into env.
func loadFile(t *testing.T, env *lmdb.Env, path string) error {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return env.IncrLoadFD(f.Fd())
}

func samePagesOf(t *testing.T, a, b string) bool {
	t.Helper()
	da, err := os.ReadFile(filepath.Join(a, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := os.ReadFile(filepath.Join(b, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	n := min(len(da), len(db))
	nonzero := func(r rune) bool { return r != 0 }
	return bytes.Equal(da[:n], db[:n]) && !bytes.ContainsFunc(da[n:], nonzero) && !bytes.ContainsFunc(db[n:], nonzero)
}

// TestIncrLoadNextToC10Readers (row 65): a reader of another process (C
// 1.0) pinning a snapshot makes the load fail with EBUSY, changing
// nothing; a process that only has the environment open does not. That
// process's next read transaction reads the loaded snapshot: the load
// published it in the lock file, which that process keeps from being set
// up anew.
func TestIncrLoadNextToC10Readers(t *testing.T) {
	c := side10(t)
	s := makeIncrSource(t, c)
	target := s.target(t)
	before, err := os.ReadFile(filepath.Join(target, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}

	reader := startC(t, c.peer, "hold-reader", target, holdSecs, "--until-stdin").mustBeReady(t)
	env := openLmdb10(t, target)
	if err := loadFile(t, env, s.dumpFile); !lmdb.IsErrnoSys(err, syscall.EBUSY) {
		t.Fatalf("load under a C reader: %v, want EBUSY", err)
	}
	env.Close()
	if after, _ := os.ReadFile(filepath.Join(target, "data.mdb")); !bytes.Equal(after, before) {
		t.Fatal("the refused load changed the file")
	}
	reader.release(t)

	holder := startC(t, c.peer, "hold-env", target, holdSecs, "--until-stdin").mustBeReady(t)
	env = openLmdb10(t, target)
	if err := loadFile(t, env, s.dumpFile); err != nil {
		t.Fatal(err)
	}
	env.Close()
	reader = startC(t, c.peer, "hold-reader", target, holdSecs, "--until-stdin").mustBeReady(t)
	if got := field(t, reader.ready, "txnid"); got != strconv.FormatUint(s.txnid, 10) {
		t.Fatalf("C reads txnid %s after the load, want %d", got, s.txnid)
	}
	reader.release(t)
	mustRun(t, c.peer, "verify", target, "a", "300", "1")
	mustRun(t, c.peer, "check-freelist", target)
	holder.release(t)
	if !samePagesOf(t, target, s.src) {
		t.Fatal("the restored file differs from the source")
	}
}

// TestIncrLoadWaitsForC10Writer (row 65): the load waits for a write
// transaction of another process (C 1.0's hold-writer) to end, holding the
// writer lock itself.
func TestIncrLoadWaitsForC10Writer(t *testing.T) {
	c := side10(t)
	s := makeIncrSource(t, c)
	target := s.target(t)
	writer := startC(t, c.peer, "hold-writer", target, holdSecs, "--until-stdin").mustBeReady(t)
	env := openLmdb10(t, target)
	defer env.Close()
	loaded := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		loaded <- loadFile(t, env, s.dumpFile)
	}()
	select {
	case err := <-loaded:
		t.Fatalf("the load did not wait for the C writer: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	writer.release(t)
	if err := <-loaded; err != nil {
		t.Fatal(err)
	}
	if !samePagesOf(t, target, s.src) {
		t.Fatal("the restored file differs from the source")
	}
	env.Close()
	mustRun(t, c.peer, "verify", target, "a", "300", "1")
	mustRun(t, c.peer, "check-freelist", target)
}

// TestIncrLoadEndsPrevSnapshotForC10 (rlmdb d846177, incr10.rs
// a_load_ends_prev_snapshot_for_other_processes): a load into an
// environment opened with PrevSnapshot ends the flag as a commit does, so
// a C 1.0 reader that opens the environment while the loading handle is
// still open reads the loaded snapshot, not the one before it.
func TestIncrLoadEndsPrevSnapshotForC10(t *testing.T) {
	c := side10(t)
	s := makeIncrSource(t, c)
	target := s.target(t)
	env, err := lmdb.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := env.SetMaxDBs(8); err != nil {
		t.Fatal(err)
	}
	if err := env.Open(target, lmdb.PrevSnapshot, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loadFile(t, env, s.dumpFile); err != nil {
		t.Fatal(err)
	}
	flags, err := env.Flags()
	if err != nil {
		t.Fatal(err)
	}
	if flags&lmdb.PrevSnapshot != 0 {
		t.Fatal("the load did not end PrevSnapshot")
	}
	reader := startC(t, c.peer, "hold-reader", target, holdSecs, "--until-stdin").mustBeReady(t)
	if got := field(t, reader.ready, "txnid"); got != strconv.FormatUint(s.txnid, 10) {
		t.Fatalf("C reads txnid %s after the load, want %d", got, s.txnid)
	}
	reader.release(t)
	env.Close()
	if !samePagesOf(t, target, s.src) {
		t.Fatal("the restored file differs from the source")
	}
}
