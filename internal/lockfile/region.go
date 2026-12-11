// The open lock file and its reader table: rlmdb core/reader.rs
// (LockRegion). C counterparts, kept exactly: mdb_env_setup_locks (0.9.37
// line 4882) with mdb_env_excl_lock (4741) and mdb_env_share_locks (4698);
// the reader-slot part of mdb_txn_renew0 (2758) and mdb_txn_end;
// mdb_find_oldest (2179); mdb_reader_pid (2718); mdb_reader_list;
// mdb_reader_check0 (10403); mdb_mutex_failed (10463); the lock-file part
// of mdb_env_close0 (5204). LMDB 1.0's versions of these functions are the
// same apart from the layout.

package lockfile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// ErrNoSharedLocks is returned by Open in a build without cgo for Linux,
// Android, the BSDs, illumos or Solaris: the shared writer and reader-table
// locks are pthread mutexes (Linux, Android, FreeBSD, illumos, Solaris) or
// semaphores (OpenBSD, NetBSD, DragonFly) there, reached through cgo.
// Without cgo only environments without a lock file (MDB_NOLOCK) can be
// used. (macOS, iOS and Windows builds have the locks with and without
// cgo.)
var ErrNoSharedLocks = errors.New("lockfile: lock files on this system need a cgo build (CGO_ENABLED=1)")

// SharedLocksAvailable reports whether this build can take the shared
// locks, i.e. whether Open can succeed: true on macOS, iOS and Windows, and
// on the other systems in a cgo build.
func SharedLocksAvailable() bool { return sharedLocksAvailable }

// Region is an open lock file: its mapping, the two shared locks and this
// process's bookkeeping (mdb.c's me_lfd, me_txns, me_rmutex, me_wmutex,
// me_live_reader, me_close_readers). Its methods may be called from any
// goroutine, except that LockWriter and UnlockWriter pair up on one
// goroutine. After Close, no method may be called.
type Region struct {
	file *os.File
	// fd is the lock file's descriptor (a HANDLE on Windows).
	fd     uintptr
	m      *lockMap
	locks  *sharedLocks
	layout *Layout
	// maxReaders is the number of slots in the mapping (me_maxreaders).
	maxReaders uint32
	pid        int32

	mu sync.Mutex // guards the fields below
	// exclusive: this process still holds the exclusive lock on byte 0.
	exclusive bool
	// liveReader: this process holds the lock on byte pid
	// (me_live_reader; on Windows, where there is no such lock, it has
	// taken a reader slot).
	liveReader bool
	closed     bool

	// closeReaders is the highest mti_numreaders this process has seen
	// (me_close_readers): how many slots Close scans for its leftovers.
	closeReaders atomic.Uint32
	// writers counts LockWriter calls not yet matched by UnlockWriter.
	writers atomic.Int32
}

// Open opens (creating it if needed) and maps the lock file at path with
// the layout layout, as mdb_env_setup_locks does. It returns nil, nil for
// a read-only environment on a read-only file system: C then uses no lock
// file. mode is the permission of a new lock file (and, on macOS, of new
// semaphores); maxReaders the number of reader slots a new table gets.
//
// The first opener, the one that gets the exclusive lock on byte 0 (fcntl,
// on Windows LockFileEx),
// writes a fresh table of layout's version and keeps that lock until
// Downgrade. It does so only over a file that may be a lock file
// (mayInitialise); any other file is refused with format.Invalid and left
// as it is (C sets up whatever file the path names, rlmdb
// KNOWN_C_BUGS.md row 80). Every other opener waits for a shared
// lock on byte 0 and validates the table: a wrong magic is format.Invalid,
// a mti_format other than layout.LockFormat (the other version, or the
// same version of another platform or libc) is format.VersionMismatch. An
// existing file larger than needed gives more slots (MaxReaders), a
// smaller one fewer, as in C; only the first opener grows it.
//
// Errors are format.Errno values (LMDB's codes), syscall.Errno values
// (possibly wrapped in *os.PathError), or ErrNoSharedLocks.
//
// Where the last user of the environment removes the shared locks
// (semaphores, Objects.removedByLastUser), it does so holding byte 0
// exclusively, and an opener that failed its exclusive probe while that
// process still held the environment open gets its shared lock only after
// they are gone. (On Windows nobody removes the named mutexes, but the
// kernel destroys them with the last user's handles, which it closes
// before it releases the lock file: the same.) C fails the open then
// (rlmdb KNOWN_C_BUGS.md row 47); here the lock file is closed, which
// releases the shared lock, and the open starts again with the exclusive
// probe, which then either succeeds (this process creates the locks) or
// waits for the process that does create them to downgrade. Locks are only ever created under the exclusive lock, so every
// process that attaches uses the same ones. After removedRetries tries (a
// lock file that names locks which do not exist while other processes hold
// it open: damage), the open fails with ENOENT.
func Open(path string, mode os.FileMode, maxReaders uint32, readOnly bool, layout *Layout) (*Region, error) {
	return OpenClaimed(path, mode, maxReaders, readOnly, layout, nil)
}

