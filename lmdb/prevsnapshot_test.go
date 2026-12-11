package lmdb

// PrevSnapshot (LMDB 1.0's MDB_PREVSNAPSHOT) in environments of both
// formats: the previous snapshot until the first commit, the exclusive
// lock until then, EnvBusy for a writer that is not alone, read-only
// handles alone and next to other processes, NoLock handles, copies, and
// two-phase commit (a prepared transaction's Commit ends the flag as a
// plain commit does, and so does a Rollback). rlmdb's tests/prev_snapshot.rs;
// the other process is this test binary run again (the "peer" helper).
// C reads the files and C 1.0 writes the same ones: tests/lockfile
// prevsnapshot_test.go.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var prevFormats = []Format{V09, V10}

// openPrev opens a new handle of the environment at dir with flags (and
// NoSync), with a map of 64 MiB.
func openPrev(dir string, f Format, flags uint) (*Env, error) {
	env, err := NewEnv()
	if err != nil {
		return nil, err
	}
	if err := env.SetFormat(f); err == nil {
		err = env.SetMapSize(64 << 20)
	}
	if err == nil {
		err = env.Open(dir, flags|NoSync, 0o644)
	}
	if err != nil {
		env.Close()
		return nil, err
	}
	return env, nil
}

func mustOpenPrev(t *testing.T, dir string, f Format, flags uint) *Env {
	t.Helper()
	env, err := openPrev(dir, f, flags)
	if err != nil {
		t.Fatalf("%v: Open(%#x): %v", f, flags, err)
	}
	return env
}

// putPrev commits key = value in the main DB.
func putPrev(t *testing.T, env *Env, key, value string) {
	t.Helper()
	must(t, env.Update(func(txn *Txn) error {
		return txn.Put(1, []byte(key), []byte(value), 0)
	}))
}

// contents is "key=value ..." of the main DB in a read transaction, and
// its ID.
func contents(env *Env) (string, uint64, error) {
	var items []string
	var id uint64
	err := env.View(func(txn *Txn) error {
		id = uint64(txn.ID())
		c, err := txn.OpenCursor(1)
		if err != nil {
			return err
		}
		defer c.Close()
		for {
			k, v, err := c.Get(nil, nil, Next)
			if IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			items = append(items, string(k)+"="+string(v))
		}
	})
	return strings.Join(items, " "), id, err
}

// wantContents checks contents(env).
func wantContents(t *testing.T, env *Env, want string, wantID uint64) {
	t.Helper()
	got, id, err := contents(env)
	if err != nil || got != want || id != wantID {
		t.Fatalf("contents %q @%d (%v), want %q @%d", got, id, err, want, wantID)
	}
}

// twoCommits makes a new environment of f in dir after two commits: a=1
// (txn 1), b=2 (txn 2).
func twoCommits(t *testing.T, dir string, f Format, flags uint) {
	t.Helper()
	env := mustOpenPrev(t, dir, f, flags)
	putPrev(t, env, "a", "1")
	putPrev(t, env, "b", "2")
	env.Close()
}

func hasPrev(t *testing.T, env *Env) bool {
	t.Helper()
	flags, err := env.Flags()
	must(t, err)
	return flags&PrevSnapshot != 0
}

// prevNoLock is the NoLock flag in builds without shared locking (the
// tests that need a lock file skip there).
func prevNoLock() uint { return testFlags(0) & NoLock }

