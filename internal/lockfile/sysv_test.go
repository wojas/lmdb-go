//go:build (darwin || openbsd || netbsd || dragonfly) && cgo

// Tests of the SysV semaphore set (sysv.go), on OpenBSD, NetBSD and
// DragonFly and on macOS: rlmdb os/shared_lock.rs sysv::tests (protocol).
// The cross-process cases (a holder that dies, the last user removing the
// set) run in region_test.go and below with the version 2 layout of these
// BSDs, which layouts() includes on all four systems.

package lockfile

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// sysvTestLayout is the version 2 layout of OpenBSD, NetBSD and DragonFly:
// mtb_semid at 20, mtb_rlocked at 24, mt2_wlocked at 64.
func sysvTestLayout(t *testing.T) *Layout {
	t.Helper()
	_, l := semBSD.layouts()
	if l.Objects != SysVSemaphores || l.RLock != 20 || l.WLock != 64 {
		t.Fatalf("layout %+v", l)
	}
	return l
}

// mapTestFile maps a new file of size bytes in the test's directory.
func mapTestFile(t *testing.T, size int) (*os.File, *lockMap) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "lock.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := f.Truncate(int64(size)); err != nil {
		t.Fatal(err)
	}
	m, err := mapLockFile(f.Fd(), size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.unmap() })
	return f, m
}

// TestSysVProtocol: create, lock and unlock with the flags, a second
// opener through the stored id, exclusion, removal.
func TestSysVProtocol(t *testing.T) {
	l := sysvTestLayout(t)
	f, m := mapTestFile(t, int(l.FileSize(1)))
	// Values a previous table left.
	m.storeInt32(l.RLock+cIntSize, 1)
	m.storeInt32(l.WLock, 1)
	locks, err := createSysVLocks(m, f.Fd(), 0o600, l)
	if err != nil {
		t.Fatal(err)
	}
	r, w := locks.r.sysv, locks.w.sysv
	t.Cleanup(func() { sysvRemove(r.semid) })
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	t.Logf("key %#x, semid %d", SysVKey(uint64(st.Dev), st.Ino), r.semid)
	if m.loadInt32(l.RLock) != r.semid || w.semid != r.semid || r.semnum != sysvReader || w.semnum != sysvWriter {
		t.Fatalf("set %d stored as %d; semaphores %d, %d", r.semid, m.loadInt32(l.RLock), r.semnum, w.semnum)
	}
	if m.loadInt32(l.RLock+cIntSize) != 0 || m.loadInt32(l.WLock) != 0 {
		t.Fatal("flags not cleared")
	}

	if st, err := locks.r.lock(); st != lockAcquired || err != nil {
		t.Fatalf("lock: %v %v", st, err)
	}
	if m.loadInt32(l.RLock+cIntSize) != 1 {
		t.Fatal("rlocked not set")
	}
	if err := locks.r.unlock(); err != nil || m.loadInt32(l.RLock+cIntSize) != 0 {
		t.Fatalf("unlock: %v, rlocked %d", err, m.loadInt32(l.RLock+cIntSize))
	}

	// Another opener finds the set through the stored id.
	other, err := attachSysVLocks(m, l)
	if err != nil {
		t.Fatal(err)
	}
	if other.w.sysv.semid != w.semid {
		t.Fatalf("attached to %d, not %d", other.w.sysv.semid, w.semid)
	}
	if st, err := other.w.lock(); st != lockAcquired || err != nil || m.loadInt32(l.WLock) != 1 {
		t.Fatalf("lock: %v %v, wlocked %d", st, err, m.loadInt32(l.WLock))
	}
	// The writer semaphore excludes; the reader one is separate.
	done, blocked := blocks(func() {
		if _, err := locks.w.lock(); err != nil {
			t.Error(err)
		}
	}, 200*time.Millisecond)
	if !blocked {
		t.Fatal("got the writer semaphore while it is held")
	}
	if st, err := locks.r.lock(); st != lockAcquired || err != nil {
		t.Fatalf("reader lock: %v %v", st, err)
	}
	locks.r.unlock()
	if err := other.w.unlock(); err != nil {
		t.Fatal(err)
	}
	<-done
	if err := locks.w.unlock(); err != nil {
		t.Fatal(err)
	}

	// A flag left set is a dead holder's (mdb_sem_wait).
	m.storeInt32(l.WLock, 1)
	if st, err := locks.w.lock(); st != lockOwnerDied || err != nil {
		t.Fatalf("lock after a dead holder: %v %v", st, err)
	}
	locks.w.unlock()
	if st, err := locks.w.lock(); st != lockAcquired || err != nil {
		t.Fatalf("lock after the repair: %v %v", st, err)
	}
	locks.w.unlock()

	// The last user removes the set, once, through the reader semaphore.
	locks.w.close(true)
	if e := sysvCheck(r.semid); e != 0 {
		t.Fatalf("the writer's close removed the set: %v", e)
	}
	locks.r.close(true)
	if e := sysvCheck(r.semid); e == 0 {
		t.Fatal("the set is still there")
	}
	if _, err := attachSysVLocks(m, l); err != errLocksRemoved {
		t.Fatalf("attached to a removed set: %v", err)
	}
}