// FileClaim is how the process's registry of open environments
// (internal/engine registry.go) gets to see the lock file before it is
// locked.
type FileClaim interface {
	// ClaimLockFile claims f, just opened and not locked yet. An error
	// means the process has that file open in another role, under whatever
	// name; f is then taken over (closed, or kept open if closing it would
	// drop another handle's record locks), and the open fails with the
	// error. Record locks do not conflict within a process, so without
	// this the exclusive lock would be granted and the table of an
	// environment open in this process initialised again.
	ClaimLockFile(f *os.File) error
	// ReleaseLockFile gives the claim back, for an open that closed the
	// lock file to start again.
	ReleaseLockFile()
}

// OpenClaimed is Open with the lock file claimed in claim (nil: none)
// before it is locked.
func OpenClaimed(path string, mode os.FileMode, maxReaders uint32, readOnly bool, layout *Layout, claim FileClaim) (*Region, error) {
	if !sharedLocksAvailable {
		return nil, ErrNoSharedLocks
	}
	if layout == nil || maxReaders == 0 {
		return nil, syscall.EINVAL
	}
	for retries := 0; ; retries++ {
		r, err := openOnce(path, mode, maxReaders, readOnly, layout, claim)
		if err != errLocksRemoved {
			return r, err
		}
		if retries == removedRetries {
			return nil, syscall.ENOENT
		}
		// Openers that raced the same closer start again at the same time;
		// a pause lets the first one's probe find the others gone.
		time.Sleep(time.Duration(min(retries+1, 10)) * 200 * time.Microsecond)
	}
}

// removedRetries is how many times OpenClaimed goes back to the exclusive
// probe after finding the shared locks removed, before it gives up.
const removedRetries = 100

// errLocksRemoved: attachLocks found that the locks the lock file names do
// not exist (any more).
var errLocksRemoved = errors.New("lockfile: the shared locks were removed")

// openOnce is one pass of OpenClaimed: open, claim, set up. errLocksRemoved
// if it should start again, with the lock file closed and its claim given
// back.
func openOnce(path string, mode os.FileMode, maxReaders uint32, readOnly bool, layout *Layout, claim FileClaim) (*Region, error) {
	f, err := openLockFile(path, mode)
	if err != nil {
		if readOnly && isReadOnlyFS(err) {
			return nil, nil
		}
		return nil, err
	}
	if claim != nil {
		if err := claim.ClaimLockFile(f); err != nil {
			return nil, err
		}
	}
	r, err := setup(f, mode, maxReaders, layout)
	if err != nil {
		// Closing the descriptor drops our record locks.
		unlockLockFile(f.Fd())
		f.Close()
		if err == errLocksRemoved && claim != nil {
			claim.ReleaseLockFile()
		}
		return nil, err
	}
	return r, nil
}