func TestPrevSnapshotUntilTheFirstCommit(t *testing.T) {
	// Write transactions begun by hand end on the thread that began them.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	nl := prevNoLock()
	for _, f := range prevFormats {
		dir := t.TempDir()
		twoCommits(t, dir, f, nl)
		env := mustOpenPrev(t, dir, f, PrevSnapshot|nl)
		if !hasPrev(t, env) {
			t.Fatalf("%v: Flags does not report PrevSnapshot", f)
		}
		wantContents(t, env, "a=1", 1)
		info, err := env.Info()
		must(t, err)
		if info.LastTxnID != 1 {
			t.Errorf("%v: LastTxnID %d, want 1", f, info.LastTxnID)
		}
		st, err := env.Stat()
		must(t, err)
		if st.Entries != 1 {
			t.Errorf("%v: Stat entries %d, want 1", f, st.Entries)
		}

		// Nothing ends the flag but a commit that writes.
		must(t, env.Update(func(*Txn) error { return nil }))
		txn, err := env.BeginTxn(nil, 0)
		must(t, err)
		must(t, txn.Put(1, []byte("x"), []byte("y"), 0))
		if id := txn.ID(); id != 2 {
			// The write transaction begins from the previous snapshot.
			t.Errorf("%v: write transaction %d, want 2", f, id)
		}
		txn.Abort()
		if !hasPrev(t, env) {
			t.Fatalf("%v: the flag ended without a commit", f)
		}
		wantContents(t, env, "a=1", 1)

		// The commit discards the latest snapshot.
		putPrev(t, env, "c", "3")
		if hasPrev(t, env) {
			t.Fatalf("%v: the flag outlived the first commit", f)
		}
		wantContents(t, env, "a=1 c=3", 2)
		info, err = env.Info()
		must(t, err)
		if info.LastTxnID != 2 {
			t.Errorf("%v: LastTxnID %d after the commit, want 2", f, info.LastTxnID)
		}
		// The next commit keeps it (C 1.0 overwrites it: rlmdb row 67).
		putPrev(t, env, "d", "4")
		wantContents(t, env, "a=1 c=3 d=4", 3)
		env.Close()

		env = mustOpenPrev(t, dir, f, nl)
		wantContents(t, env, "a=1 c=3 d=4", 3)
		env.Close()

		// Read-only, alone: the previous snapshot, until it is closed.
		env = mustOpenPrev(t, dir, f, Readonly|PrevSnapshot|nl)
		if !hasPrev(t, env) {
			t.Fatalf("%v: read-only: no PrevSnapshot", f)
		}
		wantContents(t, env, "a=1 c=3", 2)
		info, err = env.Info()
		must(t, err)
		if info.LastTxnID != 2 {
			t.Errorf("%v: read-only: LastTxnID %d, want 2", f, info.LastTxnID)
		}
		r, err := env.BeginTxn(nil, Readonly)
		must(t, err)
		r.Reset()
		must(t, r.Renew())
		if r.ID() != 2 {
			t.Errorf("%v: renewed at %d, want 2", f, r.ID())
		}
		r.Abort()
		if !hasPrev(t, env) {
			t.Errorf("%v: read-only: the flag ended", f)
		}
		env.Close()
	}
}

// TestPrevSnapshotNewEnvironment: a new environment opened with the flag
// (both meta pages hold txnid 0).
func TestPrevSnapshotNewEnvironment(t *testing.T) {
	nl := prevNoLock()
	for _, f := range prevFormats {
		dir := t.TempDir()
		env := mustOpenPrev(t, dir, f, PrevSnapshot|nl)
		if got := env.Format(); got != f {
			t.Fatalf("format %v, want %v", got, f)
		}
		wantContents(t, env, "", 0)
		putPrev(t, env, "a", "1")
		if hasPrev(t, env) {
			t.Errorf("%v: the flag outlived the first commit", f)
		}
		putPrev(t, env, "b", "2")
		wantContents(t, env, "a=1 b=2", 2)
		env.Close()
	}
}

// TestPrevSnapshotCommitWithMorePages: the previous snapshot is the older
// meta page also after a commit that grew the data file: the write
// transaction allocates from its end of the file.
func TestPrevSnapshotCommitWithMorePages(t *testing.T) {
	nl := prevNoLock()
	for _, f := range prevFormats {
		dir := t.TempDir()
		env := mustOpenPrev(t, dir, f, nl)
		val := func(b byte) []byte { return []byte(strings.Repeat(string(b), 600)) }
		must(t, env.Update(func(txn *Txn) error {
			for i := 0; i < 100; i++ {
				if err := txn.Put(1, []byte(fmt.Sprintf("k%04d", i)), val(1), 0); err != nil {
					return err
				}
			}
			return nil
		}))
		must(t, env.Update(func(txn *Txn) error {
			for i := 100; i < 400; i++ {
				if err := txn.Put(1, []byte(fmt.Sprintf("k%04d", i)), val(2), 0); err != nil {
					return err
				}
			}
			return nil
		}))
		info, err := env.Info()
		must(t, err)
		grown := info.LastPNO
		env.Close()

		env = mustOpenPrev(t, dir, f, PrevSnapshot|nl)
		info, err = env.Info()
		must(t, err)
		if info.LastPNO >= grown {
			t.Fatalf("%v: previous snapshot's last page %d, newest %d", f, info.LastPNO, grown)
		}
		must(t, env.Update(func(txn *Txn) error {
			for i := 50; i < 60; i++ {
				if err := txn.Del(1, []byte(fmt.Sprintf("k%04d", i)), nil); err != nil {
					return err
				}
			}
			return txn.Put(1, []byte("z"), []byte("z"), 0)
		}))
		st, err := env.Stat()
		must(t, err)
		if st.Entries != 91 {
			t.Errorf("%v: %d entries, want 91", f, st.Entries)
		}
		info, err = env.Info()
		must(t, err)
		if info.LastPNO >= grown {
			t.Errorf("%v: last page %d after the commit, the newest had %d", f, info.LastPNO, grown)
		}
		env.Close()
	}
}

