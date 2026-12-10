// Two-phase commit (lmdb's Txn.Prepare and Env.Rollback) next to C
// processes of both releases: C reads and audits the environment between
// the phases, after a rollback and after a process died prepared; a C
// reader of the snapshot stops a rollback (rlmdb KNOWN_C_BUGS.md row 63);
// C writes on the rolled-back environment. rlmdb's tests/two_phase.rs.

package lockfiletest

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/lockfile"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// preparedHelperEnv makes this test binary a process that prepares a
// write transaction on the environment it names and waits (runPreparedHelper).
const preparedHelperEnv = "LOCKFILETEST_PREPARED_ENV"

// goExtra is what the Go side writes over the C data set: keys outside it
// (C's verify then fails: the main DB must hold nothing else) with values
// big enough to take overflow pages.
func goExtra(txn *lmdb.Txn) error {
	for i := 0; i < 8; i++ {
		if err := txn.Put(lmdb.DBI(1), []byte(fmt.Sprintf("zz-go-%d", i)), make([]byte, 9000+i), 0); err != nil {
			return err
		}
	}
	return nil
}

// hasGoExtra reports whether the newest snapshot holds goExtra's keys,
// and its txnid.
func hasGoExtra(t *testing.T, env *lmdb.Env) (bool, uint64) {
	t.Helper()
	var found bool
	var id uint64
	err := env.View(func(txn *lmdb.Txn) error {
		id = uint64(txn.ID())
		_, err := txn.Get(lmdb.DBI(1), []byte("zz-go-0"))
		found = err == nil
		if lmdb.IsNotFound(err) {
			return nil
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found, id
}

func isErrno(err error, want lmdb.Errno) bool {
	var e *lmdb.OpError
	return errors.As(err, &e) && e.Errno == want
}

// TestTwoPhaseWithC: Go prepares; C sees the snapshot before and its
// audit passes; Go commits; a C reader of the new snapshot stops a
// rollback; once it is gone, Go rolls back; C reads the snapshot before,
// its audit passes, and C commits on it, with the rolled-back txnid.
func TestTwoPhaseWithC(t *testing.T) {
	for _, c := range sides(t) {
		env, last := c.newEnv(t)
		genv, err := lmdb.NewEnv()
		if err != nil {
			t.Fatal(err)
		}
		if err := genv.Open(env, 0, 0o644); err != nil {
			t.Fatalf("%s: Open: %v", c.format, err)
		}

		runtime.LockOSThread()
		txn, err := genv.BeginTxn(nil, 0)
		if err == nil {
			err = goExtra(txn)
		}
		if err == nil {
			err = txn.Prepare()
		}
		if err != nil {
			t.Fatalf("%s: prepare: %v", c.format, err)
		}
		if got := c.lastTxnID(t, env); got != last {
			t.Fatalf("%s: C sees txnid %d between the phases, want %d", c.format, got, last)
		}
		mustRun(t, c.peer, "verify", env, "-", "20", "1")
		mustRun(t, c.peer, "check-freelist", env)
		err = txn.Commit()
		runtime.UnlockOSThread()
		if err != nil {
			t.Fatalf("%s: commit: %v", c.format, err)
		}
		if got := c.lastTxnID(t, env); got != last+1 {
			t.Fatalf("%s: C sees txnid %d after the commit, want %d", c.format, got, last+1)
		}
		mustRun(t, c.peer, "check-freelist", env)

		holder := startC(t, c.peer, "hold-reader", env, holdSecs, "--until-stdin").mustBeReady(t)
		if got := field(t, holder.ready, "txnid"); got != strconv.FormatUint(last+1, 10) {
			t.Fatalf("%s: C reader at %s, want %d", c.format, got, last+1)
		}
		if err := genv.Rollback(uintptr(last + 1)); !isErrno(err, lmdb.CantRollback) {
			t.Fatalf("%s: rollback under a C reader: %v, want MDB_CANT_ROLLBACK", c.format, err)
		}
		if found, id := hasGoExtra(t, genv); !found || id != last+1 {
			t.Fatalf("%s: after a refused rollback: found %v at %d", c.format, found, id)
		}
		holder.release(t)
		if err := genv.Rollback(uintptr(last + 1)); err != nil {
			t.Fatalf("%s: rollback: %v", c.format, err)
		}
		if got := c.lastTxnID(t, env); got != last {
			t.Fatalf("%s: C sees txnid %d after the rollback, want %d", c.format, got, last)
		}
		mustRun(t, c.peer, "verify", env, "-", "20", "1")
		mustRun(t, c.peer, "check-freelist", env)
		if found, id := hasGoExtra(t, genv); found || id != last {
			t.Fatalf("%s: Go after the rollback: found %v at %d", c.format, found, id)
		}

		// C writes on it (filling again commits the same items).
		mustRun(t, c.peer, "fill", env, "-", "20", "1")
		if got := c.lastTxnID(t, env); got != last+1 {
			t.Fatalf("%s: C's commit after the rollback at %d, want %d", c.format, got, last+1)
		}
		mustRun(t, c.peer, "verify", env, "-", "20", "1")
		mustRun(t, c.peer, "check-freelist", env)
		if found, id := hasGoExtra(t, genv); found || id != last+1 {
			t.Fatalf("%s: Go after C's commit: found %v at %d", c.format, found, id)
		}
		genv.Close()
	}
}

// TestPreparedProcessKilled: a Go process that dies between the phases
// leaves the snapshot before, with no page lost (C's audit); where the
// writer lock is recovered from a dead owner, C then writes.
func TestPreparedProcessKilled(t *testing.T) {
	robust := runtime.GOOS == "linux" || runtime.GOOS == "freebsd" || runtime.GOOS == "illumos" ||
		runtime.GOOS == "solaris" || runtime.GOOS == "windows"
	if os.Getenv("LMDB_TEST_NO_ROBUST_MUTEX") != "" {
		robust = false
	}
	for _, c := range sides(t) {
		env, last := c.newEnv(t)
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), preparedHelperEnv+"="+env)
		p := spawn(t, cmd).mustBeReady(t)
		if got := field(t, p.ready, "txnid"); got != strconv.FormatUint(last+1, 10) {
			t.Fatalf("%s: prepared txnid %s, want %d", c.format, got, last+1)
		}
		mustRun(t, c.peer, "verify", env, "-", "20", "1")
		p.kill()
		if got := c.lastTxnID(t, env); got != last {
			t.Fatalf("%s: C sees txnid %d after the prepared process died, want %d", c.format, got, last)
		}
		mustRun(t, c.peer, "verify", env, "-", "20", "1")
		mustRun(t, c.peer, "check-freelist", env)
		if !robust && c.layout.Objects != lockfile.SysVSemaphores {
			// Named semaphores stay taken when the holder dies, in C too.
			continue
		}
		mustRun(t, c.peer, "fill", env, "db4", "10", "4")
		mustRun(t, c.peer, "verify", env, "db4", "10", "4")
		mustRun(t, c.peer, "check-freelist", env)
	}
}

// runPreparedHelper is the process of TestPreparedProcessKilled: it opens
// env, prepares a transaction with goExtra's keys, prints READY with its
// txnid, and waits for stdin (the test kills it there).
func runPreparedHelper(env string) int {
	genv, err := lmdb.NewEnv()
	if err == nil {
		err = genv.Open(env, 0, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "prepared helper: open:", err)
		return 3
	}
	runtime.LockOSThread()
	txn, err := genv.BeginTxn(nil, 0)
	if err == nil {
		err = goExtra(txn)
	}
	if err == nil {
		err = txn.Prepare()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "prepared helper:", err)
		return 3
	}
	fmt.Printf("READY txnid=%d pid=%d\n", txn.ID(), os.Getpid())
	bufio.NewReader(os.Stdin).ReadString('\n')
	txn.Abort()
	return 0
}