// setup is the body of mdb_env_setup_locks after the open.
func setup(f *os.File, mode os.FileMode, maxReaders uint32, layout *Layout) (*Region, error) {
	fd := f.Fd()
	// mdb_env_excl_lock: exclusive if possible, else wait for shared.
	exclusive := lockByte(fd, 0, true, false) == nil
	if !exclusive {
		if err := lockByte(fd, 0, false, true); err != nil {
			return nil, err
		}
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if exclusive {
		ok, err := mayInitialise(f, size, layout)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Not a lock file, so it is not changed. The caller closes
			// it, which releases the lock, as for the other errors here.
			return nil, format.Invalid
		}
	}
	length := layout.FileSize(maxReaders)
	if size < length && exclusive {
		if err := f.Truncate(length); err != nil {
			return nil, err
		}
	} else {
		// Use the table of the existing file, whatever was asked for.
		n := layout.ReadersInFile(size)
		if n <= 0 || size > math.MaxInt {
			return nil, format.Invalid
		}
		length, maxReaders = size, uint32(min(n, math.MaxUint32))
	}
	m, err := mapLockFile(fd, int(length))
	if err != nil {
		return nil, err
	}
	var locks *sharedLocks
	if exclusive {
		// Nobody else uses the table: (re)initialise it.
		locks, err = createLocks(m, fd, mode, layout)
		if err == nil {
			m.storeUint32(MagicOffset, Magic)
			m.storeUint32(FormatOffset, layout.LockFormat)
			m.storeUint64(layout.TxnID, 0)
			m.storeUint32(layout.NumReaders, 0)
		}
	} else {
		switch {
		case m.loadUint32(MagicOffset) != Magic:
			err = format.Invalid
		case m.loadUint32(FormatOffset) != layout.LockFormat:
			err = format.VersionMismatch
		default:
			locks, err = attachLocks(m, layout)
		}
	}
	if err != nil {
		m.unmap()
		return nil, err
	}
	return &Region{
		file:       f,
		fd:         fd,
		m:          m,
		locks:      locks,
		layout:     layout,
		maxReaders: maxReaders,
		pid:        int32(os.Getpid()),
		exclusive:  exclusive,
	}, nil
}

// mayInitialise reports whether the exclusive opener may set up f, size
// bytes long, as a lock file (rlmdb LockRegion::may_initialise): if it is
// empty, starts with the lock file's magic (of either version: the opener
// writes a fresh table anyway), or is all zeros as far as the header goes
// (a process that died after it created or extended the file and before it
// wrote the magic leaves that). Anything else, such as another file that
// lock.mdb is a symlink to by mistake, must not be truncated or written. C
// sets up whatever file it finds (rlmdb KNOWN_C_BUGS.md row 80).
func mayInitialise(f *os.File, size int64, layout *Layout) (bool, error) {
	n := min(size, int64(layout.Readers))
	if n <= 0 {
		return true, nil
	}
	head := make([]byte, n)
	got, err := f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return false, err
	}
	head = head[:got]
	var magic [4]byte
	binary.NativeEndian.PutUint32(magic[:], Magic)
	if bytes.HasPrefix(head, magic[:]) {
		return true, nil
	}
	for _, b := range head {
		if b != 0 {
			return false, nil
		}
	}
	return true, nil
}

// Layout is the region's lock-file layout.
func (r *Region) Layout() *Layout { return r.layout }

// IsExclusive reports whether this process still holds the exclusive lock
// on byte 0, i.e. it initialised the table and has not called Downgrade.
func (r *Region) IsExclusive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exclusive
}

// Downgrade publishes txnid as the last committed transaction (mti_txnid)
// and converts the exclusive lock on byte 0 into a shared one, letting
// other openers in (mdb_env_share_locks; the caller passes the txnid of
// the newest meta page).
func (r *Region) Downgrade(txnid uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m.storeUint64(r.layout.TxnID, txnid)
	if err := downgradeLock(r.fd); err != nil {
		return err
	}
	r.exclusive = false
	return nil
}