// TestPrevSnapshotCopies: a plain copy of an environment opened with the
// flag is a copy of the previous snapshot, as a compacting copy is: both
// meta pages name it (C 1.0's plain copy names the latest commit: rlmdb
// row 69).
func TestPrevSnapshotCopies(t *testing.T) {
	nl := prevNoLock()
	for _, f := range prevFormats {
		dir := t.TempDir()
		env := mustOpenPrev(t, dir, f, nl)
		putPrev(t, env, "a", "1")
		must(t, env.Update(func(txn *Txn) error {
			for i := 0; i < 300; i++ {
				if err := txn.Put(1, []byte(fmt.Sprintf("k%04d", i)), make([]byte, 700), 0); err != nil {
					return err
				}
			}
			return nil
		}))
		env.Close()
		for _, flags := range []uint{PrevSnapshot, PrevSnapshot | Readonly, PrevSnapshot | NoLock} {
			env := mustOpenPrev(t, dir, f, flags|nl)
			for _, compact := range []bool{false, true} {
				copyDir := t.TempDir()
				var cflags uint
				if compact {
					cflags = CopyCompact
				}
				must(t, env.CopyFlag(copyDir, cflags))
				c := mustOpenPrev(t, copyDir, f, nl)
				if got, _, err := contents(c); err != nil || got != "a=1" {
					t.Errorf("%v %#x compact=%v: copy holds %q (%v)", f, flags, compact, got, err)
				}
				if !compact {
					info, err := c.Info()
					must(t, err)
					if info.LastTxnID != 1 {
						t.Errorf("%v %#x: copy's LastTxnID %d, want 1", f, flags, info.LastTxnID)
					}
					// Both meta pages: the previous snapshot of the copy is
					// the same one.
					c.Close()
					c = mustOpenPrev(t, copyDir, f, PrevSnapshot|nl)
					wantContents(t, c, "a=1", 1)
				}
				c.Close()
			}
			env.Close()
		}
	}
}

// isSysErr reports whether err is the system error want.
func isSysErr(err error, want syscall.Errno) bool { return IsErrnoSys(err, want) }

// TestPrevSnapshotNoLockHoldsTheFile: NoLock: the handle has the data file
// to itself in this process until its first commit.
func TestPrevSnapshotNoLockHoldsTheFile(t *testing.T) {
	for _, f := range prevFormats {
		dir := t.TempDir()
		twoCommits(t, dir, f, NoLock)
		prev := uint(NoLock | PrevSnapshot)
		env := mustOpenPrev(t, dir, f, prev)
		wantContents(t, env, "a=1", 1)
		for _, flags := range []uint{NoLock, NoLock | Readonly, prev} {
			if _, err := openPrev(dir, f, flags); !isSysErr(err, syscall.EBUSY) {
				t.Errorf("%v: Open(%#x) next to it: %v, want EBUSY", f, flags, err)
			}
		}
		if SharedLockingAvailable() {
			if _, err := openPrev(dir, f, 0); !isSysErr(err, syscall.EBUSY) {
				t.Errorf("%v: Open with a lock file next to it: %v, want EBUSY", f, err)
			}
		}
		putPrev(t, env, "c", "3")
		if hasPrev(t, env) {
			t.Fatalf("%v: the flag outlived the first commit", f)
		}
		// Now an ordinary NoLock handle: others share the file.
		other := mustOpenPrev(t, dir, f, NoLock)
		wantContents(t, other, "a=1 c=3", 2)
		putPrev(t, other, "d", "4")
		wantContents(t, env, "a=1 c=3 d=4", 3)
		putPrev(t, env, "e", "5")
		wantContents(t, other, "a=1 c=3 d=4 e=5", 4)
		// While another NoLock handle has it, no PrevSnapshot handle.
		if _, err := openPrev(dir, f, prev); !isSysErr(err, syscall.EBUSY) {
			t.Errorf("%v: PrevSnapshot next to NoLock handles: %v, want EBUSY", f, err)
		}
		env.Close()
		other.Close()

		// Read-only: until it is closed.
		env = mustOpenPrev(t, dir, f, prev|Readonly)
		wantContents(t, env, "a=1 c=3 d=4", 3)
		if _, err := openPrev(dir, f, NoLock); !isSysErr(err, syscall.EBUSY) {
			t.Errorf("%v: NoLock next to a read-only PrevSnapshot handle: %v, want EBUSY", f, err)
		}
		env.Close()
		env = mustOpenPrev(t, dir, f, NoLock)
		wantContents(t, env, "a=1 c=3 d=4 e=5", 4)
		env.Close()
	}
}

