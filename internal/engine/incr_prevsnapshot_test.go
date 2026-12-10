package engine

// Incremental backups with MDB_PREVSNAPSHOT (rlmdb d846177, tests/
// incr_dump.rs prev_snapshot_dumps_and_loads): the dump of an environment
// opened with the flag is one of the previous snapshot (no meta page or
// page of the latest commit), which restores it; a load into an
// environment opened with the flag ends it as a commit does once it has
// written meta pages (an empty or cut stream leaves it), with a lock file
// and without.

import (
	"slices"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

func TestIncrPrevSnapshotDumpsAndLoads(t *testing.T) {
	for _, noLock := range []bool{false, true} {
		dir := t.TempDir()
		src := incrMkdir(t, dir, "src")
		env := incrOpen(t, src, 4096, 0)
		dbs := incrCreateDBs(t, env)
		rng := incrRng(61)
		incrWork(t, env, dbs, &rng, 30)
		base := incrCopy(t, env, dir, "base")
		t0 := lastTxnID(t, env)
		incrWork(t, env, dbs, &rng, 5)
		prev, atPrev := lastTxnID(t, env), incrContents(t, env)
		w := beginW(t, env)
		must(t, w.Put(MainDBI, []byte("latest"), []byte("commit"), 0))
		must(t, w.Commit())
		latest := lastTxnID(t, env)
		if latest != prev+1 {
			t.Fatal(latest, prev)
		}
		full := incrDump(t, env, t0)
		env.Close()
		flags := uint32(format.PrevSnapshot)
		if noLock {
			flags |= format.NoLock
		}
		hasFlag := func(env *Env) bool { return env.Flags()&format.PrevSnapshot != 0 }

		// The dump of the previous snapshot.
		env = incrReopen(t, src, flags)
		if got := lastTxnID(t, env); got != prev {
			t.Fatalf("NoLock %v: the previous snapshot is %d, want %d", noLock, got, prev)
		}
		d := incrDump(t, env, t0)
		env.Close()
		for _, r := range incrRecords(t, d, 4096) {
			if r.txnid > prev {
				t.Fatalf("NoLock %v: a record of txnid %d in the dump of %d", noLock, r.txnid, prev)
			}
		}
		target := incrCopyFile(t, base, dir, "prev")
		incrLoadChain(t, target, d)
		env = incrReopen(t, target, 0)
		if got := lastTxnID(t, env); got != prev {
			t.Fatal(got, prev)
		}
		if got := incrContents(t, env); !slices.Equal(got, atPrev) {
			t.Fatalf("NoLock %v: the restored previous snapshot differs", noLock)
		}
		env.Close()

		// A load with the flag: kept while no meta page is written, ended
		// after.
		target = incrCopyFile(t, base, dir, "flag")
		env = incrReopen(t, target, flags)
		must(t, incrLoad(env, nil))
		if !hasFlag(env) {
			t.Fatal("an empty load ended the flag")
		}
		if err := incrLoad(env, full[:len(full)-2048]); err == nil {
			t.Fatal("a cut load succeeded")
		}
		if !hasFlag(env) {
			t.Fatal("a cut load ended the flag")
		}
		if got := lastTxnID(t, env); got != t0-1 {
			t.Fatalf("after a cut load: %d, want %d", got, t0-1)
		}
		must(t, incrLoad(env, full))
		if hasFlag(env) {
			t.Fatal("the load did not end the flag")
		}
		if got := lastTxnID(t, env); got != latest {
			t.Fatal(got, latest)
		}
		r := beginR(t, env)
		if r.ID() != latest {
			t.Fatal(r.ID(), latest)
		}
		r.Abort()
		w = beginW(t, env)
		if w.ID() != latest+1 {
			t.Fatal(w.ID(), latest+1)
		}
		must(t, w.Put(MainDBI, []byte("after"), []byte("load"), 0))
		must(t, w.Commit())
		env.Close()
		env = incrReopen(t, target, 0)
		if got := lastTxnID(t, env); got != latest+1 {
			t.Fatal(got, latest+1)
		}
		env.Close()
	}
}