// MaxReaders is the number of reader slots in the table (me_maxreaders).
func (r *Region) MaxReaders() uint32 { return r.maxReaders }

// LockWriter blocks until this process owns the writer lock (me_wmutex),
// for a write transaction: other writers, threads or processes, C or Go,
// wait until UnlockWriter.
//
// The writer lock is a robust pthread mutex on Linux, FreeBSD, illumos and
// Solaris (on Android a pthread mutex that is not robust) and a named
// mutex on Windows, each of which belongs to the OS thread that locked it.
// LockWriter therefore pins the calling goroutine to its OS thread
// (runtime.LockOSThread; pins nest, so a caller that pinned already is
// fine) until UnlockWriter, which must be called by the same goroutine. On
// macOS and the other BSDs the lock is a semaphore and the pin is not
// needed, but it is kept for the same semantics everywhere. If the
// goroutine exits holding a robust mutex, its thread ends (Linux, FreeBSD,
// illumos, Solaris, Windows), and the next locker anywhere recovers as
// from a dead process; but Go never ends the main thread, so a goroutine
// that exits there holding the lock leaves it held until the process
// exits. On Android a writer that dies holding the mutex leaves it held, as
// with the semaphores of macOS.
//
// If the previous owner died holding the lock (Linux, FreeBSD, illumos and
// Solaris, EOWNERDEAD; Windows, WAIT_ABANDONED; the SysV semaphores of
// version 2 lock files on OpenBSD, NetBSD and DragonFly, the flag the
// holder left set), this repairs the state as mdb_mutex_failed does for
// the writer: it publishes newestTxnid() (the txnid of the newest meta
// page) in mti_txnid, so that the next writer cannot overwrite pages that
// meta refers to, clears the slots of dead readers, and marks the mutex
// consistent. If any
// step fails, the lock is released without being marked consistent, which
// leaves a robust mutex permanently unusable (ENOTRECOVERABLE) rather than
// letting a writer work on unrepaired state (a Windows mutex or a SysV
// semaphore is released normally, as C releases it: rlmdb KNOWN_C_BUGS.md
// row 40).
func (r *Region) LockWriter(newestTxnid func() (uint64, error)) error {
	runtime.LockOSThread()
	st, err := r.locks.w.lock()
	if err != nil {
		runtime.UnlockOSThread()
		return err
	}
	if st == lockOwnerDied {
		if err := r.repairWriter(newestTxnid); err != nil {
			_ = r.locks.w.unlock()
			runtime.UnlockOSThread()
			return err
		}
	}
	r.writers.Add(1)
	return nil
}

// repairWriter is mdb_mutex_failed for the writer mutex.
func (r *Region) repairWriter(newestTxnid func() (uint64, error)) error {
	txnid, err := newestTxnid()
	if err != nil {
		return err
	}
	r.SetTxnID(txnid)
	if _, err := r.readerCheck0(false); err != nil {
		return err
	}
	return r.locks.w.consistent()
}

// UnlockWriter releases the writer lock (UNLOCK_MUTEX(env->me_wmutex)) and
// the OS-thread pin of LockWriter. It must be called by the goroutine that
// called LockWriter; on Linux another thread gets EPERM (on Windows
// ERROR_NOT_OWNER) and the lock stays held.
func (r *Region) UnlockWriter() error {
	if err := r.locks.w.unlock(); err != nil {
		return err
	}
	r.writers.Add(-1)
	runtime.UnlockOSThread()
	return nil
}

// WriterBelongsToThread reports whether the writer lock belongs to the OS
// thread that took it, so that no other thread can release it: the robust
// pthread mutexes of Linux, FreeBSD, illumos and Solaris and the named
// mutexes of Windows; not the semaphores of macOS and the other BSDs, nor
// Android's mutex, which is not robust and which any thread unlocks. The
// engine then refuses to end a write transaction on another thread
// (internal/engine/thread.go), as rlmdb's C API does (rlmdb eec91392).
func (r *Region) WriterBelongsToThread() bool { return writerBelongsToThread(r.layout) }