// TestPrevSnapshotCannotBeSet: SetFlags cannot set it (it is not one of
// the changeable flags), before Open or after.
func TestPrevSnapshotCannotBeSet(t *testing.T) {
	env, err := NewEnv()
	must(t, err)
	defer env.Close()
	if err := env.SetFlags(PrevSnapshot); !errIsEINVAL(err) {
		t.Errorf("SetFlags(PrevSnapshot) before Open: %v, want EINVAL", err)
	}
	must(t, env.Open(t.TempDir(), testFlags(0), 0o644))
	if err := env.SetFlags(PrevSnapshot); !errIsEINVAL(err) {
		t.Errorf("SetFlags(PrevSnapshot): %v, want EINVAL", err)
	}
}

// --- another process -------------------------------------------------------

// prevPeer is the other process of the tests below: this test binary run
// again in helper mode "peer" (runPrevPeer). It reads commands and answers
// each with one line.
type prevPeer struct {
	h *helperProc
}

func startPrevPeer(t *testing.T, dir string, f Format) *prevPeer {
	t.Helper()
	return &prevPeer{startHelper(t, "peer:"+f.String(), dir)}
}

func (p *prevPeer) send(t *testing.T, cmd string) {
	t.Helper()
	if _, err := fmt.Fprintln(p.h.stdin, cmd); err != nil {
		t.Fatal(err)
	}
}

func (p *prevPeer) wait(t *testing.T) string {
	t.Helper()
	return p.h.line(t, 60*time.Second)
}

func (p *prevPeer) ask(t *testing.T, cmd string) string {
	t.Helper()
	p.send(t, cmd)
	return p.wait(t)
}

// waits reports whether no answer comes within a while: the peer waits
// (for a lock).
func (p *prevPeer) waits() bool {
	select {
	case line, ok := <-p.h.lines:
		if ok {
			// Not a wait: put it back for wait.
			go func() { p.h.lines <- line }()
		}
		return false
	case <-time.After(500 * time.Millisecond):
		return true
	}
}

func (p *prevPeer) open(t *testing.T, flags uint) string {
	t.Helper()
	return p.ask(t, fmt.Sprintf("open %d", flags))
}

