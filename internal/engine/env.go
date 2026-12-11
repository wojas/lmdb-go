// The environment: data file, lock file, memory map, meta pages (rlmdb
// core/env.rs; mdb_env_open, mdb_env_open2, mdb_env_read_header,
// mdb_env_init_meta, mdb_env_close0, mdb_env_stat, mdb_env_info).
//
// Open follows mdb_env_open (mdb.c line 5102):
//
//  1. Resolve file names (mdb_fname_init): path/data.mdb and path/lock.mdb,
//     or with MDB_NOSUBDIR path and path-lock. Claim the environment in the
//     process-wide registry (registry.go; not in C), before the lock file is
//     touched, also under another name (a hard link, a bind mount): a second
//     open could set up the open handle's lock file again.
//  2. Decide the data-file format (SniffFormat: magic and version of the
//     first meta page; not in C, which handles one format). An existing
//     file keeps its format, a new one gets the requested format or the
//     default. This happens before the lock file is touched, so opening a
//     file of the other format never re-initialises a peer's lock file.
//  3. Unless read-only or MDB_NOLOCK, set up the lock file first; it is
//     claimed in the registry before it is locked. Read-only environments
//     open the data file first (it must exist).
//  4. Open the data file (O_RDWR|O_CREAT, or O_RDONLY; on Windows shared
//     for reading and writing only, as C opens it).
//  5. mdb_env_open2: read both meta pages with pread and take the newer
//     one, with MDB_PREVSNAPSHOT the older one; an empty file is a
//     new environment whose meta pages are written at once, with the OS
//     page size (1.0: or the one asked for) capped at the format's
//     maximum. A 1.0 file using encryption or checksums is refused. The map
//     size is the configured one, else the one recorded in the meta,
//     raised to cover all pages in use. Map the file read-only (on
//     Windows as the C release of the format does there: sys.MapData).
//  6. Open the O_DSYNC descriptor for meta-page writes (me_mfd), by name as
//     in C, so it is claimed like the data file.
//  7. If we initialised the lock table, publish the current txnid and
//     downgrade to a shared lock (mdb_env_share_locks). With
//     MDB_PREVSNAPSHOT, publish the previous snapshot's txnid instead and
//     keep the exclusive lock: a writer shares it at its first commit
//     (endPrevSnapshot), a read-only environment keeps it until it is
//     closed. A writer with the flag that did not get the exclusive lock
//     fails with MDB_ENV_BUSY (step 3); a read-only environment that got
//     a shared lock leaves the lock file alone and takes the previous
//     snapshot in each read transaction (takePrevious), where C publishes
//     it in the lock file every other process uses (rlmdb
//     KNOWN_C_BUGS.md row 68).
//
// MDB_PREVSNAPSHOT (LMDB 1.0's flag; rlmdb eed4cb5, 9ce7815, eff18f3,
// b629dcb) works for both formats: it is a per-process choice, and the
// commit leaves what a writer on that snapshot leaves. The flag lasts
// until the first commit that writes, also a prepared transaction's (or
// a rollback, rollback.go); meanwhile pickMeta takes the older meta page,
// so Info, Stat and SetMapSize report it, as C does. C 1.0's bugs around
// it are not ported (rlmdb KNOWN_C_BUGS.md rows 67 to 71): its first
// commit publishes the older txnid (endPrevSnapshot), a read-only handle
// that shares the environment publishes the older txnid in the lock file
// (takePrevious), a plain copy names the latest commit but stops at the
// previous snapshot's end (copy.go, snapshotMetas), a handle that closes
// holding the exclusive lock leaves the previous snapshot's txnid to the
// processes that waited (teardown), and a rollback keeps the flag
// (rollback.go). A NoLock handle with the flag has the data file to itself
// in the process until its first commit (registry.go, shareRegistration).

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// Options are the settings of mdb_env_create + mdb_env_set_* for Open.
type Options struct {
	// MapSize is mdb_env_set_mapsize; 0 uses the size recorded in the file
	// (1 MiB for a new one). It is raised if the file holds more data.
	MapSize int64
	// MaxReaders is mdb_env_set_maxreaders (0: 126), at most
	// format.MaxReadersLimit (Open fails with EINVAL beyond it, rlmdb
	// KNOWN_C_BUGS.md row 60). An existing lock file keeps its size, also a
	// larger one.
	MaxReaders uint32
	// MaxDBs is mdb_env_set_maxdbs, at most format.MaxDBsLimit (Open fails
	// with EINVAL beyond it, rlmdb KNOWN_C_BUGS.md row 54).
	MaxDBs uint32
	// Flags are the MDB_* environment flags. Bits that are not 0.9
	// environment flags fail with EINVAL, but for 1.0's MDB_PREVSNAPSHOT,
	// which works for both formats. MDB_WRITEMAP writes through a
	// writable map (see Env.writeMap); MDB_RDONLY drops it.
	Flags uint32
	// Format requests a data-file format (0: none). An existing file keeps
	// its format; asking for the other is MDB_VERSION_MISMATCH. A new
	// environment gets this format, else NewEnvFormat's.
	Format format.Format
	// PageSize is 1.0's mdb_env_set_pagesize for a new 1.0 environment (0:
	// the OS page size). EINVAL for 0.9 or a size that is not a power of
	// two from 256 to 65536.
	PageSize int
	// Mode is the file mode for new files (0: 0644).
	Mode os.FileMode
	// OpenLock opens the lock file (lockfile.Open). Required unless
	// MDB_NOLOCK is set.
	OpenLock OpenLockFunc
	// ReadEnvironment makes Open read rlmdb's environment variables
	// (variables.go): FeaturesEnv and the experimental DefaultFormatEnv,
	// unless IgnoreEnv is set or the process runs privileged. Off unless
	// set, as in rlmdb's Rust API; the public API sets it unless the
	// program turns it off, as rlmdb's C API does.
	ReadEnvironment bool
	// Features is what the program asked for, feature by feature
	// (feature.go); it wins over FeaturesEnv.
	Features FeatureRequests
}