// ThreadToken identifies the calling OS thread as the lock's C library
// sees it: pthread_self (Windows: GetCurrentThreadId), what
// mdb_txn_renew0 stores in mr_tid. The engine names the thread of a write
// transaction with it (internal/engine/thread.go). Where the locks go
// through cgo it costs one cgo call, about 20 ns on Linux arm64, where
// gettid(2) (sys.ThreadID, which the engine takes without a lock file)
// costs about 140 ns in a VM.
func (r *Region) ThreadToken() uint64 { return threadID() }

// TxnID is mti_txnid: the last committed transaction.
func (r *Region) TxnID() uint64 { return r.m.loadUint64(r.layout.TxnID) }

// SetTxnID sets mti_txnid (by a writer after its commit, and when
// recovering from a dead writer).
func (r *Region) SetTxnID(txnid uint64) { r.m.storeUint64(r.layout.TxnID, txnid) }

// NumReaders is mti_numreaders as stored: the high-water mark of used
// slots (me_numreaders of mdb_env_info). It may exceed MaxReaders in a
// damaged file; the slot scans clamp it.
func (r *Region) NumReaders() uint32 { return r.m.loadUint32(r.layout.NumReaders) }

// numReaders is mti_numreaders clamped to the slots we have mapped, so a
// damaged value cannot make us read outside the table.
func (r *Region) numReaders() int { return int(min(r.NumReaders(), r.maxReaders)) }

func (r *Region) slotPID(i int) int32 { return r.m.loadInt32(r.layout.ReaderOffset(i) + ReaderPID) }

func (r *Region) setSlotPID(i int, pid int32) {
	r.m.storeInt32(r.layout.ReaderOffset(i)+ReaderPID, pid)
}

// slotTID is mr_tid of slot i: a pthread_t (8 bytes) on Unix, a DWORD on
// Windows.
func (r *Region) slotTID(i int) uint64 {
	off := r.layout.ReaderOffset(i) + ReaderTID
	if ReaderTIDSize == 4 {
		return uint64(r.m.loadUint32(off))
	}
	return r.m.loadUint64(off)
}

func (r *Region) setSlotTID(i int, tid uint64) {
	off := r.layout.ReaderOffset(i) + ReaderTID
	if ReaderTIDSize == 4 {
		r.m.storeUint32(off, uint32(tid))
		return
	}
	r.m.storeUint64(off, tid)
}

// SlotTxnID is mr_txnid of slot i.
func (r *Region) SlotTxnID(i int) uint64 {
	return r.m.loadUint64(r.layout.ReaderOffset(i) + ReaderTxnID)
}

// SetSlotTxnID sets mr_txnid of slot i (a reader pinning a snapshot).
func (r *Region) SetSlotTxnID(i int, txnid uint64) {
	r.m.storeUint64(r.layout.ReaderOffset(i)+ReaderTxnID, txnid)
}

// lockReaders takes the reader-table mutex (me_rmutex), pinned to the OS
// thread until unlockReaders, repairing the table if its previous owner
// died (LOCK_MUTEX with mdb_mutex_failed for the reader mutex: check all
// readers, mark consistent).
func (r *Region) lockReaders() error {
	runtime.LockOSThread()
	st, err := r.locks.r.lock()
	if err != nil {
		runtime.UnlockOSThread()
		return err
	}
	if st == lockOwnerDied {
		_, err = r.readerCheck0(true)
		if err == nil {
			err = r.locks.r.consistent()
		}
		if err != nil {
			r.unlockReaders()
			return err
		}
	}
	return nil
}

func (r *Region) unlockReaders() {
	_ = r.locks.r.unlock()
	runtime.UnlockOSThread()
}