// runPrevPeer is the helper process of mode "peer:<format>" on the
// environment at path: after READY it reads commands from stdin and
// answers each with one line:
//   - open <flags>: open the environment with these flags (and NoSync):
//     "ok" or "err <errno>"; close: "ok";
//   - get: "<contents> @<txnid>" of a read transaction;
//   - put <key> <value>: commit it: "ok" or "err <error>".
func runPrevPeer(f Format, path string) int {
	var env *Env
	fmt.Println("READY")
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		words := strings.Fields(sc.Text())
		var answer string
		switch {
		case len(words) == 2 && words[0] == "open":
			flags, _ := strconv.ParseUint(words[1], 10, 64)
			var err error
			if env, err = openPrev(path, f, uint(flags)); err != nil {
				var code int
				if e, ok := err.(*OpError); ok {
					code = errnoCode(e.Errno)
				}
				answer = fmt.Sprintf("err %d", code)
			} else {
				answer = "ok"
			}
		case len(words) == 1 && words[0] == "close":
			env.Close()
			env = nil
			answer = "ok"
		case len(words) == 1 && words[0] == "get":
			items, id, err := contents(env)
			answer = fmt.Sprintf("%s @%d", items, id)
			if err != nil {
				answer = "err " + err.Error()
			}
		case len(words) == 3 && words[0] == "put":
			err := env.Update(func(txn *Txn) error { return txn.Put(1, []byte(words[1]), []byte(words[2]), 0) })
			answer = "ok"
			if err != nil {
				answer = "err " + err.Error()
			}
		default:
			fmt.Fprintln(os.Stderr, "peer: bad command", sc.Text())
			return 2
		}
		fmt.Println(strings.TrimSpace(answer))
	}
	if env != nil {
		env.Close()
	}
	return 0
}

// errnoCode is the number of an OpError's Errno (LMDB's codes are
// negative).
func errnoCode(err error) int {
	switch e := err.(type) {
	case Errno:
		return int(e)
	case syscall.Errno:
		return int(e)
	}
	return -1
}

// TestPrevSnapshotWriterMustBeAlone: a writer on the previous snapshot
// must be alone: EnvBusy while another process has the environment open.
// A read-only handle may share it: it reads the previous snapshot and
// leaves the lock file as it is, so the other process's next commit
// builds on the latest one (C 1.0 publishes the previous one in the lock
// file instead, and that commit overwrites the latest one: rlmdb row 68).
func TestPrevSnapshotWriterMustBeAlone(t *testing.T) {
	requireLockFile(t)
	for _, f := range prevFormats {
		dir := t.TempDir()
		twoCommits(t, dir, f, 0)
		peer := startPrevPeer(t, dir, f)
		if a := peer.open(t, 0); a != "ok" {
			t.Fatalf("peer open: %s", a)
		}
		if _, err := openPrev(dir, f, PrevSnapshot); !IsErrno(err, EnvBusy) {
			t.Fatalf("%v: writer with PrevSnapshot next to another process: %v, want MDB_ENV_BUSY", f, err)
		}
		env := mustOpenPrev(t, dir, f, PrevSnapshot|Readonly)
		if !hasPrev(t, env) {
			t.Fatalf("%v: no PrevSnapshot", f)
		}
		txn, err := env.BeginTxn(nil, Readonly)
		must(t, err)
		if txn.ID() != 1 {
			t.Errorf("%v: reader at %d, want 1", f, txn.ID())
		}
		if _, err := txn.Get(1, []byte("b")); !IsNotFound(err) {
			t.Errorf("%v: b in the previous snapshot: %v", f, err)
		}
		// The slot pins the snapshot read.
		var pinned []string
		must(t, env.ReaderList(func(line string) error {
			if fields := strings.Fields(line); len(fields) == 3 && fields[2] != "-" && fields[2] != "txnid" {
				pinned = append(pinned, fields[2])
			}
			return nil
		}))
		if strings.Join(pinned, " ") != "1" {
			t.Errorf("%v: reader slots pin %v, want [1]", f, pinned)
		}
		info, err := env.Info()
		must(t, err)
		if info.LastTxnID != 1 {
			t.Errorf("%v: LastTxnID %d, want 1", f, info.LastTxnID)
		}
		if a := peer.ask(t, "get"); a != "a=1 b=2 @2" {
			t.Errorf("%v: peer reads %q", f, a)
		}
		if a := peer.ask(t, "put c 3"); a != "ok" {
			t.Fatalf("%v: peer put: %s", f, a)
		}
		if a := peer.ask(t, "get"); a != "a=1 b=2 c=3 @3" {
			t.Errorf("%v: peer reads %q after its commit", f, a)
		}
		// Still pinned: snapshot 1 is intact.
		if v, err := txn.Get(1, []byte("a")); err != nil || string(v) != "1" {
			t.Errorf("%v: a in the pinned snapshot: %q, %v", f, v, err)
		}
		txn.Abort()
		// Each read transaction takes the previous snapshot of the moment.
		wantContents(t, env, "a=1 b=2", 2)
		copyDir := t.TempDir()
		must(t, env.Copy(copyDir))
		env.Close()
		c := mustOpenPrev(t, copyDir, f, 0)
		wantContents(t, c, "a=1 b=2", 2)
		c.Close()
		if a := peer.ask(t, "put d 4"); a != "ok" {
			t.Fatalf("%v: peer put: %s", f, a)
		}
		if a := peer.ask(t, "close"); a != "ok" {
			t.Fatal(a)
		}
		env = mustOpenPrev(t, dir, f, 0)
		wantContents(t, env, "a=1 b=2 c=3 d=4", 4)
		env.Close()
	}
}