// fileWithSet is a lock file (mapped, of layout l) whose ftok key had no
// set, and a set of nsems semaphores made at that key, as another program
// whose key collides with the lock file's would.
func fileWithSet(t *testing.T, l *Layout, nsems int) (*os.File, *lockMap, int32) {
	t.Helper()
	// Files whose key is taken stay open, so that the next one gets another
	// inode.
	for i := 0; i < 64; i++ {
		f, m := mapTestFile(t, int(l.FileSize(1)))
		var st syscall.Stat_t
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
			t.Fatal(err)
		}
		id, e := sysvNewSet(SysVKey(uint64(st.Dev), st.Ino), nsems)
		if e == 0 {
			t.Cleanup(func() { sysvRemove(id) })
			return f, m, id
		}
		if e != syscall.EEXIST {
			t.Fatal(e)
		}
	}
	t.Fatal("no free SysV key")
	return nil, nil, 0
}

// nameSet leaves in the lock file what a process that died with the
// environment open leaves: a version 2 table of layout l naming set semid,
// with both flags still set.
func nameSet(m *lockMap, l *Layout, semid int32) {
	m.storeUint32(MagicOffset, Magic)
	m.storeUint32(FormatOffset, l.LockFormat)
	m.storeInt32(l.RLock, semid)
	m.storeInt32(l.RLock+cIntSize, 1)
	m.storeInt32(l.WLock, 1)
}

// notOwner is what IPC_SET says to us for a set of another account (its
// owner and creator someone else, we not root), which one account cannot
// make: it stands in for sysvCheck in checkReusable.
func notOwner(int32) syscall.Errno { return syscall.EPERM }

// wantValues fails the test unless the semaphores of set id hold want.
func wantValues(t *testing.T, id int32, want ...int) {
	t.Helper()
	for i, w := range want {
		if got, e := sysvValue(id, i); e != 0 || got != w {
			t.Fatalf("semaphore %d: %d, %v; want %d", i, got, e, w)
		}
	}
}