// AcquireSlot claims a free reader slot for this process, as
// mdb_txn_renew0 does for a read transaction without one, and returns its
// index. The slot's txnid is IdleTxnID (owned, not in a transaction) until
// PublishCurrentTxnID. format.ReadersFull if every slot is taken.
//
// This is the only reader operation that takes the reader mutex; a slot,
// once owned, is reused for later transactions without it (Reset,
// Publish), as in C and rlmdb.
func (r *Region) AcquireSlot() (int, error) {
	r.mu.Lock()
	if !r.liveReader {
		// mdb_reader_pid(Pidset): advertise that this process is alive
		// (nothing on Windows).
		if err := setPIDLock(r.fd, r.pid); err != nil {
			r.mu.Unlock()
			return 0, err
		}
		r.liveReader = true
	}
	r.mu.Unlock()

	if err := r.lockReaders(); err != nil {
		return 0, err
	}
	defer r.unlockReaders()
	nr := r.numReaders()
	i := 0
	for i < nr && r.slotPID(i) != 0 {
		i++
	}
	if i >= int(r.maxReaders) {
		return 0, format.ReadersFull
	}
	// Claim the slot carefully, since other code uses the table without
	// the mutex: first reset it, next publish it in mti_numreaders. After
	// that it is safe for an environment close to touch it. Writing our
	// pid finally claims it.
	r.setSlotPID(i, 0)
	r.SetSlotTxnID(i, IdleTxnID)
	r.setSlotTID(i, threadID())
	if i == nr {
		nr++
		r.m.storeUint32(r.layout.NumReaders, uint32(nr))
	}
	for {
		cur := r.closeReaders.Load()
		if uint32(nr) <= cur || r.closeReaders.CompareAndSwap(cur, uint32(nr)) {
			break
		}
	}
	r.setSlotPID(i, r.pid)
	return i, nil
}

// SlotIsIdleAndOurs reports whether slot i is still this process's and
// idle (mr_pid == me_pid and mr_txnid == (txnid_t)-1); mdb_txn_renew0
// returns MDB_BAD_RSLOT otherwise.
func (r *Region) SlotIsIdleAndOurs(i int) bool {
	return r.slotPID(i) == r.pid && r.SlotTxnID(i) == IdleTxnID
}

// PublishCurrentTxnID stores the current mti_txnid in slot i and returns
// it, re-reading until both agree (ITS#7970: a writer may commit between
// our read and our store).
func (r *Region) PublishCurrentTxnID(i int) uint64 {
	for {
		t := r.TxnID()
		r.SetSlotTxnID(i, t)
		if r.TxnID() == t {
			return t
		}
	}
}

// ResetSlot marks slot i as owned but not in a transaction
// (mdb_txn_reset).
func (r *Region) ResetSlot(i int) { r.SetSlotTxnID(i, IdleTxnID) }

// ReleaseSlot gives slot i up (mdb_txn_end with MDB_END_SLOT).
func (r *Region) ReleaseSlot(i int) {
	r.SetSlotTxnID(i, IdleTxnID)
	r.setSlotPID(i, 0)
}

// FindOldest is mdb_find_oldest: the oldest snapshot any reader still
// uses, or txnid-1 if none is older.
func (r *Region) FindOldest(txnid uint64) uint64 {
	oldest := txnid - 1
	for i := r.numReaders() - 1; i >= 0; i-- {
		if r.slotPID(i) != 0 {
			oldest = min(oldest, r.SlotTxnID(i))
		}
	}
	return oldest
}

// ReaderList returns the occupied slots, as mdb_reader_list walks them
// (format.FormatReaderList prints them as C does).
func (r *Region) ReaderList() []format.ReaderInfo {
	var list []format.ReaderInfo
	for i := 0; i < r.numReaders(); i++ {
		pid := r.slotPID(i)
		if pid == 0 {
			continue
		}
		txnid := r.SlotTxnID(i)
		list = append(list, format.ReaderInfo{
			PID:    pid,
			Thread: r.slotTID(i),
			TxnID:  txnid,
			InTxn:  txnid != IdleTxnID,
		})
	}
	return list
}

// ReaderCheck is mdb_reader_check: it clears the slots of processes that
// died without cleaning up and returns how many it cleared.
func (r *Region) ReaderCheck() (int, error) { return r.readerCheck0(false) }