// TestPrevSnapshotOthersWaitForTheFirstCommit: a writer on the previous
// snapshot keeps the exclusive lock until its first commit: another
// process that opens the environment waits until then, and then sees that
// commit (C 1.0 publishes the previous snapshot's txnid there: rlmdb row
// 67). A handle that closes holding the lock leaves the latest snapshot to
// the process that waited (row 70).
//
// On FreeBSD only the first part runs, as in rlmdb: in the others the
// handle that closes is the last user of the lock file, the kernel then
// destroys the mutexes, and the process that waited fails its first lock
// with EINVAL, as C does (rlmdb KNOWN_C_BUGS.md row 81).
func TestPrevSnapshotOthersWaitForTheFirstCommit(t *testing.T) {
	requireLockFile(t)
	// Write transactions begun by hand end on the thread that began them.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for _, f := range prevFormats {
		dir := t.TempDir()
		twoCommits(t, dir, f, 0)
		env := mustOpenPrev(t, dir, f, PrevSnapshot)
		peer := startPrevPeer(t, dir, f)
		peer.send(t, "open 0")
		if !peer.waits() {
			t.Fatalf("%v: the peer opened before the commit", f)
		}
		// Neither an empty commit nor an abort lets it in.
		must(t, env.Update(func(*Txn) error { return nil }))
		txn, err := env.BeginTxn(nil, 0)
		must(t, err)
		txn.Abort()
		if !peer.waits() {
			t.Fatalf("%v: the peer opened after an empty commit or an abort", f)
		}
		putPrev(t, env, "c", "3")
		if a := peer.wait(t); a != "ok" {
			t.Fatalf("%v: peer open: %s", f, a)
		}
		if a := peer.ask(t, "get"); a != "a=1 c=3 @2" {
			t.Errorf("%v: peer reads %q", f, a)
		}
		if a := peer.ask(t, "put d 4"); a != "ok" {
			t.Fatal(a)
		}
		wantContents(t, env, "a=1 c=3 d=4", 3)
		putPrev(t, env, "e", "5")
		if a := peer.ask(t, "get"); a != "a=1 c=3 d=4 e=5 @4" {
			t.Errorf("%v: peer reads %q", f, a)
		}
		if a := peer.ask(t, "close"); a != "ok" {
			t.Fatal(a)
		}
		env.Close()
		if runtime.GOOS == "freebsd" {
			t.Logf("%v: skipped the handles that close while another process waits: "+
				"the kernel destroys the mutexes with the last mapping (rlmdb KNOWN_C_BUGS.md row 81)", f)
			continue
		}

		// A read-only handle that is alone keeps the lock until it is
		// closed, and so does a writer that never commits. The process that
		// waited then reads, and builds on, the latest snapshot (C 1.0
		// leaves it the previous one where the closing handle does not
		// remove the shared locks: rlmdb row 70).
		env = mustOpenPrev(t, dir, f, PrevSnapshot|Readonly)
		peer.send(t, "open 0")
		if !peer.waits() {
			t.Fatalf("%v: the peer opened next to a read-only PrevSnapshot handle", f)
		}
		wantContents(t, env, "a=1 c=3 d=4", 3)
		env.Close()
		if a := peer.wait(t); a != "ok" {
			t.Fatalf("%v: peer open: %s", f, a)
		}
		if a := peer.ask(t, "get"); a != "a=1 c=3 d=4 e=5 @4" {
			t.Errorf("%v: peer reads %q after the read-only handle closed", f, a)
		}
		if a := peer.ask(t, "put f 6"); a != "ok" {
			t.Fatal(a)
		}
		if a := peer.ask(t, "close"); a != "ok" {
			t.Fatal(a)
		}

		env = mustOpenPrev(t, dir, f, PrevSnapshot)
		wantContents(t, env, "a=1 c=3 d=4 e=5", 4)
		peer.send(t, "open 0")
		if !peer.waits() {
			t.Fatalf("%v: the peer opened next to a PrevSnapshot writer", f)
		}
		txn, err = env.BeginTxn(nil, 0)
		must(t, err)
		txn.Abort()
		env.Close()
		if a := peer.wait(t); a != "ok" {
			t.Fatalf("%v: peer open: %s", f, a)
		}
		if a := peer.ask(t, "get"); a != "a=1 c=3 d=4 e=5 f=6 @5" {
			t.Errorf("%v: peer reads %q after the writer closed", f, a)
		}
		if a := peer.ask(t, "put g 7"); a != "ok" {
			t.Fatal(a)
		}
		if a := peer.ask(t, "get"); a != "a=1 c=3 d=4 e=5 f=6 g=7 @6" {
			t.Errorf("%v: peer reads %q", f, a)
		}
		if a := peer.ask(t, "close"); a != "ok" {
			t.Fatal(a)
		}
	}
}