// TestSysVCreateRefusesALargerSet: another program's set at the lock file's
// key with more semaphores than ours: the open refuses it and changes nothing
// (C 1.0's SETALL would read three values from its two-element array, rlmdb
// KNOWN_C_BUGS.md row 46). The size check comes first: the set is ours (the
// owner branch would take it), and a lock file that names it does not help
// either.
func TestSysVCreateRefusesALargerSet(t *testing.T) {
	l := sysvTestLayout(t)
	f, m, id := fileWithSet(t, l, 3)
	if e := sysvSetValues(id, []uint16{11, 12, 13}); e != 0 {
		t.Fatal(e)
	}
	if _, err := createSysVLocks(m, f.Fd(), 0o600, l); err != syscall.EEXIST {
		t.Fatalf("create: %v, want EEXIST", err)
	}
	wantValues(t, id, 11, 12, 13)
	if got := m.loadInt32(l.RLock); got != 0 {
		t.Fatalf("set id %d stored", got)
	}

	nameSet(m, l, id)
	if _, err := createSysVLocks(m, f.Fd(), 0o600, l); err != syscall.EEXIST {
		t.Fatalf("create with the set named: %v, want EEXIST", err)
	}
	wantValues(t, id, 11, 12, 13)
	if got := m.loadInt32(l.RLock + cIntSize); got != 1 {
		t.Fatalf("rlocked reset to %d", got)
	}
}

// TestSysVCreateReusesASetOfTwo is the owner branch: a set of two at the
// key that we own, with a lock file that names no set (new, or reset
// since): the open takes it over and resets both semaphores, as C does.
func TestSysVCreateReusesASetOfTwo(t *testing.T) {
	l := sysvTestLayout(t)
	f, m, id := fileWithSet(t, l, 2)
	if e := sysvSetValues(id, []uint16{0, 0}); e != 0 {
		t.Fatal(e)
	}
	if named := namedSet(m, l); named != noSet {
		t.Fatalf("a new lock file names set %d", named)
	}
	locks, err := createSysVLocks(m, f.Fd(), 0o600, l)
	if err != nil {
		t.Fatal(err)
	}
	if locks.r.sysv.semid != id || locks.w.sysv.semid != id || m.loadInt32(l.RLock) != id {
		t.Fatalf("set %d: took %d and %d, stored %d", id, locks.r.sysv.semid, locks.w.sysv.semid, m.loadInt32(l.RLock))
	}
	wantValues(t, id, 1, 1)
}

// TestSysVCreateTakesOverTheSetTheLockFileNames is the lock-file branch:
// the lock file names the set of two at the key, as a process that died
// with the environment open leaves them. checkReusable takes it without the
// owner check, so a set another account left behind would be taken too
// (played by notOwner); the open then resets the set and the flags.
func TestSysVCreateTakesOverTheSetTheLockFileNames(t *testing.T) {
	l := sysvTestLayout(t)
	f, m, id := fileWithSet(t, l, 2)
	if e := sysvSetValues(id, []uint16{0, 0}); e != 0 {
		t.Fatal(e)
	}
	nameSet(m, l, id)
	if named := namedSet(m, l); named != id {
		t.Fatalf("the lock file names set %d, not %d", named, id)
	}
	if err := checkReusable(id, id, notOwner); err != nil {
		t.Fatalf("a named set of another account refused: %v", err)
	}

	locks, err := createSysVLocks(m, f.Fd(), 0o600, l)
	if err != nil {
		t.Fatal(err)
	}
	if locks.r.sysv.semid != id || locks.w.sysv.semid != id || m.loadInt32(l.RLock) != id {
		t.Fatalf("set %d: took %d and %d, stored %d", id, locks.r.sysv.semid, locks.w.sysv.semid, m.loadInt32(l.RLock))
	}
	wantValues(t, id, 1, 1)
	if m.loadInt32(l.RLock+cIntSize) != 0 || m.loadInt32(l.WLock) != 0 {
		t.Fatal("flags not cleared")
	}
}