// Env is an open LMDB environment (MDB_env). Its methods may be called
// from any goroutine.
type Env struct {
	// dmap is the current data map. Transactions take a reference on the
	// map current when they begin, so SetMapSize can install a new map
	// without invalidating slices held by live transactions.
	dmap  atomic.Pointer[sys.DataMap]
	mapMu sync.Mutex

	metaFile *os.File // me_mfd: O_DSYNC, nil for read-only
	dataFile *os.File
	// lock is the reader table and writer lock: the lock file's
	// (lockFile), or an in-memory one (MemLock) without a lock file
	// (MDB_NOLOCK, or a read-only file system), see AGENTS.md rule 2a.
	lock     LockRegion
	lockFile bool
	// mem is lock without a lock file: the in-memory region, under NoLock
	// shared by every handle of the data file in the process (registry.go).
	mem *MemLock
	// gate holds read transactions back while an incremental load
	// rewrites the data file (incr.go): this handle's, or with mem the one
	// every handle of the file in this process shares.
	gate *loadGate
	// slots are the idle reader slots this process keeps for its next
	// read transactions (slotpool.go).
	slots slotPool

	dbis dbiRegistry

	flags atomic.Uint32
	// fatal is MDB_FATAL_ERROR: a meta page write (or the sync after it)
	// failed; every new transaction fails with MDB_PANIC.
	fatal atomic.Bool
	// metaSyncFault is the errno the sync after the next meta page write
	// is to fail with (0: none), for tests (FailNextMetaSync).
	metaSyncFault atomic.Int32
	// metaWriteHook runs once the next meta page write of this handle
	// reached the file, for tests (AfterNextMetaWrite).
	metaWriteHook atomic.Pointer[func()]

	// writerMu serialises the write transactions of this handle and guards
	// writer; the lock region's writer lock (taken after it) serialises
	// them with other processes' (the lock file's mutex) or, under NoLock,
	// with the other handles' of the file in this process (the shared
	// in-memory region).
	writerMu sync.Mutex
	writer   writerState
	// writerThread is the OS thread (sys.ThreadID) of this handle's open
	// top-level write transaction, 0 while there is none: a second one
	// begun on that thread would wait for itself (thread.go).
	writerThread atomic.Uint64
	// writerThreadOwned: the lock file's writer lock belongs to the thread
	// that took it (WriterBelongsToThread), so only that thread can end a
	// top-level write transaction (thread.go).
	writerThreadOwned bool
	// threadTokens names OS threads for the thread rule: the lock file's
	// (pthread_self through its cgo calls), or nil for sys.ThreadID.
	threadTokens interface{ ThreadToken() uint64 }

	// features are the opt-in features on in this handle (feature.go),
	// as Open resolved them.
	features featureSet

	pageSize int
	mapSize  atomic.Int64
	// dirtyLimit is MDB_IDL_UM_MAX, lowered by tests to make small
	// transactions spill.
	dirtyLimit atomic.Int64
	maxReaders uint32
	layout     *format.Layout
	// prevShared: opened read-only with MDB_PREVSNAPSHOT next to other
	// processes (a shared lock on the lock file): read transactions take
	// the older meta page under the writer lock (takePrevious), and the
	// lock file's mti_txnid is never touched (rlmdb KNOWN_C_BUGS.md row 68).
	prevShared bool
	nodeMax    int
	maxKey     int
	path       string
	regKey     envID

	closeOnce sync.Once
	// closed is set by Close: no new transactions, no Renew.
	closed atomic.Bool
	// liveMaps counts the data maps not yet unmapped. The environment is
	// torn down (lock region, files, registry entry) when it drops to 0,
	// which happens only after Close: see Close.
	liveMaps     atomic.Int32
	teardownOnce sync.Once
}

// writerState is the per-environment state of the single write
// transaction that C keeps in MDB_env.
type writerState struct {
	// pgOldest is me_pgoldest.
	pgOldest uint64
	// pbufPad is me_pbuf->mp_pad: the key size field of C's scratch page
	// for MDB_DUPSORT puts, which outlives transactions; a sub-page made
	// from a single item of a non-DUPFIXED database inherits it.
	pbufPad uint16
	// txn is the top-level write transaction, reused by every one as C
	// reuses me_txn0 (nil until the first): with it its DB table (me_maxdbs
	// long; its generation makes reuse O(1)), dirty list and page pool,
	// cursor arena, spill set and page lists, so that a small write
	// transaction allocates nothing.
	txn *Txn
	// newestTxnID is the callback of LockWriter, made once (a closure
	// passed through an interface escapes: one allocation per call).
	newestTxnID func() (uint64, error)
	// waitMap is the map the goroutine waiting in LockWriter pinned before
	// it began to wait (see lockWriter).
	waitMap *sys.DataMap
}

// canonicalPath is the absolute form of the data file's path with
// symlinks resolved: of the file, or of its directory while the file does
// not exist.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(abs); err == nil {
		return p, nil
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		if runtime.GOOS == "windows" {
			// Keyed by its absolute path instead: the open that follows
			// then fails with the error C gets from opening a file in the
			// directory (ERROR_PATH_NOT_FOUND for a missing one, where
			// resolving it says ERROR_FILE_NOT_FOUND). On Unix both are
			// ENOENT. (rlmdb core/registry.rs, resolve.)
			return abs, nil
		}
		return "", sys.Errno(err)
	}
	return filepath.Join(dir, filepath.Base(abs)), nil
}

// fileNames is mdb_fname_init: the data and lock file names.
func fileNames(path string, noSubdir bool) (data, lock string) {
	if noSubdir {
		return path, path + "-lock"
	}
	return filepath.Join(path, "data.mdb"), filepath.Join(path, "lock.mdb")
}