// TestPrevSnapshotPreparedCommitEndsTheFlag: the prepared transaction's
// Commit is the first commit, which ends the flag and shares the lock as
// a plain commit does (C reaches the same code from mdb_txn_commit of a
// prepared transaction); the Prepare alone ends nothing, and a prepared
// transaction that is aborted keeps the flag. The prepared commit can
// then be rolled back, back to the snapshot the flag stepped back to.
func TestPrevSnapshotPreparedCommitEndsTheFlag(t *testing.T) {
	requireLockFile(t)
	// Write transactions begun by hand end on the thread that began them.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for _, f := range prevFormats {
		dir := t.TempDir()
		twoCommits(t, dir, f, 0)
		env := mustOpenPrev(t, dir, f, PrevSnapshot)
		peer := startPrevPeer(t, dir, f)
		peer.send(t, "open 0")
		if !peer.waits() {
			t.Fatalf("%v: the peer opened before the commit", f)
		}
		prepare := func(key, value string) *Txn {
			t.Helper()
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			must(t, txn.Put(1, []byte(key), []byte(value), 0))
			must(t, txn.Prepare())
			return txn
		}
		prepare("x", "y").Abort()
		if !hasPrev(t, env) || !peer.waits() {
			t.Fatalf("%v: an aborted prepared transaction ended the flag", f)
		}
		txn := prepare("c", "3")
		if txn.ID() != 2 {
			t.Errorf("%v: prepared ID %d, want 2", f, txn.ID())
		}
		if !hasPrev(t, env) || !peer.waits() {
			t.Fatalf("%v: the prepare ended the flag", f)
		}
		must(t, txn.Commit())
		if hasPrev(t, env) {
			t.Fatalf("%v: the prepared commit kept the flag", f)
		}
		if a := peer.wait(t); a != "ok" {
			t.Fatalf("%v: peer open: %s", f, a)
		}
		if a := peer.ask(t, "get"); a != "a=1 c=3 @2" {
			t.Errorf("%v: peer reads %q", f, a)
		}
		wantContents(t, env, "a=1 c=3", 2)
		if a := peer.ask(t, "close"); a != "ok" {
			t.Fatal(a)
		}

		must(t, env.Rollback(2))
		wantContents(t, env, "a=1", 1)
		putPrev(t, env, "d", "4")
		wantContents(t, env, "a=1 d=4", 2)
		env.Close()
	}
}

