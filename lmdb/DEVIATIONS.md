# Package lmdb: where it differs from lmdb-go v1

Package `lmdb` has the API of lmdb-go v1 (`github.com/bmatsuo/lmdb-go`,
continued as `github.com/PowerDNS/lmdb-go` v1.9.4) and, for the LMDB 1.0
data format, that of lmdb-go v2. Underneath is not the C library but
`internal/engine`, a port to Go of rlmdb (the Rust rewrite of LMDB),
which follows LMDB (Howard Chu, Symas Corporation) function by function
and writes the same bytes as C LMDB 0.9 and 1.0. Behaviour is that of
lmdb-go v1 on C LMDB except as listed here. What the engine does
differently from C is in `internal/engine/PORTING.md` and in rlmdb's
`KNOWN_C_BUGS.md` and `rlmdb-capi/DETAILS.md` ("Differences from C LMDB
0.9.37"), whose decisions the port keeps.

## lmdb-go v1 bugs not kept

| Call | lmdb-go v1 on C | This package |
|---|---|---|
| `Txn.Del(dbi, key, nil)` on a `DupSort` database | Passed an empty value instead of `NULL`, so C looked for that value: `MDB_NOTFOUND`, or `MDB_BAD_VALSIZE` for a key whose values are in a sub-page or sub-DB. Nothing was deleted. | `nil` is C's `NULL`: all values of the key are deleted (`mdb_del` with `NULL` data). A non-nil empty slice is still an empty value. |
| `Cursor.Get(nil, nil, GetMultiple)` on a key with a single value | C succeeds without touching `data`; v1 cleared its value buffer after every call and returned an empty slice. | The value itself, a page of one item, so that `WrapMulti(page, stride)` works for every key. (C's caller still holds the value from the preceding `MDB_SET`; that is what this returns.) |
| `Cursor.Get` with `Txn.RawRead` after `FirstDup` or `LastDup` | C leaves the key unset; v1 made a slice of its NULL pointer and panicked. | Returns the current key and the value. |
| `Cursor.PutMulti` with an empty page, or a stride below 1 | Stored one zero byte (stride 1), panicked otherwise (division by zero for stride 0). | `EINVAL`. A page that is not a multiple of the stride still panics, as documented. |

## API additions

* LMDB 1.0's data format, with lmdb-go v2's API: `Format`, `FormatUnknown`,
  `V09`, `V10`, `SetDefaultFormat`, `Env.SetFormat`, `Env.Format`,
  `Env.EngineVersion`, `EnvVersion`, `SniffFormat`, `ErrFormatConflict`,
  `ErrFormatUnsupported`, `ErrInvalidFormat`, `ErrVersionUndetermined`,
  `DefaultFormatEnvVar` (experimental as in v2: a stray value creates 1.0
  files that 0.9 programs cannot open; it is rlmdb's
  `RLMDB_DEFAULT_FORMAT` with rlmdb's values `0.9` and `1.0`, not v2's
  `LMDBGO_DEFAULT_FORMAT`, and is read under the rules of rlmdb's
  variables, see the next item), `PrevSnapshot`, and LMDB 1.0's error
  codes (`Problem` ... `AddrBusy`).
* Opt-in features and rlmdb's environment variables, with the API of
  rlmdb's C library (`rlmdb.h`) in lmdb-go's style: `Features`,
  `FeatureDefault`, `FeatureInfo`, `FeatureState` (`FeatureOff`,
  `FeatureOn`, `FeatureFixed`), `Env.EnableFeature`,
  `Env.DisableFeature`, `Env.FeatureEnabled`, `Env.SetReadEnvironment`,
  `FeaturesEnvVar` (`RLMDB_FEATURES`), `IgnoreEnvVar`
  (`RLMDB_IGNORE_ENV`), and rlmdb's error codes `UnknownFeature` and
  `FeatureIsFixed`. A feature changes what this implementation does, never
  what C can read; it is a setting of one `Env`, not stored in the files.
  As in rlmdb's C library, `Open` reads the variables unless the program
  calls `Env.SetReadEnvironment(false)` or `RLMDB_IGNORE_ENV` is set, and a
  setuid or setgid process reads none; a feature name `Open` does not know
  in `RLMDB_FEATURES` fails it with `UnknownFeature` before any file is
  touched. `VersionString` lists the features of the build. The one
  feature is rlmdb's `split-freelist` (off by default): a transaction that
  frees more pages than one page of free-list record holds (about 500 at
  4 KiB pages) saves them in several records of one page each instead of
  one record that needs a contiguous run of pages, so that a big delete
  does not grow the file or fail with `MapFull`. Such a commit takes a
  higher ID than the transaction had (`Txn.ID` after `Prepare` reports
  it), writes both meta pages, synchronously also with `NoMetaSync`, and
  cannot be rolled back (`Rollback` returns `CantRollback`); the files
  stay C's format (rlmdb's `docs/split-freelist.md`).
* `Env.SetPageSize(int) error`: the page size of a new LMDB 1.0
  environment (C 1.0's `mdb_env_set_pagesize`, rlmdb's
  `rlmdb_env_set_pagesize`); `EINVAL` at `Open` for an LMDB 0.9 one.
* `SharedLockingAvailable() bool` and `ErrNoSharedLocking`: see "Builds
  without cgo".
* `ErrTxnWrongThread`: see "Write transactions and threads".
* `OpError.Unwrap`: `errors.Is` and `errors.As` see the errno of an
  `*OpError`, so `errors.Is(err, NotFound)` holds. In v1 it was false;
  `IsNotFound`, `IsErrno` and the other helpers work as before.
* Two-phase commit, LMDB 1.0's `mdb_txn_prepare` and `mdb_env_rollback`
  (rlmdb's `RwTxn::prepare` and `Environment::rollback`), for both
  formats: `Txn.Prepare() error` and `Env.Rollback(id uintptr) error`.
  lmdb-go v1 and v2 have neither (v2 only the error codes `TxnPending`
  and `CantRollback`). `Prepare` does not end the transaction, so it works
  in `Update`, `UpdateLocked` and `RunTxn`: the operation's return value
  then decides between the commit and the abort. `Rollback` takes the
  `uintptr` of `Txn.ID`. Where this differs from C 1.0 (rlmdb's
  `KNOWN_C_BUGS.md` rows 61 to 64, `rlmdb-capi/DETAILS.md`):
  * a transaction with nothing to write ends at `Prepare` as an empty
    commit; `Commit` then returns nil (C's frees memory twice, row 61),
    and `ID` returns 0, which no write transaction commits under, so it
    says that nothing will be committed (C 1.0's `mdb_txn_id` and rlmdb
    report the ID the transaction began with, which the next writer
    commits under; `Rollback(0)` is always refused);
  * a nested or read transaction cannot be prepared: `EINVAL`, and
    nothing changes (C commits it into its parent, or ends it);
  * `Rollback` returns `CantRollback`, writing nothing, while a read
    transaction uses the snapshot (row 63), and for a second rollback in a
    row also after an odd txnid (row 62, where C destroys the
    environment); a failed meta page write puts the old page back whole
    (row 64); a read-only environment gets `EACCES` (C goes `MDB_PANIC`);
  * cursors of a prepared transaction are detached, not freed: their
    operations fail with `EINVAL` (rlmdb's C API), `Close` works.
* Incremental backups, LMDB 1.0's `mdb_env_incr_dump`, `mdb_env_incr_dumpfd`
  and `mdb_env_incr_loadfd` (rlmdb's `Environment::incr_dump`,
  `incr_dump_to_path` and `incr_load`), for LMDB 1.0 environments, in the
  style of `Copy` and `CopyFD`: `Env.IncrDump(path string, txnid uintptr)
  error`, `Env.IncrDumpFD(fd uintptr, txnid uintptr) error` and
  `Env.IncrLoadFD(fd uintptr) error`, the txnid a `uintptr` as in
  `Env.Rollback`. lmdb-go v1 and v2 have none of them. As in rlmdb's C API
  (`rlmdb-capi/DETAILS.md`), an LMDB 0.9 environment gets `ENOTSUP`
  (its pages record no txnid; no dump file is created), and a descriptor
  that cannot be used gets the error of the first write or read (`EBADF`,
  on Windows `ERROR_INVALID_HANDLE`): a dump with nothing to write
  succeeds, as in C. Where this differs from C 1.0 (rlmdb's
  `KNOWN_C_BUGS.md` rows 65, 66 and 72 to 74):
  * the dump takes a page for a record only if its header names its own
    position, with a txnid above the given one and at most the snapshot's
    (overflow runs only if they end within the snapshot and the file), and
    looks at every page position: C's walks from header to header through
    free pages, so after a freed overflow run was partly reused it dumps
    the old value's bytes as pages, steps over live pages or fails
    (`EFAULT`, an endless loop; row 72). Elsewhere the dumps are C's bytes,
    and C 1.0 loads this one's;
  * the load writes each dump's meta pages after its data pages, each
    step synced whatever `NoSync` says (C: the meta pages first, no sync;
    row 65), so an interrupted load leaves the base's snapshot current;
  * the load holds the writer lock, fails with `EBUSY` while a read
    transaction pins a snapshot (of any process in the lock file; of any
    `Env` of the file without one) or this `Env` has a write transaction,
    holds this process's new transactions, `Env.Info` and `Env.Stat` back
    until it is done, and
    publishes the loaded snapshot in the lock file (C takes no lock and
    leaves `mti_txnid` stale; row 65);
  * the load reports malformed input: `EIO` for an input that ends inside
    a page, the read error, `Corrupted` for an empty overflow run, a run
    that starts at a meta page and a page past the map size of the
    environment, its file and the dump (C stops quietly at a short header,
    loops for ever inside a page, overruns its buffer, writes pages
    anywhere; row 66);
  * a short write of a meta page to the dump is continued (C takes it for
    whole; row 73), and `IncrDump` does not set `NoSubdir` in the
    environment's flags (C does, for good; row 74).

## Behaviour that differs

* **Version.** `Version()` reports 0, 9, 90 and `VersionString()`
  `LMDB 0.9.90: (lmdb-go, Go port of rlmdb; features: ...)`, with the
  opt-in features of the build as rlmdb's version line lists them: the
  0.9 series whose API
  and default format this is, with a patch level above every C release so
  that programs can tell the two apart (rlmdb's C library reports 0.9.85
  for the same reason; 90 reads as "go"). v1 reported its bundled C
  library (0.9.35). `Env.EngineVersion` reports the C release whose format
  an environment matches: 0.9.37 or 1.0.3 (lmdb-go v2: the bundled
  engine's `mdb_version`).
* **Formats.** Both formats are read and written by one engine; v2 has two
  C engines. As in v2, an existing file is opened in its format,
  `SetFormat` asking for the other one is `ErrFormatConflict`, and a file
  of lmdb-js's prerelease format (data version 2) is `ErrFormatUnsupported`.
  A valid magic with another unknown data version is `MDB_VERSION_MISMATCH`
  from `SniffFormat` and `Open` (as C's `mdb_env_read_header` and v2;
  rlmdb's engine says `MDB_INVALID`). `PrevSnapshot` works for both
  formats (v2's 0.9 engine refuses it with `EINVAL`), as in rlmdb.
* **`PrevSnapshot`** follows C 1.0 and v2's 1.0 engine (the previous
  snapshot until the first commit that writes; a writer must be alone,
  `EnvBusy` otherwise, and keeps other processes out until then), without
  C 1.0's bugs (rlmdb rows 67 to 71): the first commit publishes its own
  ID, where C publishes the previous snapshot's, so that its commit is
  invisible and the next one overwrites it; a `Readonly` environment that
  shares the environment with other processes leaves the lock file alone
  (its read transactions take the previous snapshot holding the writer
  lock for a moment), where C publishes the previous snapshot's ID for
  every process, whose next commit then overwrites the latest one; a
  plain copy (`Env.Copy`) is a copy of the previous snapshot, where C's
  names the latest commit but stops at the previous snapshot's end; a
  handle that is closed holding the exclusive lock publishes the latest
  snapshot for the processes that waited, where C leaves them the
  previous one; and `Rollback` of the newest commit (the ID `Info`
  reports plus one) ends the flag, as the first commit does, where C
  keeps it and then reads the page the rollback wrote, which holds no
  snapshot. With `NoLock` the environment has the data file to itself in
  the process until its first commit (other opens of it: `EBUSY`). The
  prepared transaction's `Commit` ends the flag, not its `Prepare`, as in
  C. An incremental load (`IncrLoadFD`) that writes meta pages ends it
  too, as a commit does (C 1.0's load leaves it, and the handle on the
  snapshot before the loaded one), and an incremental dump (`IncrDump`,
  `IncrDumpFD`) of a handle with the flag is one of the previous
  snapshot, as its plain copy is (C 1.0's holds the latest commit's meta
  page and pages, cut off at the previous snapshot's end; rlmdb row 72).
* **Builds without cgo.** lmdb-go v1 did not build without cgo. Here only
  the writer and reader-table locks shared with other processes are libc
  objects (`internal/lockfile`). On Linux, Android, the BSDs, illumos and
  Solaris they are reached through cgo: built without cgo (`CGO_ENABLED=0`, Go's default when
  cross-compiling or without a C compiler), `Env.Open` without `NoLock`
  returns `ErrNoSharedLocking` before touching the file system; `NoLock`
  environments work, and so do the commands in `cmd/` only in a cgo build.
  On macOS (and iOS) a build without cgo calls the semaphores in
  libSystem directly and works fully. Windows builds need no cgo at all
  (see Windows). `SharedLockingAvailable` says which kind of build is
  running.
* **`NoLock`.** Only the cross-process locking is removed: within the
  process, write transactions are serialised and readers are tracked in an
  in-memory table, so pages a live reader can see are never reused. C
  leaves both to the caller. Any number of `NoLock` handles (`Env`s) may
  open one data file in a process, as in C; they share that table and the
  writer lock (rlmdb's rule), so a writer of any handle keeps the pages of
  readers of every handle, and the writers of all handles exclude each
  other. The shared state lives while one of the handles is open. So a
  goroutine with a write transaction of one handle must not begin one in
  another handle of the file, nor start a plain `Copy` of it: it would
  wait for itself, as with two write transactions of one handle (C does
  not serialise the handles' writers at all). As in C, a `NoLock` handle
  neither reads nor changes an existing lock file, and nothing coordinates
  it with other processes.
* **One open per data file with a lock file.** A second `Open` of a data
  file that a handle with a lock file has open fails with `EBUSY` (rlmdb;
  C allows it, unsafely: closing one handle drops the other's record
  locks), with or without `NoLock`, and so does an `Open` with a lock file
  next to `NoLock` handles of the file (their readers would be invisible
  to each other's writers), before it touches the lock file. This holds
  for every name of the data file: the directory, the file itself with
  `NoSubdir`, symlinks and hard links (the data file's device and inode;
  rlmdb claims the path given and then the device and inode, which comes
  to the same). The lock file is claimed the same way before it is locked,
  so an `Open` that reaches the lock file of a handle of this process
  under another name, or a data file that is such a lock file, fails with
  `EBUSY` as well (C sets the table up again under the open handle's
  readers); a descriptor of such a file that the failed `Open` or
  `SniffFormat` opened stays open until that handle is gone, since closing
  it would drop the handle's record locks. Across processes C's file names
  apply: the lock file of a directory is `lock.mdb` in it, that of a
  `NoSubdir` file its name plus `-lock`, so processes that open one data
  file in different modes use two lock files and neither exclude each
  other's writers nor see each other's readers, in C as here. Open an
  environment in the same mode everywhere.
* **Read-only handles before the first commit.** A read transaction of a
  `Readonly` handle reads the snapshot `mti_txnid` names, also while it is
  0, as read transactions of writable handles do. C's and v1's read-only
  handles read the newest meta page while it is 0, which can be a first
  commit in flight, one that failed, or one whose writer died before it
  was published (rlmdb `KNOWN_C_BUGS.md` row 45). Such a reader sees an empty
  environment there, txnid 0.
* **0.9 pages below 2 KiB.** A 0.9 data file of pages below 2 KiB is
  refused with `MDB_INVALID`, read-write and read-only (rlmdb row 48). C and
  v1 open it (no 0.9 writer makes one; 511-byte keys do not fit its
  nodes, a `DupFixed` page cannot hold two 511-byte items, and C writes
  past its pages). LMDB 1.0 files keep their
  range from 256 bytes.
* **Damaged files, more of them refused.** A transaction on a snapshot
  whose last page is below the meta pages, or the largest page number,
  fails to begin with `MDB_CORRUPTED` (rlmdb row 49; a C writer overwrites a
  meta page there). Over branch pages that share children (rlmdb row 50): a
  cursor walk fails with `MDB_CORRUPTED` once it has stepped onto more
  leaves in one direction than the snapshot has pages plus the pages its
  write transaction allocated; walks of the free DB (page allocation,
  `FreePages`, the compacting copy's count) fail at a key not larger than
  the one before; `Txn.Drop` fails once its walk has visited, or its free
  list holds, more pages than the snapshot has; and a commit whose free
  list names a page twice fails. C and v1 walk such a tree for hours and
  commit such a free list. A delete, overwrite or drop of a value on
  overflow pages fails with `MDB_CORRUPTED` when the run's length reaches
  past the end of the data file (rlmdb row 78; C puts that many pages on
  the free list), and a write transaction refuses a page whose header
  names another page number (rlmdb row 79; C frees the page the header
  names). Sound files see no difference.
* **`Open` while the last user closes.** Where the last user of an
  environment removes its semaphores (macOS; OpenBSD, NetBSD and DragonFly),
  an `Open` that finds them gone starts again with the exclusive probe, up
  to 100 times, then fails with `ENOENT`. C and v1 fail with `ENOENT` at
  once (rlmdb row 47). On Windows the kernel destroys the named mutexes
  with the last user's handles, which it closes before it releases the
  lock file: an `Open` that finds them gone starts again the same way,
  where C fails with `ERROR_FILE_NOT_FOUND`.
* **A lock file that is not one.** The first opener of an environment
  sets up the lock file (`lock.mdb`, or the `-lock` file with
  `NoSubdir`) only if it is empty, starts with the lock file's magic (of
  either format) or is all zeros as far as the header goes; any other
  file, for example one that `lock.mdb` is a symlink to by mistake, makes
  `Open` fail with `MDB_INVALID`, read-write and read-only, and is left as
  it is. C and v1 truncate it to the size of the reader table and write a
  lock header over its start (rlmdb row 80). A symlink to a lock file
  works as before.
* **At most 1,048,576 named databases and reader slots.**
  `SetMaxDBs` and `SetMaxReaders` beyond 1,048,576 (`1 << 20`) are
  `EINVAL`. C and v1 take any count (v1 one that fits C's `unsigned
  int`): C breaks above about 35 million databases, and every transaction
  has a slot per database (rlmdb row 54); a lock file holds 64 bytes per
  reader slot, 64 MiB at the limit and 256 GiB at four billion (rlmdb
  row 60). An existing lock file with a larger table is still attached to
  with the count its size gives, as in C.
* **Ignored flags.** `FixedMap` and `NoMemInit` are accepted and ignored
  (`Flags` reports them), as in rlmdb: the map is never at a fixed
  address, and new pages are always zero-filled.
* **`WriteMap`** writes through a writable map, as v1 on C does (rlmdb
  `6ef6656`): a write transaction's dirty pages are pages of the map, a
  commit writes the meta page through it and syncs both with `msync`
  (`MapAsync`: asynchronously, as in C; `Sync(false)` too), and the data
  file is extended to the map size (on Windows a 1.0 file, whose map is a
  reserved view, grows with the pages written, as in C 1.0 and as
  without the flag); the pages are C's with the flag, page
  for page (a 0.9 environment spills the pages dirtied last, a 1.0 one
  never spills). What differs from v1 on C (rlmdb's decisions): the data file
  is never shortened when the map is smaller than it (C's `ftruncate`
  shortens it, rlmdb `KNOWN_C_BUGS.md` row 57); a failed sync of the meta
  page puts the previous meta page back in the map and makes the
  environment unusable (`Panic`), where C leaves the new page (row 41);
  pages taken for the first time are zero-filled where C leaves what the
  map held (bytes nothing reads); the `msync` of a meta page starts on an
  OS page, so 1.0 environments of pages smaller than the OS's commit with
  the flag, where C 1.0 fails every synced commit (row 85); on Windows a
  synchronous commit also flushes the file after the meta page, which C
  0.9 does not (row 86); a write transaction never has two views of one
  page: should a damaged free list hand it a page, or overflow run, that
  overlaps one it already has, it fails with `Corrupted` where C would
  write both through the same memory. C 1.0's upstream build aborts on an
  assertion at some commits with the flag (row 84); the port and C 1.0's
  release builds commit them. What the flag changes through the API is C's
  (rlmdb `a3e2d28`): nested transactions are refused (`BeginTxn` with a
  parent and `Txn.Sub` return `BadTxn`, C 0.9's code, and the parent
  stays usable), `SetFlags` and `UnsetFlags` cannot change it (`EINVAL`),
  a `Readonly` open drops it (`Flags` does not report it). `lmdb.h`
  forbids mixing processes with and without the flag on one environment;
  where a file's maps and its descriptors share one page cache (Linux,
  macOS, the BSDs but OpenBSD, Windows) that works all the same, on
  OpenBSD it does not, for C processes and for this port alike.
* **Settings before `Open`** (as lmdb-go v2): `NewEnv` does not create the
  environment; `SetMapSize`, `SetMaxReaders`, `SetMaxDBs`, `SetFlags`,
  `SetFormat` and `SetPageSize` are kept for `Open`, and `Flags` before
  `Open` reports the flags given to `SetFlags`. `SetMaxReaders(0)` is
  `EINVAL` (C's check); `SetMaxReaders` and `SetMaxDBs` after `Open` are
  `EINVAL`, as in C. A failed `Open` may be retried. Methods that need an
  open environment return an error (not open, or already closed) where v1
  passed a NULL handle to C and crashed or returned C's error.
* **`Open` mode 0.** New files get mode 0644 (C would create them with
  mode 0).
* **Handles used after they ended.** A `Txn` used after `Commit` or
  `Abort`, and a `Cursor` used after `Close` or after its transaction
  ended, return `EINVAL` (as rlmdb's C API; v1 passed freed or NULL
  pointers to C: `Cursor.Get` after `Close` panicked, most cursor
  operations after the end of the transaction crashed, and a write cursor
  of a committed transaction could write into the next one). `Commit` and
  `Sub` of an ended `Txn` are `EINVAL` (v1's `Sub` began a new top-level
  write transaction), `Abort` and `Close` are no-ops. A copy of a `Cursor`
  value made before `Close` fails the same way and never touches the
  cursor that reuses its memory. A nested `Txn` that is still active when
  its parent commits or aborts ends with it (C commits or aborts it first
  and frees it; v1's handle then pointed to freed memory, and its
  finalizer aborted whatever transaction reused it): it fails the same
  way, and its finalizer does nothing.
* **Cursors that are not closed.** A cursor that is not closed keeps its
  memory (about 2 KiB) until its transaction ends or is reset, also when
  it is no longer reachable; then it drops its references to the map
  (so that a cursor kept for `Cursor.Renew` holds no pointers into a map
  that may be unmapped) and is garbage once unreachable. v1 freed a read
  cursor that was not closed in a finalizer. Close the cursors that a
  long-running read transaction opens.
* **Cursors of a reset transaction.** `Txn.Reset` detaches the
  transaction's cursors, as rlmdb's C API does (rlmdb `9f032fc1`): every
  operation of such a cursor but `Renew` and `Close` returns `EINVAL`,
  also after `Txn.Renew`, until `Cursor.Renew`, after which it starts
  unpositioned; `Cursor.Txn` returns nil meanwhile (and once the cursor's
  transaction has ended), `Cursor.DBI` the database handle. C and v1
  return `BadTxn` (`EACCES` for writes) before `Txn.Renew` and, after it,
  go on from pages of the old snapshot; `mdb_cursor_txn` keeps returning
  the transaction. rlmdb's reason is a data race between renewing such a
  cursor onto another transaction and the old transaction's next uses on
  another thread.
* **`Txn.ID`** is 0 while a read transaction is reset and after it ended
  (the engine's `mdb_txn_id`, as rlmdb). C keeps the old snapshot's id in
  a reset transaction, and v1 returned that (or its cached copy).
* **`Cursor.Renew`** is `EINVAL` for a cursor of a write transaction, onto
  a write transaction, and onto a transaction of another environment (C
  does not check the last one and writes past its cursor).
* **A parent of another environment.** `Env.BeginTxn` with a parent
  transaction of another `Env` is `EINVAL` (rlmdb `0f5cc25a`). C, and v1,
  begin a child that takes its state from the parent's environment and
  its limits from the other one.
* **Transactions that outlive `Env.Close`.** C requires every transaction
  to end before `mdb_env_close` (v1 then used freed C memory). Here `Close`
  stops new transactions and `Renew` (`EINVAL`), and a transaction that
  outlives it can only end: every other method of the `Txn` and of its
  cursors returns `EINVAL`, as for an ended transaction (`Reset` does
  nothing, `ID` keeps its value), while `Abort`, `Commit` and the
  finalizer end it. A read transaction keeps its snapshot protected until
  it ends, so `RawRead` slices returned before `Close` keep their bytes
  until then: the environment stays open underneath, with the
  transaction's reader slot, the map, the process's liveness lock in the
  lock file (so other processes' reader checks leave the slot alone), the
  files and the registry entry, until the last such transaction (active
  or reset) has ended, and is torn down then. Until that moment, opening
  the same path again in this process fails with `EBUSY` with a lock
  file; a `NoLock` handle opened meanwhile shares the closed one's reader
  table. On Windows, where open files cannot be removed, the
  environment's files can be removed only then. `Commit` of a write
  transaction after `Close` aborts it and returns `EINVAL`. An operation
  that began before `Close` finishes on the snapshot. `Close` waits for no
  commit or copy: a commit in progress, and a copy that has taken its
  snapshot, finish; a copy that has not fails with `EINVAL`.
* **`SetMapSize` on an open environment** may run while read transactions
  are active (they keep the map they began with); `EINVAL` while this
  process has a write transaction, as in C.
* **`MaxKeySize`** is 511 for LMDB 0.9 environments and follows from the
  page size for LMDB 1.0 ones (1978 for 4 KiB pages); before `Open` 511,
  or the 1.0 limit if 1.0 was requested with `SetFormat`.
* **Write transactions and threads.** As in v1, a write transaction must
  begin and end on one goroutine locked to its OS thread (`Update` does
  that). The goroutine that begins one is pinned to its thread
  (`runtime.LockOSThread`) until the transaction ends, also with `NoLock`;
  an end on another thread leaves it pinned (its thread then ends with
  it). rlmdb's C API refuses the two thread mistakes that make C wait for
  ever (rlmdb `de5cb947`, `485e1314`, `eec91392`), and so does this
  package:
  * `BeginTxn` of a write transaction (no parent) on a thread that has a
    write transaction of the same `Env` open returns `EDEADLK` (an
    `*OpError` of `mdb_txn_begin`; an `Update` inside an `Update` is the
    common case). C and v1 wait for ever (C with `MDB_NOLOCK` returns the
    open transaction again). Read-only and nested transactions begin as
    before; other threads wait.
  * Where the lock file's writer mutex belongs to the thread that took
    it, Linux, FreeBSD, illumos, Solaris and Windows, `Commit` on another
    thread commits
    nothing: the transaction ends as after a failed commit, and `Commit`
    returns an error wrapping `ErrTxnWrongThread` and the mutex's error
    (`EPERM`; Windows: `ERROR_NOT_OWNER`), so `errors.Is` finds either
    and `IsErrnoSys(err, syscall.EPERM)` holds; it is not an `*OpError`.
    `Prepare` on another thread returns the same error and leaves the
    transaction open for its own thread. The mutex stays with the thread
    that began the transaction until that thread exits, and the next
    writer recovers it as from a dead writer. C and v1 commit and ignore
    the failed unlock, and every later writer of any process waits for
    ever. `Abort` there panics, as rlmdb's C API ends the process: it
    cannot return an error, and aborting would leave the mutex held, so
    every later writer of every process would wait for ever without a
    word. It leaves the transaction open, so that its own thread can
    still end it; C and v1 abort and leave the mutex held. The finalizer of an unreachable write
    transaction still aborts it (on another thread): the mutex stays with
    the beginning thread until it exits and is then recovered.
  * `Rollback`, a plain `Copy` (`CopyFD`, and `CopyFlag` and
    `CopyFDFlag` without `CopyCompact`) and `IncrDump` (`IncrDumpFD`),
    which take the writer lock, return `EDEADLK` on a thread that has a
    write transaction of the same `Env` open, as `BeginTxn` does there,
    and create no file, as in rlmdb's C API (rlmdb `8078a0cc`). C waits
    for ever with a lock file; with `MDB_NOLOCK` it copies and dumps, and
    C 1.0's rollback undoes the snapshot the open transaction builds on.
    On Windows with a lock file, whose writer mutex its owner may lock
    again, C copies and dumps as with `MDB_NOLOCK`, and so do rlmdb and
    this package there; `Rollback` is refused there too.
    `IncrLoadFD` returns `EBUSY` while a write transaction of the `Env`
    is open, on any thread, and the compacting copy takes no writer lock.
  * Where rlmdb's C API returns `EDEADLK` to the thread that began such a
    transaction, for its next write transaction, this package does not
    (owner's decision, 2026-12-15): that thread's next write transaction
    takes the mutex it still holds as C does (on Linux and FreeBSD it
    waits for ever). rlmdb names threads by a counter in thread-local
    storage that no later thread gets; Go has only the ids of the lock's
    C library (`pthread_self`, `GetCurrentThreadId`), which are reused
    soon after a thread exits, so a stale id could refuse, or panic in,
    an unrelated later thread that should take the mutex over from the
    dead one. The kernel's thread ids (`gettid` on Linux, `thr_self` on
    FreeBSD) are reused only much later and would mostly do, but reading
    them on every write transaction was judged not worth it for now. The
    check covers open transactions only.
  * The threads are told apart by what the lock file's C library calls
    them (`pthread_self`; Windows: `GetCurrentThreadId`), without a lock
    file (`NoLock`) by the kernel's thread ids, which are not read on
    OpenBSD, illumos and Solaris: there a second write transaction of a
    `NoLock` environment on one thread waits for ever, as in C.
  Semaphores (macOS, iOS, the other BSDs) belong to no thread: another
  thread may end a write transaction there, and on Android, whose mutex is
  not robust and which any thread unlocks, and with `NoLock`, as in C.
  Go cannot unpin a goroutine from another one, so the goroutine that
  began such a transaction stays pinned to its thread until it exits (its
  thread then ends with it), and the pins of the goroutine that ended it
  stay as they were.
* **`ReaderList`.** `fn` gets one line per call, as C's message function.
  `fn == nil` is `EINVAL` (v1: an `OpError` holding errno -1). Before
  `Open` and with `NoLock` the text is `(no reader locks)` (C's output
  without a lock file).
* **Reader slots outlive read transactions.** lmdb-go opens every
  environment with `MDB_NOTLS`, under which C claims a reader slot (under
  the shared reader mutex) at each read transaction's begin and frees it
  at the end. Here a read transaction that ends (`View`, `Abort`,
  `Commit`) leaves its slot owned by the process and idle (`mr_pid` the
  process, `mr_txnid` `(txnid_t)-1`), exactly as C's default TLS mode
  leaves a thread's slot, and the next read transaction of the
  environment reuses it without the mutex and without a cgo call. Idle
  slots pin no snapshot (C's `mdb_find_oldest` ignores them), and other
  processes' reader checks leave them alone while this process lives.
  Other processes see them: `mdb_stat -r`, `mdb_reader_list` and
  `ReaderList` print them with txnid `-`, and `Info().NumReaders` (the
  table's high-water mark) counts them. At most `MaxReaders/4` slots (and
  at most 64) are kept; when the table gets nearly full (a new slot in
  its top quarter, or `MDB_READERS_FULL`) ending transactions release
  their slots instead; closing the environment releases them all. A reused slot keeps
  the thread id of the thread that claimed it (diagnostic only). See
  `internal/engine/slotpool.go`.
* **Finalizers.** `Env` and unmanaged `Txn`s have v1's finalizers. Cursors
  have none: v1's freed the C cursor of a read transaction, and here
  there is nothing to free. The finalizer of an unreachable nested `Txn`
  does not run while its parent lives (v1's aborted the child on the
  finalizer's goroutine, under the parent's user); the child ends with
  the parent.
* **Errors.** `Errno.Error` has LMDB 1.0's messages for 1.0's codes (C
  0.9: "Invalid error code"). The `*OpError` values returned for
  `MDB_NOTFOUND` by `Txn.Get` and `Cursor.Get` are shared; do not modify
  them.
* **Allocations.** `Txn.Get` and `Cursor.Get` with `RawRead` false copy
  the value (and key) out of the map as v1 does, but `Cursor.Get` puts key
  and value in one allocation (v1: two); the key's capacity ends at its
  length, so appending to it never overwrites the value, but holding the
  key keeps the value's memory alive. Read transactions and cursors reuse
  the memory of ended ones (one small allocation each, for the handle).
* **`Current` on a duplicate at the edge of a page** (a C bug, not
  ported). Replacing a duplicate of a `DupSort` key with `Cursor.Put(...,
  Current)`, C keeps the new item in the old one's place without checking
  the keys of the tree above it. When the old item is the first one of a
  page (and the new one has another size) or the last one of a page, the
  new item can land where searches do not look: `GetBoth` no longer finds
  it, and a later put can store duplicates out of order. C 0.9 and 1.0
  have this; rlmdb fixes it the same way. In exactly these cases the item
  is deleted and the new one put, as `Cursor.Del` followed by `Cursor.Put`
  would; the file is then what C writes for those two calls. The same
  holds for `Cursor.PutMulti(..., Current)` with a single value (C has the
  same bug there); with two or more values it replaces the item in place
  with each in turn, as C does. Every other replacement is C's, byte for
  byte.
* **`Current` with another key** (a C bug, not ported). `Cursor.Put(key,
  val, Current)` and `Cursor.PutReserve(key, n, Current)` with a key other
  than the one under the cursor (`lmdb.h` requires the same key; C never
  checks) keep the cursor's key, for values of every size. C stores the
  value under the old key where it overwrites it in place (a value of the
  same size, or one that fits the overflow pages it replaces), and
  otherwise writes the other key over the item at the cursor's position,
  which leaves the database out of order: searches for the new key and
  for keys around it can miss them (rlmdb `KNOWN_C_BUGS.md` row 58). A
  key the database's comparator calls equal to the cursor's is that key,
  and the other key still decides `BadValSize`, as in C. For a caller that
  passes the cursor's key nothing changes; for another one the file is
  the one C writes for the cursor's key.
* **Moves after a failed search** (a C bug, not ported). A `Cursor.Get`
  with `Set`, `SetKey` or `GetBoth` that does not find its key leaves the
  cursor on the next key. If that key has duplicates, the next `Next`,
  `Prev`, `NextDup`, `PrevDup` or `NextMultiple` enters them here with the
  key's own duplicates: every one once, in order, and `Count` right. C
  enters them with whatever the cursor's sub-cursor held before the
  search: a record from before other cursors added duplicates to the key
  (the count is the old one; after the duplicates' own tree split the walk
  sees only part of them; where they had moved, C crashes), another key's
  duplicates, which C returns under this key, or none (a new cursor: C
  asserts); after a delete under the cursor C returns the first duplicate
  twice (rlmdb `KNOWN_C_BUGS.md` row 59). Where C's state is right the
  results are C's, and so is what `Count`, `GetCurrent`, `FirstDup` and
  `LastDup` return right after the failed search (`EINVAL` on a key with
  duplicates, as in C).
* **Windows** (64-bit: x86-64, and arm64 by the same rules) follows
  rlmdb's Windows port and C LMDB's `_WIN32` paths, without cgo
  (`golang.org/x/sys/windows`): `SharedLockingAvailable` is true with and
  without cgo, and the lock file is C's (named mutexes `Global\MDBr…`,
  `Global\MDBw…`, `LockFileEx` on byte 0). As with v1 on C there, `FD`
  returns and `CopyFD` takes a `HANDLE`, and a write transaction holds a
  mutex that belongs to its thread (another thread's `Commit` gets
  `ErrTxnWrongThread`, wrapping `ERROR_NOT_OWNER`). An LMDB 0.9 data
  file opened for writing is as long as its map size (C 0.9 extends it
  in order to map it), and is never shrunk: C 0.9 sets the length
  outright, from a meta page it read before, which also shrinks a longer
  file and can cut pages another process committed meanwhile (rlmdb
  `KNOWN_C_BUGS.md` row 57); here the file is only extended, and, next to
  other processes, holding the writer mutex, under which every commit is
  made. An LMDB 1.0 file grows with its writes. Errors: LMDB's own errno values are Go's
  `syscall` constants (`syscall.EINVAL`, ...), as v1's `error_windows.go`
  made them from the C runtime's errno; system errors keep their Windows
  error code (`syscall.Errno`, e.g. `ERROR_ACCESS_DENIED`, 5), where v1's
  table read the codes 2, 5, 12, 13, 16, 22 and 28 as the errno of that
  number (5 became `EIO`). `error_windows.go` is kept. `ReaderCheck`
  clears the slots of a process that has exited even while some program
  still holds a handle to it (C keeps them until the last handle closes:
  rlmdb `KNOWN_C_BUGS.md` row 42). Tested on Windows x86-64, also with
  `-race`, with C LMDB built with MinGW-w64 and rlmdb as the other side;
  windows/arm64 builds and vets and has not run.
* **FreeBSD, OpenBSD, NetBSD, DragonFly** (64-bit) follow rlmdb's BSD
  support and C LMDB's selection there, with cgo for the locks as on
  Linux. FreeBSD: Linux's robust process-shared mutexes in the lock file
  (8 bytes there), `fdatasync`, with two rare races of C's left as they
  are (rlmdb `KNOWN_C_BUGS.md` rows 81 and 82: the kernel destroys the
  mutexes with the lock file's last mapping, so a process that attached
  while the last user closed fails its locks with `EINVAL` until it opens
  again; libthr finds a mutex by its address, so a lock file later mapped
  at the same address uses the old mutex). OpenBSD, NetBSD, DragonFly: POSIX named
  semaphores for LMDB 0.9 lock files, as on macOS (NetBSD's names are 14
  characters, as C's), and for LMDB 1.0 lock files the SysV semaphore set
  of C 1.0 (`semget(ftok(lockfile, 'M'))`), which tells the next writer
  about one that died. The first opener of such a lock file takes over the
  set at its key only if it has two semaphores and is the environment's:
  the stale lock file names it (a process that died with the environment
  open left it, whatever account it ran as) or the opener's account owns
  it. Any other set fails the open with `EEXIST` and is left alone
  (another program's set whose `ftok` key collides, a larger one, or
  another account's set the lock file does not name), where C 1.0 and
  rlmdb before `2fb635e` reset it (rlmdb `KNOWN_C_BUGS.md` row 46,
  rlmdb `53dac33`). `MDB_FDATASYNC` is
  `fsync`. On OpenBSD, which has
  no unified buffer cache, every write to the data file is followed by
  `msync(MS_INVALIDATE)` of the map, widened to whole OS pages where C's
  call fails unnoticed (rlmdb `KNOWN_C_BUGS.md` row 39). The port builds and
  vets for amd64 and arm64 (DragonFly: amd64), with and without cgo (the
  cgo builds against each BSD's headers and C library:
  `scripts/bsd-cc-check.sh`). FreeBSD 15.1 and OpenBSD 7.9 on arm64 are
  tested, against C LMDB 0.9 and 1.0 built there; NetBSD, DragonFly and
  amd64 have not run.
* **Android, illumos, Solaris, iOS** (64-bit) follow rlmdb's support for
  them and C LMDB's choices there. Android: Linux's process-shared
  mutexes in the lock file, not robust (bionic has none; C turns
  `MDB_USE_ROBUST` off there), so a writer that dies holding the writer
  mutex leaves it locked, as on macOS; `MDB_FDATASYNC` is `fsync`.
  illumos and Solaris: Linux's robust mutexes (24 bytes), and a 4-byte
  `mr_tid` (`pthread_t` is an `unsigned int`). iOS: macOS's semaphores
  and syncs. As on Linux, Android, illumos and Solaris take the locks
  through cgo and have `NoLock` only without it. They are compile-checked
  only (`PLAN.md`), not run.
* **64-bit only.** lmdb-go v1 built and ran on 32-bit platforms with C
  LMDB, whose 32-bit data files are a format of their own (the file
  depends on `sizeof(size_t)`), not shared with 64-bit processes. This
  implementation has only the 64-bit format, as rlmdb: a build for a
  32-bit `GOARCH` (386, arm, mips, mipsle) fails with `undefined:
  lmdb_requires_a_64_bit_platform` (`internal/format/arch_unsupported.go`).
  64-bit big-endian targets (s390x, ppc64, mips64) build; s390x is tested
  under emulation (QEMU user mode, with C peers built for it), ppc64 and
  mips64 are not. Like C, files are in the host's byte order.

## Tests of lmdb-go v1 that were changed

lmdb-go v1's tests (`lmdb/*_test.go`, `lmdbscan`, `exp/lmdbsync`) run
unchanged except:

* `lmdb/msgfunc_test.go` is gone with `msgfunc.go`: it tested the registry
  that passed Go callbacks through C to `mdb_reader_list`.
* `lmdb/val_test.go`, `TestVal`: the half that checked `getBytes`, a
  zero-copy view of a C `MDB_val`, is gone; `getBytesCopy` is tested on a
  Go slice.
* `lmdb/txn_test.go`, `TestTxn_Reset_readonly_C_free`: checks that a read
  transaction keeps its (pooled) state across `Reset` and `Renew` and
  releases it in `Abort`, instead of the C memory of v1's value buffers.
* `lmdb/env_test.go`, `lmdb_test.go`, `txn_test.go`: `Env.Open` gets
  `testFlags(flags)`, which adds `NoLock` in a build without shared
  locking (Linux without cgo), or with `LMDB_TEST_NOLOCK=1`, to run the
  suite on `NoLock` in any build;
  `TestEnv_ReaderList` needs a lock file and skips then.
  (`testflags_test.go` is new.)
* `internal/lmdbtest.NewEnv` adds `NoLock` in a build without shared
  locking (`lmdbscan`'s tests use it).
* `lmdb/env_test.go`, `clean`: on Windows, removing the environment's
  directory is retried for up to five seconds (with a garbage
  collection), since a transaction that outlives `Close` keeps the files
  open until a finalizer ends it (`TestTxn_finalizer`).
* `exp/lmdbsync` tests: `newEnv` takes the `*testing.T` and skips without
  shared locking unless the test asks for `NoLock` (with `NoLock`, `lmdbsync.Env`
  serialises its own transactions, which changes what those tests check;
  its handler runner deadlocks there by design); `TestNewEnv`,
  `TestEnv_Open` and `TestResize` skip without shared locking.
  `TestResize` names its helper program with `.exe` on Windows (`exec`
  refuses a file without an executable extension there).

lmdb-go v2's tests for the format API (`sniff_test.go`, `version_test.go`,
`preopen_test.go`) run with `Open` through `testFlags`, and
`TestEnv_PrevSnapshot` expects the previous snapshot for LMDB 0.9 as
well (v2: `EINVAL`). Tests of
what this package does differently are in `port_test.go`.