// TestSysVCheckReusableRefusesAnUnnamedSetOfAnotherAccount: a set of two at
// the key that the lock file does not name is taken if it is ours (the
// owner branch) and refused with EEXIST if it is another account's (played
// by notOwner): another program's set whose key collides, which C would
// take over. The lock file names no set (new: noSet), another set, or this
// one in a table of another format (then RLock is not mtb_semid). Errors
// other than a refusal pass through.
func TestSysVCheckReusableRefusesAnUnnamedSetOfAnotherAccount(t *testing.T) {
	l := sysvTestLayout(t)
	_, m, id := fileWithSet(t, l, 2)
	if e := sysvSetValues(id, []uint16{3, 4}); e != 0 {
		t.Fatal(e)
	}
	nameSet(m, l, id)
	other := *l
	other.LockFormat ^= 0x1000
	otherFormat := namedSet(m, &other)
	if otherFormat != noSet {
		t.Fatalf("a table of another format names set %d", otherFormat)
	}
	for _, named := range []int32{noSet, id + 1, otherFormat} {
		if err := checkReusable(id, named, notOwner); err != syscall.EEXIST {
			t.Fatalf("named %d, not the owner: %v, want EEXIST", named, err)
		}
		if err := checkReusable(id, named, sysvCheck); err != nil {
			t.Fatalf("named %d, the owner: %v", named, err)
		}
	}
	removed := func(int32) syscall.Errno { return syscall.EINVAL }
	if err := checkReusable(id, noSet, removed); err != syscall.EINVAL {
		t.Fatalf("a removed set: %v, want EINVAL", err)
	}
	wantValues(t, id, 3, 4)
}

// TestSysVNamedSetNeedsATableOfThisFormat: the lock file names a set only
// if it holds a version 2 table of this platform: a new file is all zeros,
// and 0 is a valid id.
func TestSysVNamedSetNeedsATableOfThisFormat(t *testing.T) {
	l := sysvTestLayout(t)
	_, m := mapTestFile(t, int(l.FileSize(1)))
	if named := namedSet(m, l); named != noSet {
		t.Fatalf("a new file names set %d", named)
	}
	nameSet(m, l, 0)
	if named := namedSet(m, l); named != 0 {
		t.Fatalf("names set %d, not 0", named)
	}
	m.storeInt32(l.RLock, 7)
	if named := namedSet(m, l); named != 7 {
		t.Fatalf("names set %d, not 7", named)
	}
	other := *l
	other.LockFormat++
	if named := namedSet(m, &other); named != noSet {
		t.Fatalf("a table of another format names set %d", named)
	}
	m.storeUint32(MagicOffset, 0)
	if named := namedSet(m, l); named != noSet {
		t.Fatalf("a table without the magic names set %d", named)
	}
}

// TestSysVBadLayout: a layout without room for the id and the flags is
// refused.
func TestSysVBadLayout(t *testing.T) {
	l := *sysvTestLayout(t)
	f, m := mapTestFile(t, int(l.FileSize(1)))
	l.WLock = -1
	if _, err := createSysVLocks(m, f.Fd(), 0o600, &l); err != syscall.EINVAL {
		t.Fatalf("create: %v", err)
	}
	if _, err := attachSysVLocks(m, &l); err != syscall.EINVAL {
		t.Fatalf("attach: %v", err)
	}
}

// TestSysVSetRemovedByLastUser: Close removes the set only when no other
// process has the environment open (mdb_env_close0), as with named
// semaphores.
func TestSysVSetRemovedByLastUser(t *testing.T) {
	needLocks(t)
	for _, l := range layouts() {
		if l.Objects != SysVSemaphores {
			continue
		}
		path := filepath.Join(t.TempDir(), "lock.mdb")
		r := openRegion(t, path, l)
		r.Downgrade(0)
		semid := r.m.loadInt32(l.RLock)
		h := startHelper(t, "hold-env", path, l)
		r.Close()
		if e := sysvCheck(semid); e != 0 {
			t.Fatalf("set removed while another process uses it: %v", e)
		}
		r = openRegion(t, path, l)
		if r.IsExclusive() || r.m.loadInt32(l.RLock) != semid {
			t.Fatal("not attached to the helper's set")
		}
		h.release(t)
		r.Close()
		if e := sysvCheck(semid); e == 0 {
			sysvRemove(semid)
			t.Fatal("the last user left the set")
		}
	}
}