// TestPrevSnapshotRollbackEndsTheFlag: a rollback while the environment
// has the flag (before its first commit): C's checks and C's page, then
// the flag ends as after the first commit. The environment reports the
// previous snapshot's ID, so the ID to roll back is that plus one; the
// reported one is not the newest commit and cannot be rolled back. The
// data file is what a rollback without the flag leaves. Afterwards the
// handle reads and reports the snapshot that is now the newest, the lock
// is shared (another process opens at once), a second rollback fails as
// in C, and a commit works and is published. C keeps the flag, which then
// picks the page the rollback wrote (rlmdb row 71). A read-only handle
// cannot roll back (EACCES; C: EBADF, and the environment is unusable)
// and keeps the flag.
func TestPrevSnapshotRollbackEndsTheFlag(t *testing.T) {
	for _, f := range prevFormats {
		for _, nolock := range []bool{false, true} {
			if !nolock && !SharedLockingAvailable() {
				continue
			}
			var nl uint
			if nolock {
				nl = NoLock
			}
			dir := t.TempDir()
			twoCommits(t, dir, f, nl)
			// The same rollback without the flag, on a copy.
			plain := t.TempDir()
			b, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
			must(t, err)
			must(t, os.WriteFile(filepath.Join(plain, "data.mdb"), b, 0o644))

			env := mustOpenPrev(t, dir, f, PrevSnapshot|nl)
			info, err := env.Info()
			must(t, err)
			reported := uint64(info.LastTxnID)
			if reported != 1 {
				t.Fatalf("%v: reported %d, want 1", f, reported)
			}
			if err := env.Rollback(uintptr(reported)); !IsErrno(err, CantRollback) {
				t.Errorf("%v: rollback of the reported ID: %v, want MDB_CANT_ROLLBACK", f, err)
			}
			if !hasPrev(t, env) {
				t.Fatalf("%v: a refused rollback ended the flag", f)
			}
			must(t, env.Rollback(uintptr(reported+1)))
			if hasPrev(t, env) {
				t.Fatalf("%v nolock=%v: the rollback kept the flag", f, nolock)
			}
			wantContents(t, env, "a=1", 1)
			info, err = env.Info()
			must(t, err)
			st, err := env.Stat()
			must(t, err)
			if info.LastTxnID != 1 || st.Entries != 1 {
				t.Errorf("%v: after the rollback: LastTxnID %d, %d entries", f, info.LastTxnID, st.Entries)
			}
			rolledBack, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
			must(t, err)
			p := mustOpenPrev(t, plain, f, nl)
			must(t, p.Rollback(2))
			p.Close()
			if b, err := os.ReadFile(filepath.Join(plain, "data.mdb")); err != nil || string(b) != string(rolledBack) {
				t.Errorf("%v: not the file a rollback without the flag leaves (%v)", f, err)
			}
			// A second rollback fails, as in C (the previous page holds no
			// snapshot), and so does one of the old newest.
			for _, id := range []uintptr{1, 2} {
				if err := env.Rollback(id); !IsErrno(err, CantRollback) {
					t.Errorf("%v: Rollback(%d) after the rollback: %v, want MDB_CANT_ROLLBACK", f, id, err)
				}
			}

			var peer *prevPeer
			var other *Env
			if nolock {
				// The file is shared with the process's other handles now.
				other = mustOpenPrev(t, dir, f, NoLock)
			} else {
				peer = startPrevPeer(t, dir, f)
				if a := peer.open(t, 0); a != "ok" {
					t.Fatalf("%v: peer open: %s", f, a)
				}
				if a := peer.ask(t, "get"); a != "a=1 @1" {
					t.Errorf("%v: peer reads %q", f, a)
				}
			}
			putPrev(t, env, "c", "3")
			wantContents(t, env, "a=1 c=3", 2)
			if peer != nil {
				if a := peer.ask(t, "get"); a != "a=1 c=3 @2" {
					t.Errorf("%v: peer reads %q", f, a)
				}
				if a := peer.ask(t, "close"); a != "ok" {
					t.Fatal(a)
				}
			}
			if other != nil {
				wantContents(t, other, "a=1 c=3", 2)
				other.Close()
			}
			env.Close()
			env = mustOpenPrev(t, dir, f, nl)
			wantContents(t, env, "a=1 c=3", 2)
			env.Close()
		}

		// Read-only: no rollback, the flag stays, nothing changes.
		nl := prevNoLock()
		dir := t.TempDir()
		twoCommits(t, dir, f, nl)
		env := mustOpenPrev(t, dir, f, Readonly|PrevSnapshot|nl)
		if err := env.Rollback(2); !IsErrnoSys(err, syscall.EACCES) {
			t.Errorf("%v: read-only Rollback: %v, want EACCES", f, err)
		}
		if !hasPrev(t, env) {
			t.Errorf("%v: read-only: the refused rollback ended the flag", f)
		}
		wantContents(t, env, "a=1", 1)
		env.Close()
		env = mustOpenPrev(t, dir, f, nl)
		wantContents(t, env, "a=1 b=2", 2)
		env.Close()
	}
}
