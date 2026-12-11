// lmdb's opt-in feature split-freelist against rlmdb and C: a Go writer
// with the feature leaves the same data file as rlmdb with it, byte for
// byte (rlmdb's mdb_drop tool with RLMDB_FEATURES=split-freelist empties
// the main DB of one copy, Go of the other), and C of the file's format
// audits and reads the files a split commit leaves (the free list's
// records, both meta pages). The feature is rlmdb's own, so the C oracle
// for the bytes is rlmdb (rlmdb tests/split_freelist.rs checks the same
// records and meta pages by value; internal/engine/splitfreelist_test.go
// ports it).

package lockfiletest

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// rlmdbTools is rlmdb's tools binary (rtools, in rlmdb's release build),
// or the test is skipped.
func rlmdbTools(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("RLMDB_DIR")
	if dir == "" {
		t.Skip("rlmdb's tools not found: set RLMDB_DIR (an rlmdb checkout with a release build)")
	}
	bin := filepath.Join(dir, "target", "release", "rtools")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("rlmdb's tools not found: %v (cargo build --release in RLMDB_DIR)", err)
	}
	return bin
}

// rlmdbDrop empties the main DB of env with rlmdb's mdb_drop, with the
// features features (RLMDB_FEATURES; "" for none).
func rlmdbDrop(t *testing.T, tools, env, features string) {
	t.Helper()
	cmd := exec.Command(tools, "mdb_drop", env)
	cmd.Env = append(os.Environ(), "RLMDB_IGNORE_ENV=", "RLMDB_FEATURES="+features)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rlmdb mdb_drop %s: %v: %s", env, err, out)
	}
}

// splitEnv opens env with the port, with split-freelist on (split) or off,
// reading no environment variables.
func splitEnv(t *testing.T, env string, split bool) *lmdb.Env {
	t.Helper()
	e, err := lmdb.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SetReadEnvironment(false); err != nil {
		t.Fatal(err)
	}
	if split {
		if err := e.EnableFeature("split-freelist"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Open(env, 0, 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

// splitFill puts count values of 3 pages each (round round) from key from
// on into env's main DB, in one commit, with the port.
func splitFill(t *testing.T, env string, from, count int, round byte) {
	t.Helper()
	e := splitEnv(t, env, false)
	defer e.Close()
	ps := pageSizeOf(t, e)
	err := e.Update(func(txn *lmdb.Txn) error {
		dbi, err := txn.OpenRoot(0)
		if err != nil {
			return err
		}
		for i := from; i < from+count; i++ {
			v := bytes.Repeat([]byte{round, byte(i)}, 3*ps/2)
			if err := txn.Put(dbi, []byte(fmt.Sprintf("k%06d", i)), v, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pageSizeOf is env's page size.
func pageSizeOf(t *testing.T, e *lmdb.Env) int {
	t.Helper()
	st, err := e.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return int(st.PSize)
}

// goDrop empties the main DB of env with the port, split-freelist on or
// off, through a prepared transaction; it returns the ID the transaction
// had while open and the one Prepare reported.
func goDrop(t *testing.T, env string, split bool) (uint64, uint64) {
	t.Helper()
	e := splitEnv(t, env, split)
	defer e.Close()
	var openID, id uintptr
	err := e.Update(func(txn *lmdb.Txn) error {
		dbi, err := txn.OpenRoot(0)
		if err != nil {
			return err
		}
		if err := txn.Drop(dbi, false); err != nil {
			return err
		}
		openID = txn.ID()
		if err := txn.Prepare(); err != nil {
			return err
		}
		id = txn.ID()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return uint64(openID), uint64(id)
}

// removeClones removes the environments cloneEnv made, which can be
// hundreds of MiB at 16 KiB pages.
func removeClones(t *testing.T, envs ...string) {
	t.Helper()
	for _, env := range envs {
		if err := os.RemoveAll(filepath.Dir(env)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSplitFreelistFilesAsRlmdb: a commit with split-freelist that frees
// many pages (the main DB emptied) leaves rlmdb's data file byte for byte,
// in both formats and at several 1.0 page sizes, also over a free list
// that earlier split commits left; C of the file's format audits the
// files and reads them (the IDs and the empty main DB). Without the
// feature the same commit is an ordinary one, as C's.
func TestSplitFreelistFilesAsRlmdb(t *testing.T) {
	tools := rlmdbTools(t)
	for _, c := range sides(t) {
		pageSizes := []int{0}
		if c.format == format.V10 {
			pageSizes = []int{0, 512, 1024, 4096}
		}
		for _, ps := range pageSizes {
			t.Run(fmt.Sprintf("%v/%d", c.format, ps), func(t *testing.T) {
				env := filepath.Join(t.TempDir(), "env")
				if err := os.Mkdir(env, 0o755); err != nil {
					t.Fatal(err)
				}
				e, err := lmdb.NewEnv()
				if err != nil {
					t.Fatal(err)
				}
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(e.SetReadEnvironment(false))
				must(e.SetFormat(lmdb.Format(c.format)))
				must(e.SetPageSize(ps))
				must(e.SetMapSize(256 << 20))
				must(e.Open(env, 0, 0o644))
				psize := pageSizeOf(t, e)
				maxfree := psize/8 - 3 // about maxfree_1pg
				must(e.Close())

				// Rounds of fills and drops, each round on the files the last
				// one left; each drop frees about 2.5, 3.5, ... records' worth
				// of pages. With pages above 4 KiB (0.9 on 16 KiB systems)
				// that is a lot of data: two rounds.
				rounds := 4
				if psize > 4096 {
					rounds = 2
				}
				splits := 0
				for round := range rounds {
					count := maxfree*(5+2*round)/8 + round
					splitFill(t, env, 0, count, byte(round+2))
					if round == 0 {
						// Without the feature: one record, as C writes it.
						plain, other := cloneEnv(t, env), cloneEnv(t, env)
						rlmdbDrop(t, tools, plain, "")
						if openID, id := goDrop(t, other, false); openID != id {
							t.Fatalf("without the feature: %d, then %d", openID, id)
						}
						sameDataFile(t, "without the feature", plain, other)
						removeClones(t, plain, other)
					}
					theirs, ours := cloneEnv(t, env), cloneEnv(t, env)
					rlmdbDrop(t, tools, theirs, "split-freelist")
					openID, id := goDrop(t, ours, true)
					if id != openID {
						splits++
					}
					sameDataFile(t, fmt.Sprintf("round %d (%d to %d)", round, openID, id), theirs, ours)
					c.cAudit(t, fmt.Sprintf("round %d", round), ours, id, 0)
					// The next round builds on these files.
					data, err := os.ReadFile(filepath.Join(ours, "data.mdb"))
					must(err)
					must(os.WriteFile(filepath.Join(env, "data.mdb"), data, 0o644))
					must(os.Remove(filepath.Join(env, "lock.mdb")))
					removeClones(t, theirs, ours)
				}
				if splits != rounds {
					t.Fatalf("%d of %d drops split", splits, rounds)
				}
				// C writes on after split commits: a fill, audited.
				mustRun(t, c.peer, "fill", env, "-", "20", "7")
				mustRun(t, c.peer, "check-freelist", env)
			})
		}
	}
}