// pidAlive is mdb_reader_pid(Pidcheck): false only if the process is
// certainly dead (nobody holds the lock on byte pid; on Windows, the
// process does not exist any more).
func (r *Region) pidAlive(pid int32) bool { return pidAlive(r.fd, pid) }

// readerCheck0 is mdb_reader_check0; rlocked is set if the caller holds the
// reader mutex already.
func (r *Region) readerCheck0(rlocked bool) (int, error) {
	rdrs := r.numReaders()
	var checked []int32 // sorted, as mdb_pid_insert keeps them
	count := 0
	for i := 0; i < rdrs; i++ {
		pid := r.slotPID(i)
		if pid == 0 || pid == r.pid {
			continue
		}
		at := sort.Search(len(checked), func(k int) bool { return checked[k] >= pid })
		if at < len(checked) && checked[at] == pid {
			continue
		}
		checked = append(checked, 0)
		copy(checked[at+1:], checked[at:])
		checked[at] = pid
		if r.pidAlive(pid) {
			continue
		}
		// Stale reader found.
		j := i
		if !rlocked {
			runtime.LockOSThread()
			st, err := r.locks.r.lock()
			if err != nil {
				runtime.UnlockOSThread()
				return 0, err
			}
			if st == lockOwnerDied {
				// mdb_mutex_failed checks all readers itself.
				_, err = r.readerCheck0(true)
				if err == nil {
					err = r.locks.r.consistent()
				}
				if err != nil {
					r.unlockReaders()
					return 0, err
				}
				rdrs = 0
			} else if r.pidAlive(pid) {
				// Recheck: a new process may have reused the pid.
				j = rdrs
			}
		}
		for ; j < rdrs; j++ {
			if r.slotPID(j) == pid {
				r.setSlotPID(j, 0)
				count++
			}
		}
		if !rlocked {
			r.unlockReaders()
		}
	}
	return count, nil
}

// Header returns a copy of the lock-file header, read through the mapping
// (reading the file through another descriptor would drop this process's
// record locks when that descriptor is closed).
func (r *Region) Header() HeaderSnapshot {
	h, _ := ReadHeader(r.m.readBytes(0, r.layout.Readers), r.layout)
	return h
}

// Close is the lock-file part of mdb_env_close0: it clears the slots this
// process still owns, closes the shared locks (on macOS also removing the
// semaphores if no other process uses the environment), unmaps the table
// and closes the file, which releases this process's record locks (on
// Windows they are released explicitly first, as C does).
//
// If a goroutine still holds the writer lock (LockWriter without
// UnlockWriter) and the lock is a mutex in the file (Linux, Android,
// FreeBSD, illumos, Solaris), the mapping is left in place: the holding
// thread's robust list points into it, and the kernel reads that list when
// the thread exits.
// Other locks are not in the mapping (semaphores, Windows mutexes), so it
// is removed as C removes it; on Windows a mapped file cannot be deleted.
func (r *Region) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()

	// Without the reader mutex, as C: only our own slots, each cleared
	// atomically.
	for i := int(min(r.closeReaders.Load(), r.maxReaders)) - 1; i >= 0; i-- {
		if r.slotPID(i) == r.pid {
			r.setSlotPID(i, 0)
		}
	}
	// With semaphores, the last user removes them: that is, we can (still)
	// take the exclusive lock on byte 0.
	lastUser := r.layout.Objects.removedByLastUser() && lockByte(r.fd, 0, true, false) == nil
	r.locks.close(lastUser)
	var err error
	if r.writers.Load() == 0 || r.layout.Objects != PthreadMutexes {
		err = r.m.unmap()
	}
	// Windows releases the lock on byte 0 now rather than "not necessarily
	// at once" after the handle closes (mdb_env_close0).
	unlockLockFile(r.fd)
	if cerr := r.file.Close(); err == nil {
		err = cerr
	}
	return err
}