// Open opens the environment at path (mdb_env_open; see the file comment
// for the sequence).
func Open(path string, opts Options) (env *Env, err error) {
	flags := opts.Flags
	maxReaders := opts.MaxReaders
	if maxReaders == 0 {
		maxReaders = format.DefaultReaders
	}
	if flags&^(format.Changeable|format.Changeless) != 0 ||
		maxReaders > format.MaxReadersLimit || opts.MaxDBs > format.MaxDBsLimit {
		return nil, syscall.EINVAL
	}
	// Not C: rlmdb's variables, then the features, before any file is
	// touched (a feature error fails the open as a bad flag would).
	vars := newVariables(opts.ReadEnvironment)
	featureVar, hasFeatureVar := vars.get(FeaturesEnv)
	features, err := resolveFeatures(opts.Features, featureVar, hasFeatureVar)
	if err != nil {
		return nil, err
	}
	mode := opts.Mode
	if mode == 0 {
		mode = 0o644
	}
	readOnly := flags&format.ReadOnly != 0
	prev := flags&format.PrevSnapshot != 0
	if readOnly {
		// Silently ignore WRITEMAP when we're only getting read access.
		flags &^= format.WriteMap
	}
	noSubdir := flags&format.NoSubdir != 0
	noLock := flags&format.NoLock != 0
	if !noLock && opts.OpenLock == nil {
		return nil, syscall.EINVAL
	}
	dataPath, lockPath := fileNames(path, noSubdir)

	// With a lock file this refuses a second open before the lock file is
	// touched (closing it would drop the first handle's record locks). A
	// NoLock handle with MDB_PREVSNAPSHOT claims the file for itself until
	// its first commit, as a handle with a lock file does.
	regKey, err := register(path, noSubdir, noLock && !prev)
	if err != nil {
		return nil, err
	}
	e := &Env{regKey: regKey, path: path, features: features}
	defer func() {
		if err != nil {
			e.release()
		}
	}()

	// Decide the format before the lock file is touched.
	found, hasFound, err := sniffDataFile(dataPath)
	if err != nil {
		return nil, err
	}
	f, err := chooseFormat(found, hasFound, opts.Format, vars)
	if err != nil {
		return nil, err
	}
	layout := f.Layout()
	newPageSize := 0
	if opts.PageSize != 0 {
		if layout.Format != format.V10 || !validSetPageSize(opts.PageSize, layout) {
			return nil, syscall.EINVAL
		}
		newPageSize = opts.PageSize
	}

	if !readOnly && !noLock {
		if e.lock, err = opts.OpenLock(lockPath, mode, maxReaders, false, f, &e.regKey); err != nil {
			return nil, err
		}
		// A writer on the previous snapshot must be the only user.
		if prev && e.lock != nil && !e.lock.IsExclusive() {
			return nil, format.EnvBusy
		}
	}
	if e.dataFile, err = sys.OpenEnvFile(dataPath, readOnly, mode); err != nil {
		return nil, sys.Errno(err)
	}
	// The NoLock handles of one data file in this process share the
	// in-memory region; with a lock file the data file must not be open
	// in the process under another name either.
	shared, err := registerFile(&e.regKey, e.dataFile)
	if err != nil {
		e.dataFile = nil // the registry's now
		return nil, err
	}
	if readOnly && !noLock {
		if e.lock, err = opts.OpenLock(lockPath, mode, maxReaders, true, f, &e.regKey); err != nil {
			return nil, err
		}
	}
	// Without a lock file (MDB_NOLOCK, or OpenLock returned nil for a
	// read-only file system) readers are tracked in memory: NoLock removes
	// only the cross-process locking (AGENTS.md rule 2a). The table has no
	// reader limit, as C's MDB_NOLOCK has none; under NoLock it is the one
	// every handle of the file in this process shares (registry.go).
	e.lockFile = e.lock != nil
	if o, ok := e.lock.(interface{ WriterBelongsToThread() bool }); ok {
		e.writerThreadOwned = o.WriterBelongsToThread()
	}
	if o, ok := e.lock.(interface{ ThreadToken() uint64 }); ok {
		e.threadTokens = o
	}
	if !e.lockFile {
		e.mem = shared
		if e.mem == nil {
			// A read-only file system: the only handle of the file.
			e.mem = NewMemLock(0)
		}
		e.lock = e.mem
		e.gate = &e.mem.gate
	} else {
		// One handle per lock file in the process (registry.go).
		e.gate = new(loadGate)
	}

	// mdb_env_open2
	meta, meta0, haveHeader, err := readHeader(e.dataFile, layout, prev)
	// Another NoLock handle of the process may be setting up the same new
	// file (its size grows while the meta pages are written). Without a
	// complete header, wait for that under the file's writer lock and read
	// again; an empty file is then set up under the lock, so one handle
	// writes the meta pages and the others see them. (A goroutine with a
	// write transaction of the file in another handle always finds a
	// complete header, so it never waits here.)
	var setup *MemLock // holds its writer lock until the header is there
	if shared != nil && (err != nil || !haveHeader) {
		setup = shared
		_ = setup.LockWriter(nil)
		defer func() {
			if setup != nil {
				_ = setup.UnlockWriter()
			}
		}()
		meta, meta0, haveHeader, err = readHeader(e.dataFile, layout, prev)
	}
	if err != nil {
		return nil, err
	}
	var pageSize int
	newEnv := !haveHeader
	if haveHeader {
		pageSize = int(meta.PageSize())
	} else {
		// me_os_psize, which mdb_env_set_pagesize replaces in 1.0.
		pageSize = newPageSize
		if pageSize == 0 {
			pageSize = sys.OSPageSize()
		}
		pageSize = min(pageSize, layout.MaxPageSize)
		meta = format.NewEnvMeta(layout, uint32(pageSize), format.DefaultMapSize, flags)
	}
	// C does not check the page size of an existing file. The range is the
	// format's: smaller 0.9 pages cannot hold its largest keys (rlmdb
	// KNOWN_C_BUGS.md row 48).
	if pageSize&(pageSize-1) != 0 || pageSize < layout.MinPageSize || pageSize > layout.MaxPageSize {
		return nil, format.Invalid
	}
	if layout.Format == format.V10 && !newEnv {
		if err := checkV10Features(e.dataFile, pageSize, meta0.EnvFlags()); err != nil {
			return nil, err
		}
	}
	mapSize := opts.MapSize
	if mapSize == 0 {
		mapSize = int64(meta.MapSize)
	}
	// Make sure mapsize >= committed data size, even when using
	// mm_mapsize, which could be broken in old files (ITS#7789).
	if meta.LastPgno >= uint64(1<<62)/uint64(pageSize) {
		return nil, format.Invalid
	}
	mapSize = max(mapSize, int64(meta.LastPgno+1)*int64(pageSize))
	meta.MapSize = uint64(mapSize)

	if newEnv {
		// mdb_env_init_meta: write both meta pages before mapping, so the
		// file is valid even if the rest of the open fails.
		buf := make([]byte, 2*pageSize)
		meta.WriteInitialPages(buf, pageSize, layout)
		if err := sys.WriteAt(e.dataFile, buf, 0); err != nil {
			return nil, err
		}
	}
	if setup != nil {
		_ = setup.UnlockWriter()
		setup = nil
	}
	e.pageSize = pageSize
	e.flags.Store(flags)
	e.layout = layout
	err = e.extendForMap(mapSize, func() error {
		return e.lock.LockWriter(func() (uint64, error) {
			newest, _, ok, err := readHeader(e.dataFile, layout, false)
			if err == nil && !ok {
				err = format.Invalid
			}
			return newest.TxnID, err
		})
	})
	if err != nil {
		return nil, err
	}
	m, err := e.newMap(mapSize)
	if err != nil {
		return nil, err
	}
	e.dmap.Store(m)
	if !readOnly {
		// Synchronous fd for meta writes. Needed even with
		// MDB_NOSYNC/MDB_NOMETASYNC, in case these get reset.
		if e.metaFile, err = sys.OpenDSync(dataPath); err != nil {
			return nil, err
		}
		// It is the data file unless the name now leads elsewhere.
		if _, err = registerFile(&e.regKey, e.metaFile); err != nil {
			e.metaFile = nil // the registry's now
			return nil, err
		}
	}

	e.maxReaders = maxReaders
	if e.lockFile {
		e.maxReaders = e.lock.MaxReaders()
	}
	e.slots.init(e.maxReaders, e.lock.MaxReaders())
	e.dbis.init(opts.MaxDBs)
	e.mapSize.Store(mapSize)
	e.dirtyLimit.Store(format.IDLUMMax)
	e.nodeMax = layout.NodeMax(pageSize)
	e.maxKey = layout.MaxKeySize(pageSize)

	e.prevShared = prev && e.lockFile && !e.lock.IsExclusive()
	switch {
	case !e.lock.IsExclusive():
	case prev && e.lockFile:
		// The previous snapshot is the current one for everyone until the
		// first commit, and everyone is us: we keep the exclusive lock
		// until then (a read-only environment until it is closed).
		e.lock.SetTxnID(meta.TxnID)
	default:
		// The newest meta page, or with MDB_PREVSNAPSHOT (NoLock, or a
		// read-only file system: the handle's own region) the older one.
		cur, err := e.pickMeta()
		if err != nil {
			return nil, err
		}
		if err := e.lock.Downgrade(cur.TxnID); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// release drops the environment's reference on its current map (Close,
// or a failed Open). The teardown follows when no transaction holds a map
// any more, at once if none does.
func (e *Env) release() {
	if m := e.dmap.Swap(nil); m != nil {
		m.Release()
	} else if e.liveMaps.Load() == 0 {
		e.teardown()
	}
}

// extendForMap makes the data file as long as a map of size bytes for
// writing needs before it is mapped (sys.MapNeedsFileLength: with
// MDB_WRITEMAP, where mdb_env_map sets it with ftruncate or SetEndOfFile,
// and for LMDB 0.9 on Windows, where it sets it with SetEndOfFile either
// way). The file is only
// extended, never shortened, and with a lock file the size is read again
// and the file extended holding the writer mutex (lockWriter takes it):
// pages are committed under it, so none can land past the end just read
// before the extension. C sets the length outright, from a meta page read
// earlier, which also shortens a longer file and cuts such pages (rlmdb
// KNOWN_C_BUGS.md row 57). An opener that holds the lock file exclusively
// has the environment to itself; without a lock file other processes are
// the caller's job, as in C. rlmdb extend_for_map.
func (e *Env) extendForMap(size int64, lockWriter func() error) error {
	if e.isReadOnly() || !sys.MapNeedsFileLength(e.layout.Format == format.V10, e.writeMap()) {
		return nil
	}
	return extendUnder(e.dataFile, size, func() (func() error, error) {
		if !e.lockFile || e.lock.IsExclusive() {
			return func() error { return nil }, nil
		}
		if err := lockWriter(); err != nil {
			return nil, err
		}
		return e.lock.UnlockWriter, nil
	})
}

// extendUnder extends f to size (sys.ExtendFile), holding what lock takes
// until it calls the unlock lock returned: it must keep others from
// committing pages past the end of the file until then. The size read
// before taking it only spares taking it; the extension reads the size
// again. rlmdb extend_under.
func extendUnder(f *os.File, size int64, lock func() (unlock func() error, err error)) error {
	n, err := sys.FileSize(f)
	if err != nil || n >= size {
		return err
	}
	unlock, err := lock()
	if err != nil {
		return err
	}
	err = sys.ExtendFile(f, size)
	if uerr := unlock(); err == nil {
		err = uerr
	}
	return err
}

// newMap maps size bytes of the data file, for writing too with
// MDB_WRITEMAP; the environment counts the map until it is unmapped
// (mapFreed). On Windows an LMDB 1.0 file is mapped with a reserved view it
// grows into, a 0.9 file as far as it reaches, which a writable
// environment has extended to the map size first (extendForMap;
// sys.MapData, on Unix both are the same mmap, which a writable map needs
// as long as the file).
func (e *Env) newMap(size int64) (*sys.DataMap, error) {
	random := e.flags.Load()&format.NoReadahead != 0
	reserve := e.layout.Format == format.V10
	m, err := sys.MapData(e.dataFile, int(size), random, format.NumMetas*e.pageSize, reserve, e.writeMap())
	if err != nil {
		return nil, err
	}
	e.liveMaps.Add(1)
	m.SetOnFree(e.mapFreed)
	return m, nil
}

// mapFreed: a data map was unmapped. While the environment is open it
// holds its current map, and SetMapSize maps the new one before it
// releases the old one, so the count reaches 0 only after Close, when the
// last transaction is gone.
func (e *Env) mapFreed() {
	if e.liveMaps.Add(-1) == 0 {
		e.teardown()
	}
}

// teardown closes what the environment owns, in mdb_env_close0's order
// (the maps are unmapped already): the data file's descriptors, then the
// lock file, and only then the registry entry. No transaction is left, so
// nothing uses the lock region any more.
func (e *Env) teardown() {
	e.teardownOnce.Do(func() {
		if e.metaFile != nil {
			e.metaFile.Close()
		}
		if e.lock != nil {
			// It reads the data file.
			e.publishNewestAtClose()
		}
		if e.dataFile != nil {
			e.dataFile.Close()
		}
		if e.lock != nil {
			// The pooled slots first (the lock file's Close would clear
			// them too, the in-memory table's would not).
			e.slots.drain(e.lock.ReleaseSlot)
			e.lock.Close()
		}
		unregister(e.regKey)
	})
}

// Close closes the environment (mdb_env_close): no transaction can begin
// or Renew from now on (EINVAL). C requires every transaction to have
// ended before; here transactions still alive keep working until they end
// (lmdb-go's finalizers may end them much later), and their snapshots
// stay protected: the environment keeps its lock file (their reader
// slots, and the lock that tells other processes this one is alive), its
// files and its registry entry (so that the same path cannot be opened
// again in this process, with a reader table of its own) until the last
// of them has ended, and is torn down then. Every transaction holds a
// reference on a data map from its begin to its end, Reset included, and
// takes it before it touches the lock region; the teardown runs when the
// last map is unmapped (mapFreed).
func (e *Env) Close() error {
	e.closed.Store(true)
	e.closeOnce.Do(e.release)
	return nil
}

// pin takes a reference on the current map, which keeps the environment
// from being torn down until it is released; EINVAL after Close.
func (e *Env) pin() (*sys.DataMap, error) {
	m, err := e.acquireMap()
	if err != nil {
		return nil, err
	}
	if e.closed.Load() {
		m.Release()
		return nil, syscall.EINVAL
	}
	return m, nil
}

// --- meta pages --------------------------------------------------------------

// The meta pages are read through a data map the reader holds a
// reference on: a transaction through its own map, anything else through
// the current map with a reference taken for the read (readMeta,
// pickMeta). Loading Env.dmap without a reference would race with
// SetMapSize and Close, which release the map and unmap it once its last
// reference goes.

// readMeta reads meta page i (0 or 1) into a private copy, through the
// current map. Other processes may be rewriting it; the caller decides
// whether the copy is consistent.
func (e *Env) readMeta(i int) (format.Meta, error) {
	m, err := e.acquireMap()
	if err != nil {
		return format.Meta{}, err
	}
	defer m.Release()
	return e.readMetaIn(m, i)
}

// readMetaIn is readMeta through m, on which the caller holds a reference.
func (e *Env) readMetaIn(m *sys.DataMap, i int) (format.Meta, error) {
	var buf [format.MetaSize]byte
	if !m.ReadMeta(i*e.pageSize+e.layout.MetaOffset(), buf[:]) {
		return format.Meta{}, format.Corrupted
	}
	meta, ok := format.ReadMeta(buf[:])
	if !ok || meta.Validate(e.layout) != nil {
		return format.Meta{}, format.Corrupted
	}
	return meta, nil
}

// metaIDsIn is mm_last_pg and mm_txnid of meta page i, read through m (on
// which the caller holds a reference), not validated: what
// mdb_env_write_meta keeps of the page it overwrites (to restore it if the
// write fails).
func (e *Env) metaIDsIn(m *sys.DataMap, i int) (lastPgno, txnid uint64, ok bool) {
	var buf [16]byte
	if !m.ReadMeta(i*e.pageSize+e.layout.MetaOffset()+format.MetaLastPgno, buf[:]) {
		return 0, 0, false
	}
	a, _ := format.Get64(buf[:], 0)
	b, _ := format.Get64(buf[:], 8)
	return a, b, true
}

// pickMeta is mdb_env_pick_meta: the newer of the two meta pages, or
// while the environment has MDB_PREVSNAPSHOT the older one, through the
// current map.
func (e *Env) pickMeta() (format.Meta, error) {
	m, err := e.acquireMap()
	if err != nil {
		return format.Meta{}, err
	}
	defer m.Release()
	return e.pickMetaIn(m)
}

// pickMetaIn is pickMeta through m, on which the caller holds a reference.
func (e *Env) pickMetaIn(m *sys.DataMap) (format.Meta, error) {
	return e.metaByIn(m, e.hasPrevSnapshot())
}

// newestMetaIn is the newer of the two meta pages through m, whatever the
// environment's flags.
func (e *Env) newestMetaIn(m *sys.DataMap) (format.Meta, error) {
	return e.metaByIn(m, false)
}

// publishedMetaIn is the meta page, read through m, whose txnid belongs in
// the lock file's mti_txnid, which the repair of a writer lock whose owner
// died publishes (mdb_mutex_failed with mdb_env_pick_meta): the newer
// one, or while this handle holds the environment for itself with
// MDB_PREVSNAPSHOT the older one, which it published at the open. A
// read-only handle with the flag that shares the environment publishes
// the newer one, where C publishes the older one (rlmdb KNOWN_C_BUGS.md
// row 68). rlmdb's published_meta.
func (e *Env) publishedMetaIn(m *sys.DataMap) (format.Meta, error) {
	if e.prevShared {
		return e.newestMetaIn(m)
	}
	return e.pickMetaIn(m)
}

// metaByIn reads both meta pages through m and returns the newer one, or
// with previous the older one: mdb_env_pick_meta's
// metas[(metas[0].txnid < metas[1].txnid) ^ prev] (page 0 on a tie for
// the newer, page 1 for the older).
func (e *Env) metaByIn(m *sys.DataMap, previous bool) (format.Meta, error) {
	var metas [2]format.Meta
	var err error
	if metas[0], err = e.readMetaIn(m, 0); err != nil {
		return format.Meta{}, err
	}
	if metas[1], err = e.readMetaIn(m, 1); err != nil {
		return format.Meta{}, err
	}
	i := format.PickNewest(&metas)
	if previous {
		i ^= 1
	}
	return metas[i], nil
}

// hasPrevSnapshot reports whether the environment still has
// MDB_PREVSNAPSHOT: until its first commit of a write transaction that
// writes (or a rollback), read-only until it is closed.
func (e *Env) hasPrevSnapshot() bool { return e.flags.Load()&format.PrevSnapshot != 0 }

// endPrevSnapshot ends MDB_PREVSNAPSHOT after the first commit of a write
// transaction (txnid, its meta page written and published; a plain
// commit's or a prepared transaction's), the end of _mdb_txn_commit, or
// after a rollback (Rollback, txnid the snapshot before the one rolled
// back, which C does not end it for: rlmdb KNOWN_C_BUGS.md row 71): share
// the lock file's lock (mdb_env_share_locks), letting other processes in,
// and clear the flag. Without a lock file (NoLock), share the data file
// with the process's other handles instead (shareRegistration). Nothing
// without the flag. The caller holds the writer lock.
//
// C publishes the older meta page's txnid in mti_txnid here, as
// mdb_env_share_locks picks the meta page before the flag is cleared: the
// commit is then invisible to readers, and the next write transaction,
// which begins from mti_txnid, overwrites it (rlmdb KNOWN_C_BUGS.md row
// 67). This publishes the commit's txnid, as mdb_env_write_meta did a
// moment before. rlmdb's end_prev_snapshot.
func (e *Env) endPrevSnapshot(txnid uint64) error {
	if !e.hasPrevSnapshot() {
		return nil
	}
	if e.lockFile {
		if e.lock.IsExclusive() {
			// C fails the commit if this fails, and keeps the flag.
			if err := e.lock.Downgrade(txnid); err != nil {
				return err
			}
		}
	} else {
		shareRegistration(&e.regKey, e.mem)
	}
	for {
		old := e.flags.Load()
		if e.flags.CompareAndSwap(old, old&^format.PrevSnapshot) {
			return nil
		}
	}
}

// publishNewestAtClose: a handle that still has MDB_PREVSNAPSHOT and the
// lock file's exclusive lock (a read-only one, or a writer that did not
// commit) published the previous snapshot's txnid in mti_txnid at the
// open. A process that waited for the lock meanwhile gets a shared lock
// once it is released and attaches to the table as it is, so the newest
// meta page's txnid is published first, as the open of an exclusive
// opener would. C leaves the previous snapshot's there: the waiting
// process reads that snapshot, and its next commit overwrites the latest
// one (rlmdb KNOWN_C_BUGS.md row 70, 9ce7815). The map is gone by now:
// the meta pages are read with pread.
func (e *Env) publishNewestAtClose() {
	if !e.hasPrevSnapshot() || !e.lockFile || e.dataFile == nil || !e.lock.IsExclusive() {
		return
	}
	if newest, _, ok, err := readHeader(e.dataFile, e.layout, false); err == nil && ok {
		e.lock.SetTxnID(newest.TxnID)
	}
}

// acquireMap returns the current data map with a reference taken.
func (e *Env) acquireMap() (*sys.DataMap, error) {
	for {
		m := e.dmap.Load()
		if m == nil {
			return nil, syscall.EINVAL
		}
		if m.TryAcquire() {
			return m, nil
		}
	}
}

// renewShortMap returns the map to use in place of old, with a reference
// taken, if old is shorter than the map size (it then covers the file only
// as it was when it was made: a read-only environment on Windows, see
// sys.MapData): the environment's current map, made anew if the file has
// grown past it since (also when another transaction renewed old already,
// at an older size). ok is false if old is not short (always on Unix).
// The caller keeps old until it has switched; read transactions keep the
// map they use, as with SetMapSize. rlmdb Environment::renew_short_map.
func (e *Env) renewShortMap(old *sys.DataMap) (m *sys.DataMap, ok bool, err error) {
	size := e.mapSize.Load()
	if int64(old.Len()) >= size {
		return nil, false, nil
	}
	e.mapMu.Lock()
	defer e.mapMu.Unlock()
	cur, err := e.acquireMap()
	if err != nil {
		return nil, false, err
	}
	fileSize, err := sys.FileSize(e.dataFile)
	if err != nil {
		cur.Release()
		return nil, false, err
	}
	if int64(cur.Len()) >= size || fileSize <= int64(cur.Len()) {
		return cur, true, nil
	}
	m, err = e.newMap(size) // its reference becomes the environment's
	if err != nil {
		cur.Release()
		return nil, false, err
	}
	m.TryAcquire() // ours
	if !e.dmap.CompareAndSwap(cur, m) {
		// Closed meanwhile.
		m.Release()
		m.Release()
		cur.Release()
		return nil, false, syscall.EINVAL
	}
	cur.Release() // the environment's reference
	cur.Release() // ours
	return m, true, nil
}

func (e *Env) isReadOnly() bool { return e.flags.Load()&format.ReadOnly != 0 }

// writeMap reports whether the environment writes through a writable map
// (MDB_WRITEMAP, which a read-only open drops): a write transaction's dirty
// pages are pages of the map (dirtyPages.useMap), a commit writes no
// pages, the meta page is written through the map, and both are synced
// with msync (Env.syncPages, Env.writeMetaMapped); the data file is
// extended to the map size (extendForMap), never shortened. rlmdb
// Environment::write_map.
func (e *Env) writeMap() bool { return e.flags.Load()&format.WriteMap != 0 }

// --- public API --------------------------------------------------------------

// Stat is MDB_stat: statistics of a database.
type Stat struct {
	PageSize      uint32
	Depth         uint32
	BranchPages   uint64
	LeafPages     uint64
	OverflowPages uint64
	Entries       uint64
}

func statOf(pageSize int, db *format.DB) Stat {
	return Stat{
		PageSize:      uint32(pageSize),
		Depth:         uint32(db.Depth),
		BranchPages:   db.BranchPages,
		LeafPages:     db.LeafPages,
		OverflowPages: db.OverflowPages,
		Entries:       db.Entries,
	}
}

// Info is MDB_envinfo.
type Info struct {
	// MapAddr is mm_address of the newest meta page (non-zero only for C
	// environments created with MDB_FIXEDMAP); this implementation never
	// maps at a fixed address.
	MapAddr    uint64
	MapSize    int64
	LastPgno   uint64
	LastTxnID  uint64
	MaxReaders uint32
	NumReaders uint32
}

// Stat is mdb_env_stat: the main DB of the newest snapshot (the previous
// one while the environment has MDB_PREVSNAPSHOT, as in C). It waits for
// a running incremental load of this process (loadGate), as rlmdb.
func (e *Env) Stat() (Stat, error) {
	if g := e.gate; g != nil { // nil before Open
		g.mu.RLock()
		defer g.mu.RUnlock()
	}
	m, err := e.pickMeta()
	if err != nil {
		return Stat{}, err
	}
	return statOf(e.pageSize, &m.DBs[format.MainDBI]), nil
}

// Info is mdb_env_info. The last page and txnid are those of the newest
// snapshot, or as in C of the previous one while the environment has
// MDB_PREVSNAPSHOT. It waits for a running incremental load of this
// process (loadGate), as rlmdb.
func (e *Env) Info() (Info, error) {
	if g := e.gate; g != nil { // nil before Open
		g.mu.RLock()
		defer g.mu.RUnlock()
	}
	pin, err := e.pin()
	if err != nil {
		return Info{}, err
	}
	defer pin.Release()
	m, err := e.pickMetaIn(pin)
	if err != nil {
		return Info{}, err
	}
	in := Info{
		MapAddr:    m.Address,
		MapSize:    e.mapSize.Load(),
		LastPgno:   m.LastPgno,
		LastTxnID:  m.TxnID,
		MaxReaders: e.maxReaders,
	}
	// C: me_numreaders is 0 without a lock file (me_txns == NULL).
	if e.lockFile {
		in.NumReaders = e.lock.NumReaders()
	}
	return in, nil
}

// Sync is mdb_env_sync: flush the data file (fdatasync, F_FULLFSYNC on
// macOS; with MDB_WRITEMAP msync of the map up to the newest snapshot's
// last page, asynchronous with MDB_MAPASYNC unless force, as C 1.0 does);
// skipped with MDB_NOSYNC unless force. EACCES when read-only.
func (e *Env) Sync(force bool) error {
	if e.isReadOnly() {
		return syscall.EACCES
	}
	if !e.writeMap() {
		return e.syncPages(nil, force, 0)
	}
	m, err := e.acquireMap()
	if err != nil {
		return err
	}
	defer m.Release()
	meta, err := e.metaByIn(m, false)
	if err != nil {
		return err
	}
	return e.syncPages(m, force, meta.LastPgno+1)
}

// syncPages is mdb_env_sync0: Sync where the data file holds pages pages
// that may need it, through map m (on which the caller holds a reference;
// only used with MDB_WRITEMAP, whose map is synced that far: a commit
// passes its next_pgno). rlmdb Environment::sync_pages.
func (e *Env) syncPages(m *sys.DataMap, force bool, pages uint64) error {
	flags := e.flags.Load()
	if flags&format.ReadOnly != 0 {
		return syscall.EACCES
	}
	if !force && flags&format.NoSync != 0 {
		return nil
	}
	if flags&format.WriteMap == 0 {
		return sys.Fdatasync(e.dataFile)
	}
	async := flags&format.MapAsync != 0 && !force
	n := m.Len()
	if pages < uint64(n/e.pageSize) {
		n = int(pages) * e.pageSize
	}
	if err := m.Sync(0, n, async); err != nil {
		return err
	}
	// C does the same: msync does not flush the drive's cache on macOS,
	// nor the file's metadata on Windows.
	if !async && (sys.DSyncNeedsFdatasync || runtime.GOOS == "windows") {
		return sys.Fdatasync(e.dataFile)
	}
	return nil
}

// Flags is mdb_env_get_flags. MDB_PREVSNAPSHOT is among them until the
// first commit of a write transaction that writes (or a rollback).
func (e *Env) Flags() uint32 { return e.flags.Load() & (format.Changeable | format.Changeless) }

// SetFlags is mdb_env_set_flags: only MDB_NOSYNC, MDB_NOMETASYNC,
// MDB_MAPASYNC and MDB_NOMEMINIT can change (EINVAL otherwise).
func (e *Env) SetFlags(flags uint32, on bool) error {
	if flags&^format.Changeable != 0 {
		return syscall.EINVAL
	}
	for {
		old := e.flags.Load()
		nf := old &^ flags
		if on {
			nf = old | flags
		}
		if e.flags.CompareAndSwap(old, nf) {
			return nil
		}
	}
}

// Path is mdb_env_get_path.
func (e *Env) Path() string { return e.path }

// MaxReaders is mdb_env_get_maxreaders.
func (e *Env) MaxReaders() uint32 { return e.maxReaders }

// MaxKeySize is mdb_env_get_maxkeysize: 511 for LMDB 0.9; for 1.0 it
// follows from the page size.
func (e *Env) MaxKeySize() int { return e.maxKey }

// Format is the environment's data-file format.
func (e *Env) Format() format.Format { return e.layout.Format }

// PageSize is the page size of the data file.
func (e *Env) PageSize() int { return e.pageSize }

// MapSize is the size of the memory map (me_mapsize).
func (e *Env) MapSize() int64 { return e.mapSize.Load() }

// HasLockFile reports whether the environment uses a lock file (false with
// MDB_NOLOCK or on a read-only file system). Without one, C's
// mdb_reader_list prints "(no reader locks)\n".
func (e *Env) HasLockFile() bool { return e.lockFile }

// DataFile is the data file (mdb_env_get_fd).
func (e *Env) DataFile() *os.File { return e.dataFile }

// SetDirtyLimit lowers the dirty-list capacity for later write
// transactions so tests can make small transactions spill (not C API).
func (e *Env) SetDirtyLimit(pages int) { e.dirtyLimit.Store(int64(max(pages, 16))) }

// FailNextMetaSync makes the sync after the next meta page write of this
// handle (by a commit or an incremental load) fail with errno, after the
// page has reached the file: what a
// failing disk does to the F_FULLFSYNC after the write on macOS, or to the
// O_DSYNC write itself elsewhere. For tests (not C API; rlmdb's
// Environment::fail_next_meta_sync).
func (e *Env) FailNextMetaSync(errno syscall.Errno) { e.metaSyncFault.Store(int32(errno)) }

// AfterNextMetaWrite makes hook run on the committing goroutine once the
// next meta page write of this handle has reached the file (and, on macOS,
// its sync is done), before the commit is published or fails as
// FailNextMetaSync asks: a commit stopped in flight, holding the writer
// lock, for tests of what other processes see meanwhile (not C API; rlmdb's
// Environment::after_next_meta_write).
func (e *Env) AfterNextMetaWrite(hook func()) { e.metaWriteHook.Store(&hook) }

// injectedMetaSyncError runs the hook of AfterNextMetaWrite, then returns
// the failure FailNextMetaSync asked for before this write; each once. A
// failure the hook asks for applies to the next meta page write (a commit
// that split the pages it freed writes two, Txn.writeMeta).
func (e *Env) injectedMetaSyncError() error {
	fault := e.metaSyncFault.Swap(0)
	if hook := e.metaWriteHook.Swap(nil); hook != nil {
		(*hook)()
	}
	if fault != 0 {
		return syscall.Errno(fault)
	}
	return nil
}

// SetMapSize is mdb_env_set_mapsize on an open environment: map the data
// file with size bytes (0: the size in the newest meta page, with
// MDB_PREVSNAPSHOT the previous one's, as in C), raised to
// cover all pages in use. The next commit persists it. Read transactions
// may be live: they keep the map they began with. EINVAL while this
// process has a write transaction, as in C. Also the way to adopt a larger
// size after another process grew the database (MDB_MAP_RESIZED).
func (e *Env) SetMapSize(size int64) error {
	if !e.writerMu.TryLock() {
		return syscall.EINVAL
	}
	defer e.writerMu.Unlock()
	// The writer lock keeps other SetMapSize calls out; only Close can
	// replace the map meanwhile (with nil).
	cur, err := e.pin()
	if err != nil {
		return err
	}
	defer cur.Release()
	meta, err := e.pickMetaIn(cur)
	if err != nil {
		return err
	}
	if size == 0 {
		size = int64(meta.MapSize)
	}
	// Silently round up to minimum if the size is too small.
	size = max(size, int64(meta.LastPgno+1)*int64(e.pageSize))
	err = e.extendForMap(size, func() error { return e.lockWriter(cur) })
	if err != nil {
		return err
	}
	e.mapMu.Lock()
	defer e.mapMu.Unlock()
	m, err := e.newMap(size)
	if err != nil {
		return err
	}
	if !e.dmap.CompareAndSwap(cur, m) {
		// Closed meanwhile.
		m.Release()
		return syscall.EINVAL
	}
	cur.Release() // the environment's reference
	e.mapSize.Store(size)
	return nil
}

// ReaderList is mdb_reader_list's entries (nil without a lock file, where
// C prints "(no reader locks)"; the in-memory table of NoLock is not
// listed, as C has none).
func (e *Env) ReaderList() []format.ReaderInfo {
	if !e.lockFile {
		return nil
	}
	m, err := e.pin()
	if err != nil {
		return nil
	}
	defer m.Release()
	return e.lock.ReaderList()
}

// ReaderCheck is mdb_reader_check: clear slots of dead processes (0
// without a lock file, as C).
func (e *Env) ReaderCheck() (int, error) {
	if !e.lockFile {
		return 0, nil
	}
	m, err := e.pin()
	if err != nil {
		return 0, err
	}
	defer m.Release()
	return e.lock.ReaderCheck()
}

// CloseDBI is mdb_dbi_close: later use of the handle in any transaction
// fails with MDB_BAD_DBI.
func (e *Env) CloseDBI(dbi DBI) { e.dbis.close(dbi) }

// SetCompare is mdb_set_compare at the environment level: order the keys
// of dbi with cmp (nil: the default) in transactions that start using the
// handle afterwards.
func (e *Env) SetCompare(dbi DBI, cmp format.CmpFunc) error {
	return e.dbis.setComparator(dbi, cmp, false)
}

// SetDupsort is mdb_set_dupsort at the environment level.
func (e *Env) SetDupsort(dbi DBI, cmp format.CmpFunc) error {
	return e.dbis.setComparator(dbi, cmp, true)
}

// FreePages is the number of pages on the free list of the newest
// snapshot (the "Free pages" line of mdb_stat -f). MDB_CORRUPTED if the
// free DB's keys do not ascend (rlmdb KNOWN_C_BUGS.md row 50).
func (e *Env) FreePages() (uint64, error) {
	txn, err := e.BeginTxn(nil, format.ReadOnly)
	if err != nil {
		return 0, err
	}
	defer txn.Abort()
	c, err := txn.OpenCursor(FreeDBI)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	var pages, prev uint64
	hasPrev := false
	for {
		k, v, err := c.Get(nil, nil, format.Next)
		if errors.Is(err, format.NotFound) {
			return pages, nil
		}
		if err != nil {
			return 0, err
		}
		if prev, err = nextTxnidKey(prev, hasPrev, k); err != nil {
			return 0, err
		}
		hasPrev = true
		n, ok := format.EncodedLen(v)
		if !ok || pages+n < pages {
			return 0, format.Corrupted
		}
		pages += n
	}
}

// --- formats -----------------------------------------------------------------

// SniffFormat is the data-file format of the environment at path (a
// directory, or with MDB_NOSUBDIR the data file), from the magic and
// version of its first meta page, without opening the environment. ok is
// false if there is no data file yet or it is empty; VersionMismatch for
// the version 2 files of lmdb-js prerelease builds; Invalid otherwise.
func SniffFormat(path string, flags uint32) (f format.Format, ok bool, err error) {
	dataPath, _ := fileNames(path, flags&format.NoSubdir != 0)
	return sniffDataFile(dataPath)
}

func sniffDataFile(dataPath string) (format.Format, bool, error) {
	f, err := os.Open(dataPath)
	if err != nil && sys.IsMissing(err, dataPath) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, sys.Errno(err)
	}
	// The name may lead to the lock file of an environment open in this
	// process, whose record locks closing it would drop.
	defer Dispose(f)
	var head [format.SniffLen]byte
	n, err := sys.ReadAt(f, head[:], 0)
	if err != nil {
		return 0, false, err
	}
	return format.SniffFormat(head[:n])
}

// chooseFormat is the format to open with: the existing file's, which must
// be the requested one if any (MDB_VERSION_MISMATCH: no conversion in
// place), else the requested one, else the default of new environments
// with the variables vars (newEnvFormat).
func chooseFormat(found format.Format, hasFound bool, requested format.Format, vars variables) (format.Format, error) {
	switch {
	case hasFound && requested != 0 && found != requested:
		return 0, format.VersionMismatch
	case hasFound:
		return found, nil
	case requested != 0:
		if requested.Layout() == nil {
			return 0, syscall.EINVAL
		}
		return requested, nil
	}
	return newEnvFormat(vars), nil
}

// validSetPageSize is the check of 1.0's mdb_env_set_pagesize.
func validSetPageSize(size int, l *format.Layout) bool {
	return size&(size-1) == 0 && size >= l.MinPageSize && size <= l.MaxPageSize
}

// checkV10Features refuses an existing 1.0 environment that uses what is
// not implemented, with 1.0's codes (mdb_env_open2): encryption
// (MDB_ENCRYPT in meta 0's mm_flags) and page checksums (a non-zero
// checksum size in the last two bytes of page 0).
func checkV10Features(f *os.File, pageSize int, meta0Flags uint16) error {
	if uint32(meta0Flags)&format.Encrypt != 0 {
		return format.EnvEncryption
	}
	var sum [2]byte
	n, err := sys.ReadAt(f, sum[:], int64(pageSize-2))
	if err != nil {
		return err
	}
	if n != 2 {
		return format.Invalid
	}
	if v, _ := format.Get16(sum[:], 0); v != 0 {
		return format.BadChecksum
	}
	return nil
}

// readHeader is mdb_env_read_header: read both meta pages with pread and
// return the newer valid one, or with previous (MDB_PREVSNAPSHOT) the
// older one (page 0 on a tie either way, as C's prev argument), and page
// 0's; ok is false for an empty file (a new environment).
func readHeader(f *os.File, l *format.Layout, previous bool) (best, first format.Meta, ok bool, err error) {
	size := l.MetaOffset() + format.MetaSize
	buf := make([]byte, size)
	var off int64
	for i := 0; i < format.NumMetas; i++ {
		n, err := sys.ReadAt(f, buf, off)
		if err != nil {
			return best, first, false, err
		}
		if n != size {
			if n == 0 && off == 0 {
				return best, first, false, nil
			}
			return best, first, false, format.Invalid
		}
		m, err := format.ReadMetaPage(buf, l)
		if err != nil {
			return best, first, false, err
		}
		switch {
		case i == 0:
			first = m
			best = m
		case !previous && m.TxnID > best.TxnID, previous && m.TxnID < best.TxnID:
			best = m
		}
		// As C: the second meta page is at the first one's page size.
		off += int64(best.PageSize())
	}
	return best, first, true, nil
}
