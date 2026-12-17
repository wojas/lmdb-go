# Porting notes: rlmdb to Go

How this port follows rlmdb. The main parts are:

* the [sync point](#sync-point), the rlmdb commit that the port matches,
* the [file map](#file-map) and the [tests](#tests),
* the [design decisions](#design-decisions-go-vs-rust) where Go differs
  from Rust, and the [ledger](#ledger-deviations-from-c-and-rlmdb) of
  deviations inside the engine,
* [what was tested on each platform](#platforms-what-was-tested),
* the history: one "Sync with rlmdb" section per sync, with what happened
  to each rlmdb commit.

Differences that a user of package `lmdb` can see are in
`lmdb/DEVIATIONS.md`.

## Sync point

**rlmdb `1863dfd5`.** The section "Sync with rlmdb `387a1543..1863dfd5`"
describes the last step.

The port began at rlmdb `9ea2373`, whose `rust/` tree is `5a2ebd2` of
rlmdb's restructured history. The sync points since then were `e48ebe0`,
`3df6995`, `3a52745`, `7c60f17`, `c263389`, `bd52132`, `a790e921` and
`387a1543`.

## File map

| Go | rlmdb | status |
|---|---|---|
| `internal/format/*` | `format/*` (minus lockfile), consts, flags, error, cmp, idl | done, unit tests ported |
| `internal/sys/*` | `os/unix.rs`, `os/windows.rs`, `os/mod.rs` minus shared locks and the lock file | done (data map, pread/pwrite, fdatasync, file opens; `*_unix.go`, `*_windows.go`) |
| `lockregion.go` | `core/reader.rs` (interface only) | done |
| `memlock.go` | `core/reader.rs` `LocalReaders`, `core/registry.rs` `LocalShared` | in-memory region: NoLock reader table, committed txnid and writer lock; test stand-in for the lock file |
| `registry.go` | `core/registry.rs` | done (claims keyed by the data file and the lock file, see the ledger) |
| `slotpool.go` | (none; C's TLS-mode slot reuse) | idle reader slots kept for the next read transaction |
| `env.go` | `core/env.rs` | done |
| `dbi.go` | `core/dbi.rs` | done |
| `txn.go` | `core/txn.rs` | done |
| `cursor.go` | `core/cursor.rs` | done |
| `rocursor.go` | `core/ro_cursor.rs` + handle cursors of `txn_rw.rs` | done |
| `dirty.go` | `core/dirty.rs` | done (page pool for single pages and overflow runs) |
| `wcursor.go` | `core/wcursor.rs` | done |
| `txnrw.go` | `core/txn_rw.rs` | done |
| `pageops.go` | `core/page_ops.rs` | done |
| `freelist.go` | `core/freelist.rs` | done (find_oldest: see the ledger; the feature split-freelist's save) |
| `feature.go` | `feature.rs` | done (the opt-in features; `split-freelist`) |
| `variables.go` | `core/env.rs` `Variables`, `set_default_format` | done (`RLMDB_IGNORE_ENV`, `RLMDB_FEATURES`, `RLMDB_DEFAULT_FORMAT`) |
| `cursorput.go` | `core/cursor_put.rs` | done |
| `split.go` | `core/split.rs` | done |
| `cursordel.go` | `core/cursor_del.rs` | done |
| `commit.go` | `core/commit.rs` | done (with LMDB 1.0's `mdb_txn_prepare`: `Txn.Prepare`) |
| `rollback.go` | `core/rollback.rs` | done (LMDB 1.0's `mdb_env_rollback`: `Env.Rollback`) |
| `nested.go` | `core/nested.rs` | done |
| `spill.go` | `core/spill.rs` | done |
| `copy.go` | `core/copy.rs` | done, byte-identical to mdb_copy (-c) |
| `incr.go` | `core/incr.rs` | done: LMDB 1.0's incremental backups (`Env.IncrDump`, `IncrDumpFD`, `IncrDumpTo`, `IncrLoadFD`, `IncrLoadFrom`), the dumps byte-identical to `mdb_dump -i` where C's walk reads no stale page |
| `audit.go` | `core/audit.rs` | done (exported for tests: `Env.Audit`) |

## Tests

* `internal/format`: layout numbers of both formats, pages, nodes, meta,
  sniffing, comparators (against the literal C loops of both byte
  orders), ID lists (search, runs and removal against the literal C code),
  error texts.
* `internal/engine` (pure Go, also `CGO_ENABLED=0`): model test, write API
  (rlmdb `write_api.rs`), nested edge cases (`nested_txn.rs`), spilling,
  format selection and refused 1.0 features, NoLock (rule 2a: a long-lived
  reader across 40 commits keeps its values and every page of its
  snapshot), corrupt-input mutations (`robust_mutation.rs` style; 6000
  cases checked, `ROBUST_CASES` for more), zero allocations on the hot read
  path, benchmarks.
* `tests/engine` (C oracles from rlmdb's interop build; `RLMDB_DIR` or
  `RLMDB_BIN`; the 0.9 tests skip when the oracles' page size is not this
  process's, e.g. arm64 oracles under `GOARCH=amd64`): the lock-step write
  differential against `writeops` (C 0.9.36) and `writeops10` (C 1.0 at 1,
  4, 16, 64 KiB pages; 256 B to 64 KiB for small `MDB_DUPFIXED` items, and
  `writeops10_ndebug` for the one script on which C 1.0's assertions
  abort, rlmdb `KNOWN_C_BUGS.md` row 37) with every
  cursor compared after every step, then `mdb_dump`, `cpeer check-freelist`
  and a page-by-page structural comparison (port of interop `pagecmp`), and
  the Go engine reading C's result; Go-side spilling; plain and compacting
  copies byte-identical to `mdb_copy`/`mdb_copy -c`; Go reading `cpeer
  fill` data sets; `MDB_CURRENT` replacements against C's
  `mdb_cursor_del` + `mdb_cursor_put` (the `cr` op, row 38; also on a 2 KiB
  0.9 file, which the harness can start both sides from) and C-made files
  with a DUPSORT item on overflow pages, changed by Go and audited by C;
  plain copies with a real lock file (after a failed meta sync, by another
  process, equal to `mdb_copy`; of a file with a forged newer meta page).
  It takes 2 to 4 minutes natively and 7 to 9 under
  emulation (`GOARCH=amd64` under Rosetta with x86-64 oracles, or the
  x86-64 Linux container), where `go test`'s default 10-minute timeout
  fails it on a loaded machine: run it there with `-timeout 30m`.
* Linux: `scripts/build-c-writeops.sh <rlmdb root> <out dir>` builds the
  oracles from rlmdb's vendored C sources in the container (glibc and
  musl/Alpine), see its header for the command.
* Incremental backups: `internal/engine/incr_test.go` (rlmdb
  `tests/incr_dump.rs`, and the load's exclusivity in Go's form),
  `lmdb/incr_test.go` (the API through files, pipes and descriptors),
  `tests/engine/incr10_test.go` (rlmdb `interop/tests/incr10.rs`: dumps
  byte for byte against `mdb_dump10 -i`, chains loaded by `mdb_load10 -i`
  and by the engine, C's walk over stale pages) and
  `tests/lockfile/incr10_test.go` (the load next to C 1.0 readers, holders
  and writers).

## Design decisions (Go vs Rust)

* Structure follows rlmdb, including write cursors that hold page numbers
  plus dirty-list slot hints (`wcursor.rs`). That structure exists because
  of Rust's borrow rules; C's pointer model would be possible in Go, but
  rlmdb's code is the tested artifact whose decisions (KNOWN_C_BUGS rows)
  the port must keep. Stage 3 may revisit it for speed.
* One `Txn` type for read and write transactions (`w == nil` for read), one
  `Cursor` type (read cursor state, or an arena slot of a write txn), so
  the stage-2 `lmdb` layer stays thin.
* Read transactions: the per-txn DBI view is reset lazily with a
  generation counter (`Txn.gen`), so begin/renew is O(1) in `MaxDBs`;
  `Env.BeginRead(t)` reuses a `Txn` without allocating.
* The data map is reference counted (`sys.DataMap`): the env holds one
  reference while it is current, every transaction one (rlmdb's
  `Arc<DataMap>`); `SetMapSize` keeps live readers' slices valid.
* rlmdb's buffer pools and spare containers are allocation
  optimisations; stage 3 ported them in Go form (see "Stage 3" below).
* Commit gathers each contiguous run into one reused buffer and writes it
  with one `pwrite` (the `syscall` package has no `pwritev`): same bytes,
  one more copy. Stage 3 tried a raw `pwritev` on Linux: no measurable
  gain (tmpfs), not kept.
* The copy target is not opened with `O_DIRECT`/`F_NOCACHE` (rlmdb does,
  best effort): no effect on the bytes written.
* `mdb_txn_commit`/`mdb_txn_abort` of a parent with an active child commit
  or abort the child first, as C does (rlmdb cannot: the borrow checker
  forbids it).
* `LockRegion` gained `NumReaders()` (rlmdb `raw_num_readers`, used by
  `Env.Info`). `ReaderInfo` lives in `internal/format` so that lockfile can
  implement the interface without importing engine. `OpenLockFunc` must
  return a nil interface (not a typed nil pointer) for "no lock file".
* rlmdb's environment variables (`variables.go`) keep rlmdb's names, so
  that one setting serves C programs on rlmdb, rlmdb's tools and Go
  programs on a host: `RLMDB_FEATURES`, `RLMDB_IGNORE_ENV` and the
  experimental `RLMDB_DEFAULT_FORMAT` (rlmdb's values `0.9` and `1.0`
  only). lmdb-go v2's `LMDBGO_DEFAULT_FORMAT` is not read (owner's
  decision). The engine reads them only with `Options.ReadEnvironment`,
  as rlmdb's Rust API; the public API sets it unless the program calls
  `Env.SetReadEnvironment(false)`, as rlmdb's C API
  (`rlmdb_env_read_environment`; named with `Set` as lmdb-go's other
  setters before `Open`, owner's decision of 2026-12-11). A setuid or setgid process reads none
  (`sys.SecureGetenv`: `AT_SECURE` from the auxiliary vector on Linux and
  Android through `unix.Auxv`, whose linkname inside x/sys the owner
  accepted on 2026-12-11, `issetugid` on macOS and the BSDs, the
  real and effective ids elsewhere; no cgo). The opt-in features
  (`feature.go`) follow rlmdb's core; the errors carry no name (rlmdb's
  C API has none either), so `Open` returns `UnknownFeature` or
  `FeatureIsFixed` (rlmdb's codes, -30600 and -30601) as `mdb_env_open`
  does in rlmdb's C library.

* The transaction's DB table is as long as the environment's DBI table
  when the transaction begins (`me_numdbs`, at least `minDBTable`, 16
  slots), not `me_maxdbs` as in C and rlmdb, and grows when the
  transaction touches a later slot (`Txn.reach`: a handle opened after it
  began, by it or by a child; doubling, up to `me_maxdbs`). A reused `Txn`
  keeps what its table grew to (`Env.BeginRead`, the top-level write
  transaction, a parent's spare child). `Txn.ndbs` (C's `mt_numdbs`)
  bounds every loop over it, and the top-level write transaction reuses
  its predecessor's table (C reuses `me_txn0`), so a transaction costs
  O(DBs in use), not O(`MaxDBs`) (stage 2: lmdb-go's tests set `MaxDBs`
  to 65536; stage 20: at that setting a table of `MaxDBs` slots was 6.8
  MiB, made anew for every read transaction a `Txn` pool did not supply).
  `Txn.dbe` does not grow the table, so that it stays inlinable: the slot
  indices that do not come from a checked handle (`dbiEntry`), a core DB
  or `ndbs` are reached first (`openDB`, `adoptRegistration`, `createDB`,
  `recreateDB`, and the parent at the end of a child). Handles behave as
  with tables of `me_maxdbs` slots: `MDB_DBS_FULL` at `MaxDBs`, `EINVAL`
  beyond it, a handle opened elsewhere usable at once. The environment's
  sequence numbers (`dbiRegistry.seqs`, 4 bytes a slot) stay `me_maxdbs`
  long: they are read without a lock on every use of a handle.
* `Env.Close` with transactions still alive (stage 2, for lmdb-go's
  finalizers; C requires them all to end first): `BeginRead`, `Renew` and
  write `BeginTxn` fail with `EINVAL`, and the live ones keep working
  until they end. The teardown (pooled slots, lock region, files,
  registry entry) runs when the last data map is unmapped
  (`Env.mapFreed`): every transaction holds a map reference from its begin
  to its end, Reset included, and takes it before it touches the lock
  region; the environment holds one on its current map until `Close`. So
  surviving transactions keep their reader slots and the process's
  liveness lock (their snapshots stay protected against writers here and
  in other processes) and never use a torn-down region, without a lock
  around their operations; reopening the path meanwhile is `EBUSY` with a
  lock file, and a `NoLock` handle opened meanwhile shares the region
  (stage 4, review findings P1-4 and P1-5: `Close` cleared their slots and
  closed the lock file under them).
* `LockRegion.UnlockWriter` returns an error (the Linux mutex refuses an
  unlock from another thread, EPERM): `Commit` reports it if the commit
  itself succeeded, `Abort` ignores it as C does; the in-process writer
  lock is released anyway, so the next writer recovers the mutex once the
  owning thread ends.

### Lock order

Locks are taken in this order, outermost first; a goroutine waits for a
lock only while it holds none that comes after it:

1. `lmdb.Env.closeLock` (package lmdb, one per handle): the handle's own
   state (`Open`, the settings made before it, `Close`) and the short
   `Env` methods that use the open environment. It is never held while
   waiting for a writer lock: transactions (begin, commit, abort,
   finalizers) and copies do not take it, `SetMapSize` only tries
   `writerMu`. The one wait under it is a `NoLock` `Open` that finds a new
   file being set up by another handle and waits for the file's shared
   writer lock (3), whose holder is that other `Open`.
2. `Env.writerMu` (one per handle): its write transaction, or a plain copy.
3. The region's writer lock: the lock file's writer mutex, or under
   `NoLock` the in-memory region's, which every handle of the file in the
   process shares. Its owner-death repair (Linux) takes the reader mutex.
   A goroutine holding one handle's writer locks never begins a write
   transaction or copy in another handle of the file.
4. Leaves, held briefly and never while waiting for anything else: the
   reader mutex (slot claims, releases, reader checks), `Env.mapMu`, the
   DBI registry's and the environment registry's mutexes. Readers never
   wait for 2 or 3; they at most try 3 (`TryLockWriter`).

A map reference (`Env.pin`, a transaction's map) is not a lock: taking
one never waits, and it keeps alive what the holder uses (lock region,
files) until it is released. Rules that follow from this (stage 4 review,
round 2):

* The owner-death repair reads the meta pages through the map the waiting
  goroutine pinned before it began to wait (`Env.lockWriter`), never
  through `Env.dmap`, which `Close` clears (finding P1-3: after a `Close`
  the repair failed, and the mutex was left `ENOTRECOVERABLE` for every
  process).
* Once a write transaction has released the writer locks (2 and 3), its
  `Txn` is the next writer's (`writerState.txn`): `end` detaches the map
  before the unlock, releases it after, and touches nothing of the `Txn`
  after the unlock (finding P1-1).
* Copies and transaction ends do not take `closeLock` (finding P1-2: a
  copy waiting for `writerMu` under it, a `Close` queued for it, and the
  writer's commit waiting for it behind the `Close` deadlocked). After
  `Close`, the engine keeps what they use until their transaction ends.

### Stage 3: performance (divergences from rlmdb's structure)

Measurements and what is left: `tests/bench/RESULTS.md`. Allocation
counts of the API's hot paths are pinned by `lmdb/alloc_test.go`.

* One `Txn` per environment for top-level write transactions
  (`writerState.txn`), reused by each as C reuses `me_txn0`: its DB
  table, dirty list and page pool (C's `me_dpages`; it keeps as many spare
  pages as the last transaction used, at most 256 MiB), cursor arena,
  spill set, page lists and every scratch buffer below. rlmdb keeps the
  containers in a `SpareTxn` (bounded to 4096 entries and 16 cursors);
  here the whole `Txn` stays, unbounded except for the pool, as the
  owner's allocation rules ask. A `Txn` must not be used after its
  `Commit` or `Abort` once another write transaction began (package
  `lmdb` drops its reference at the end, as lmdb-go did with C's, also
  for nested transactions that end with their parent; `Txn.Owner`
  changes at every begin, so a handle can tell its transaction is
  over); cursors of an ended transaction still fail cleanly (arena
  generations).
  The arena hands slots out in the order a new one would, so cursor
  fixups run in the same order as before.
* A parent keeps its last nested transaction's memory (`spareChild`) for
  the next child; a child borrows its parent's spare-page lists by taking
  them over (and gives them back), instead of copying them buffer by
  buffer; the merge of a child's dirty list builds into the index it
  replaced last time.
* Scratch space of the write path lives in the write transaction
  (`wstate`): a LIFO stack of page buffers for the temporary copies of
  splits and merges (they nest as the operations recurse up the tree),
  the node offsets of a split per recursion depth, the keys and value of
  `nodeMove`/separator updates, the DUPSORT put's old data, new sub-page
  and sub-DB record (C's `me_pbuf`), the free DB keys of `reclaimRun` and
  `freelistSave` (distinct: the latter's puts can call the former; a key
  passed to a comparator through a function value escapes, so a local
  array would be heap-allocated), the flush list, `me_pghead`'s memory
  and `freelistSave`'s copies. rlmdb allocates most of these per call.
* Overflow runs are pooled by length like single pages (C mallocs and
  frees them).
* `mdb_page_touch` copies a page as C's `mdb_page_copy` does, skipping
  the gap between `mp_lower` and `mp_upper` (zeroed instead of left as
  the buffer was; rlmdb copies the whole page).
* Tried and not kept: a branch-free binary search in `searchPage`. A
  lower-bound search is wrong where C's probe sequence matters (pages
  need not be sorted after the C behaviours the port keeps, e.g. keys
  replaced in place; the write differential caught it), and masking C's
  own step made lookups 15-40% slower on Apple M1: with the branch the
  CPU speculates into the next probe's load.

## Ledger: deviations from C and rlmdb

* NoLock (AGENTS.md rule 2a): C's MDB_NOLOCK leaves writer serialisation
  and reader safety to the caller. rlmdb tracks readers in memory too
  since 86a4d1b (the Go port did from the start). Here the environment
  always has a region: without a lock file (NoLock, or OpenLock returning
  nil on a read-only file system) an unbounded in-memory reader table
  (MemLock) that FindOldest consults, and write transactions stay
  serialised by its writer lock. The NoLock handles of one data file in
  the process share one MemLock (registry.go, rlmdb d3d9239), so this
  holds across handles. Snapshots under
  NoLock still come from the newest meta page (C's mdb_env_pick_meta), so
  commits by another process (coordinated by the caller) are seen. Readers
  use the lock-file protocol with an in-process stand-in for mti_txnid
  (the in-memory region's TxnID: set by this process's writers to the
  file's newest snapshot at their begin, rlmdb 9a9aef5, to the snapshot
  they began from before the meta write, and to their own after it), plus a
  catch-up with other processes' commits while no writer of this process
  holds the shared writer lock (TryLockWriter); a plain copy adopts the newest txnid under the
  writer lock before its transaction renews (noLockSnapshot; rlmdb's
  design, commit ade31f0; stage 4, review finding P1-1: comparing the
  txnids of two copies accepted a torn copy, N's roots with N+2's txnid).
  C's observable outputs are kept: no lock file is created, Info.NumReaders is
  0, ReaderList is nil (C prints "(no reader locks)"), ReaderCheck is 0,
  and there is no reader limit. A meta copy that fails validation is
  retried if the published txnid moved meanwhile, at most 16 failed copies
  per begin, in both reader paths (rlmdb 3811bea; this port retried
  without bound under NoLock and not at all with a lock file before).
  Differences from rlmdb's code that remain (no observable difference
  found): a write transaction takes its handle's writerMu
  before the shared writer lock (rlmdb the file's lock first), so
  SetMapSize of a handle whose writer waits for another handle's is
  EINVAL already; idle reader slots stay in the shared table per handle
  (slotpool.go), released at the handle's teardown.
* Reader slots (stage 4, `slotpool.go`): C with `MDB_NOTLS` (lmdb-go's
  mode) and rlmdb claim a slot under the reader mutex at every read
  transaction's begin and free it (`mr_pid = 0`) at the end. Here the end
  leaves the slot idle and owned (`mr_txnid = (txnid_t)-1`, as C's TLS
  mode leaves a thread's slot) in a bounded per-`Env` pool, and the next
  read transaction takes it without the mutex (no cgo call on the read
  path, AGENTS.md rule 1); C's `MDB_BAD_RSLOT` check (`mr_pid` ours and
  idle) runs before reuse, and a slot that fails it is dropped. Bound:
  `min(MaxReaders/4, 64)`; a claim at index `MaxReaders*3/4` or above, or
  `MDB_READERS_FULL`, turns pooling off until a claim lands lower. Other
  processes see the idle slots (`mdb_stat -r`: txnid `-`) and count them
  in `mti_numreaders`, as for a C process in TLS mode; the environment's
  teardown releases them. Not in rlmdb (to be proposed there).
* The registry of open environments (registry.go, rlmdb
  core/registry.rs since d3d9239, as of 4762f54): a data file is claimed
  exclusively with a lock file (a second open is EBUSY, before the lock
  file is touched) and shared under NoLock (any number of handles, one
  MemLock); the two kinds refuse each other, and a read-only handle on a
  read-only file system claims exclusively. Claims are by the data file's
  resolved path (before anything is opened) and by device and inode (once
  it exists, from `stat` before the lock file is touched, again from each
  opened descriptor, the meta descriptor too). The lock file is claimed by
  device and inode once it is open, before it is locked
  (`lockfile.OpenClaimed` with the `LockClaim` of `OpenLockFunc`). A
  descriptor a refused open cannot keep is closed, or parked in the registry
  until the handle holding that lock file is gone (`regParked`, `Dispose`,
  also for `SniffFormat`). rlmdb claims the path given (the directory, or
  the file with MDB_NOSUBDIR), then opens the data file read-only to claim
  it and sniffs its format from that descriptor; here `stat` gives the
  identity without a descriptor to park, and the sniff opens by name after
  it. Both refuse and share the same opens. Processes that open a data file
  in different modes use different lock files (`lock.mdb`, `<file>-lock`),
  in C as here: they do not exclude each other.
* `MDB_DUPFIXED` items of one byte: from stage 2 on the port inserted,
  deleted and split them as C does, but its SIZELEFT saturated where a
  64 KiB page's `mp_upper` wraps (every later insert split the page) and
  its compacting copy refused such pages as corrupt. rlmdb fixed the same
  in d039bf9 and 8dcdb22, and the port now follows its code (one
  `leaf2Count` with C's wrapping 16-bit arithmetic, SIZELEFT of a
  `P_LEAF2` page modulo 2^16, `copyUsed`; rlmdb `KNOWN_C_BUGS.md` row 37 for
  C 1.0's assertion).
* MDB_CURRENT with an item too big for a node on a DUPSORT key's only
  item (rlmdb `KNOWN_C_BUGS.md` row 38, found by this port's FuzzWriteModel):
  implemented from rlmdb's decision first, aligned with its fix (`dc90f21`)
  in the sync to `3df6995`. The writer never creates an F_BIGDATA node in
  a DUPSORT database: such an MDB_CURRENT is caught right after the
  positioning and runs as mdb_cursor_del + mdb_cursor_put
  (`replaceCurrent`, which the row 15 route shares; the transaction fails if
  the put after the delete fails), and so does a put of an item the
  duplicate order calls equal that does not fit (in an MDB_MULTIPLE batch
  the batch goes on); the test is mdb_node_add's (`overflowsNode`). A
  lone F_BIGDATA item (C writes one) is read through its overflow pages
  when it becomes a duplicate, and they are freed before the sub-page or
  sub-DB root is built (an item longer than the maximum key size is
  MDB_CORRUPTED).
* MDB_CURRENT on a duplicate in a sub-DB that C leaves in a leaf searches
  do not look in (rlmdb `KNOWN_C_BUGS.md` row 56, found by this port's
  FuzzWriteModel; C 0.9 and C 1.0 alike). Fixed in this port first
  (229ea68), then in rlmdb (`b778cca`, after the pinned `3df6995`), and
  aligned with rlmdb's fix. C keeps the new item in the old one's leaf at
  its index: the first item of a leaf other than the leftmost, replaced by
  one of another size that sorts before the branch key above the leaf
  (0.9's ITS#8447 path, without fix_parent), or the last item of a leaf
  other than the rightmost, replaced by one of any size at or after the
  next leaf's branch key, which a delete of that leaf's first item leaves
  behind (0.9 and 1.0, MDB_DUPFIXED too). MDB_GET_BOTH then does not find
  the item, and later puts land out of order. Exactly these replacements
  are caught right after the row 38 check, before the spill check and the
  page touch, and run as mdb_cursor_del + mdb_cursor_put
  (`currentDupOutsideLeaf`, then `replaceCurrent`); the branch keys are
  compared as searches compare them (`CompareInPage`). As in rlmdb this
  includes MDB_MULTIPLE with one item (C has the same bug there), which
  then reports one item stored; two or more items are C's in-place
  replacement. The files are C's for those two calls
  (`TestDifferential*CurrentDupOutsideLeaf`, the other cursor on the
  replaced item where it stays in place;
  `TestCgoCurrentMultipleOutsideLeaf` for MDB_MULTIPLE against C 0.9
  through `tests/cgolmdb`).
* A failed sync after the meta page write (macOS: the `F_FULLFSYNC` after
  the `O_DSYNC` write; stage 4 review, round 2, P2-4; rlmdb
  `KNOWN_C_BUGS.md` row 41) is handled as C handles a failed meta page write:
  the old txnid is written back and the environment is fatal (`MDB_PANIC`
  for later transactions and copies). C 0.9.36 and 1.0 return the sync's
  error and keep the page there; rlmdb did the same until `bf3a0c0`, whose
  version this is (the test hook is its `fail_next_meta_sync`:
  `Env.FailNextMetaSync`).
* A plain copy writes no meta page newer than its snapshot
  (`snapshotMetas`, rlmdb's `hide_newer_meta`, `bf3a0c0`): if the other
  meta page names a newer txnid and the snapshot's own page holds the
  snapshot, the other page gets the snapshot's meta (the part a commit
  writes); otherwise both are copied as they are (until the sync to
  `3df6995` this port failed with MDB_CORRUPTED when the own page did not
  hold the snapshot, which only a racing writer of another process causes
  without a lock file). Such a newer page exists only after a commit whose
  meta page reached the file while its write or sync failed (C on macOS
  after a failed `F_FULLFSYNC`; anyone when the write-back failed too), or
  without a lock file with a writer of another process racing the copy.
  C's `mdb_copy` copies both pages as they are, so its copy then names
  pages it does not contain (C 1.0 does not even open such a file). Copies
  of every other file stay byte-identical to `mdb_copy`'s.
* A compacting copy stops with MDB_CORRUPTED as soon as it would hold more
  pages than the source snapshot (`copyWriter.limit`, rlmdb `5d8bc38`,
  `KNOWN_C_BUGS.md` row 44): C's mdb_env_cwalk writes the shared or cyclic
  pages of a damaged tree once per path to them, without bound.
* rlmdb's ledger rows 39 to 44, here: row 39 (OpenBSD's `msync` of a range
  that does not start on an OS page) is the BSD port's; row 40 (the robust
  mutex repair validates the meta pages) holds here as in rlmdb
  (`pickMetaIn` validates both pages, and a failed repair leaves the
  mutex unrecoverable, `internal/lockfile` `TestWriterRepairFailure`); rows 41
  and 44 as above; row 42 (`OpenProcess` with `SYNCHRONIZE`) and row 43 (the
  Windows lock-file size in 64 bits) are the Windows port's, which follows
  both (`internal/lockfile/filelock_windows.go`).
* rlmdb's ledger rows 45 to 52, here: row 45 as in rlmdb (`takeSnapshot`
  pins what mti_txnid names, also on read-only handles while it is 0; test
  hook `Env.AfterNextMetaWrite`); row 46 (`checkReusable`); row 47
  (`lockfile.OpenClaimed`, `errLocksRemoved`; on Windows since the sync to
  `7c60f17`: a named mutex that does not exist); row 48 (`Layout.MinPageSize`);
  row 49 (`setSnapshot`); row 50 (`walk`, `rcursor.step`, `Txn.walkLimit`,
  `nextTxnidKey`, the limits of `drop0Walk`, the check in `freelistSave`);
  row 51 has nothing to port (no chunked map); row 52: as C and rlmdb, nothing
  invalidates the map after a failed meta write, so on OpenBSD a plain copy
  taken from a map differs from this port's in that page
  (`sameButFailedMetaPage` in `tests/engine`).
* rlmdb's ledger rows 53 to 60, here: rows 53 and 55 are `mdb_load`'s
  (not here); row 54
  (`format.MaxDBsLimit`: `SetMaxDBs` and `Open` beyond 1,048,576 are
  EINVAL); row 56 above; row 57 (Windows: a 0.9 data file is only
  extended, holding the writer mutex next to other processes:
  `Env.extendForMap`, `extendUnder`, `sys.ExtendFile`,
  `sys.MapNeedsFileLength`; `sys.MapData` maps what the file has); row 60
  (`format.MaxReadersLimit`: `SetMaxReaders` and `Open` beyond 1,048,576
  are EINVAL, before any file is created; an existing lock file with a
  larger table is attached to, as before); row 58 and row 59 below.
* Row 58 (found by this port's `FuzzWriteModel`, fixed in rlmdb first,
  `be6cf0e`): `MDB_CURRENT` through a main cursor puts the cursor's key
  whatever the caller passed (`currentKeyIfOther`), for data of every
  size, on overflow pages and in `MDB_DUPSORT` nodes, rows 15, 38 and 56's
  delete and insert included. C writes the caller's key over the node
  where it rewrites it, which leaves the leaf out of order, and keeps the
  old key where it overwrites the data in place. A key the comparator
  calls equal is the cursor's and is written as C writes it; the caller's
  key still decides MDB_BAD_VALSIZE and the spill estimate, as in C. The
  files are those C writes for the cursor's key (`tests/engine`
  `TestDifferential*CurrentOtherKey`, the `cw` op of rlmdb's `writeops`;
  the generated scripts send MDB_CURRENT with another key as `cw`).
* Row 59 (found by this port's `FuzzWriteModel`, fixed in rlmdb first,
  `555309b`): a move that enters the duplicates of the node a failed exact
  search left the cursor on first sets the sub-cursor up from the node
  (`reenterDups`), where C uses whatever the sub-cursor held (a stale or
  another key's record, none, a `C_DEL` mark). The port had kept C's
  behaviour and its model did not check such moves (`fzPos.lost`); the
  model now tracks them as rlmdb's (`fzPos.missed`). `tests/engine`
  `TestCgoMovesAfterAFailedSearch` has C 0.9's results next to the port's.
* Row 19, fixed in this port first (`e559ba3`, `f19cfe7`) and then in
  rlmdb (`4cfda85`, `593ddd2`), aligned: a nested transaction's abort does
  not look up the databases its parent has a live view of under the same
  registration (`Txn.hasView`, rlmdb's `TxnDb::is_live_view`: valid, the
  same sequence number, not `DB_STALE`, and, here, of the parent's
  generation of its lazily reset table), so their handles stay, as C
  keeps them; and `mdb_dbi_open` with `MDB_CREATE` puts the record with
  the cursor its lookup left positioned, as C does
  (`findOrCreateNamedDB`, rlmdb's `find_or_create_named_db`). Both matter
  in a main DB out of order (a comparator changed between opens, a
  damaged file, a C writer's MDB_CURRENT put with another key, row 58),
  where searches miss keys that are there; the first also in a 0.9 file
  whose main DB the parent emptied (row 21), where the abort closed the
  handles of the databases the parent changed and its commit failed with
  MDB_BAD_DBI, where C writes their records back. Every other handle is
  still looked up at a child's abort, also one registered before the
  child began (its database may have been deleted by another process);
  row 19 records what remains of the difference to C. Here the pages are
  C's (`tests/engine` `TestCgoUnsortedMainChildAbortAndOpen`,
  `TestCgoChildAbortAfterEmptiedMain`, `TestCgoSortedMainManyDatabases`
  against C 0.9; the 1.0 format at engine level, with the records of
  rlmdb's `capi_unsorted_main.c` trace of C 1.0).
* Rows 61 to 64 (two-phase commit, rlmdb `328d805`), as rlmdb: a prepare
  with nothing to write ends the transaction as an empty commit, after
  which `Commit` and `Abort` have nothing left to do (row 61; C frees its
  write transaction twice); `Rollback` refuses (`MDB_CANT_ROLLBACK`,
  nothing written) when the previous meta page holds no committed
  snapshot (row 62: after an odd txnid's rollback C takes its own page
  for one) and while a reader slot pins the txnid (row 63), and publishes
  the previous txnid once, before the page, and writes the old page back
  whole after a failed write (row 64). Not in rlmdb's Rust API, which
  cannot express them: a nested or read transaction's `Prepare` is
  `EINVAL` with nothing changed (rlmdb aborts the nested one, which its
  `prepare(self)` consumes; C commits it into its parent).
* `MDB_PREVSNAPSHOT` (rlmdb `eed4cb5`, `9ce7815`, `eff18f3`, `b629dcb`),
  for both formats, with rlmdb's fixes of C 1.0's rows 67 to 71: the
  first commit publishes its own txnid (`endPrevSnapshot`; C the older
  one, row 67); a read-only handle that shares the environment leaves
  `mti_txnid` alone and copies the older meta page under the writer lock
  (`takePrevious`, `Env.prevShared`; C publishes the older txnid for
  every process, row 68): the one read path that waits for the writer
  lock; a plain copy is one of the previous snapshot (`snapshotMetas`;
  row 69); a handle that closes holding the exclusive lock publishes the
  newest txnid first (`publishNewestAtClose`; row 70); a rollback while
  the flag lasts is C's and then ends the flag (row 71). A `NoLock`
  handle with the flag claims the data file exclusively in the registry
  until its first commit (`shareRegistration`, rlmdb's
  `Registration::share`). The flag ends in `writeMeta`, so a prepared
  transaction's commit ends it and its prepare does not.
* The opt-in feature `split-freelist` (rlmdb `251405c`, `04b083c`; not in
  C): the save splits the pages a transaction freed over records of one
  page (`saveSplitFreePgs`, `maySplit`), the commit writes both meta
  pages, both synced also with `MDB_NOMETASYNC` (`writeMeta`,
  `writeDuplicateMeta`, `writeMetaPage`'s `forceSync`), and `Txn.ID`
  after `Prepare` is the ID the commit publishes (`commitID`, as rlmdb's
  C library's `mdb_txn_id`). A pair a dying process left half written is
  left as it is (`04b083c`). The files are byte for byte rlmdb's
  (`tests/lockfile` `TestSplitFreelistFilesAsRlmdb`, against rlmdb's
  `mdb_drop` with `RLMDB_FEATURES`; C audits them); rlmdb's
  `split_freelist.rs` is ported to `splitfreelist_test.go`.
* Rows 65, 66 and 72 to 74 (incremental backups, rlmdb's `t3/incr-dump`),
  as rlmdb: the dump's records are pages whose header names their own
  position with a txnid in the range (row 72, not C's walk from header
  to header), every record written whole (row 73), the flags left alone
  (row 74); the load holds each dump's meta pages back until its data
  pages are written and synced (row 65), checks its input (row 66), holds
  the writer lock, refuses with `EBUSY` while a reader pins a snapshot or
  this handle has a write transaction, and publishes the loaded snapshot.
  Where the Go form differs from rlmdb's (`incr.go`):
  * rlmdb keeps this process's transactions out with its map's lock and,
    without a lock file, its in-memory reader table's lock, which every
    begin takes. Go's readers take no lock, so the load closes a gate
    (`loadGate`) that a reader consults after it published its txnid in
    its slot, and then checks the reader table: with sequentially
    consistent atomics one sees the other (the pattern of ITS#7970), and
    the reader waits or the load fails with `EBUSY`. A reset read
    transaction of another handle of a NoLock file does not fail the load
    (rlmdb: `EBUSY`, since its renewal takes no lock there): here it waits
    at `Renew` and reads the loaded snapshot, as a reset transaction of the
    loading handle does in both (owner decision, 2026-12-11: kept, since
    the port keeps idle reader slots for reuse that look like reset
    transactions). `Env.Info` and `Env.Stat` wait for a load as rlmdb's do
    on its map: they hold the gate's read lock while they read the meta
    pages (owner decision, 2026-12-11; before, they read the meta pages as
    the load left them meanwhile).
  * A read-only environment on a read-only file system (no lock file,
    not NoLock) takes its in-memory writer lock like a NoLock one: its load
    fails at the first write (`EBADF`), an empty one succeeds (rlmdb:
    `EBUSY` for both). Kept (owner decision, 2026-12-11): it is C's error,
    and rlmdb's for a read-only environment with a lock file.
  * The end of the input inside a page is `EIO` (rlmdb:
    `io::ErrorKind::UnexpectedEof`, `EIO` to C callers).
  * `MDB_PREVSNAPSHOT`: the load ends the flag as a commit does once it
    wrote meta pages (`d846177`'s `end_prev_snapshot`: `publishLoaded`
    calls `endPrevSnapshot`); an empty or cut load leaves it. The dump of
    a handle with the flag is one of the previous snapshot: its bound is
    the snapshot `beginWithMetaPages` picks, as a read transaction does.
  * Found here, not in rlmdb: a write transaction bounds the cached
    `me_pgoldest` by the snapshot it begins from (`beginWrite`). The
    loading handle forgets its own (`pgOldest = 0`, as rlmdb), but under
    NoLock another handle of the file kept the value it had seen before
    a load that made an older snapshot current (a full dump of another
    environment loaded onto a longer history), took free-list records of
    the loaded history for reusable while a reader held the loaded
    snapshot, and overwrote its pages
    (`TestIncrLoadOfAnOlderHistoryKeepsReadersSafe`). mdb_find_oldest
    never returns more than the snapshot, so the bound changes nothing
    else. rlmdb fixed it in `ed965a9a` the other way: the NoLock handles
    of a file share the value (`LocalShared::pg_oldest`) and the load
    resets it. The bound is kept (it covers the case without sharing
    anything); rlmdb's test passes with it
    (`TestIncrLoadBackToAnOlderSnapshotKeepsItsReadersPages`).
* rlmdb's ledger rows 78 to 83, here (the sync to `a790e921`, "engine
  fixes, locks, tests" below): row 78 (`Txn.checkRun`: an overflow run
  read from the file ends within the file; on Windows the check adds
  nothing, as in rlmdb), row 79 (`Txn.mappedPageToWrite`), row 80
  (`lockfile.mayInitialise`), rows 81 and 82 (FreeBSD's libthr mutexes:
  C's behaviour, kept, the tests skip as rlmdb's), row 83 (the C
  oracles' patch on Windows; the port's compacting copy has no writer
  thread). Rows 84 to 86 are `MDB_WRITEMAP`'s.
* Every KNOWN_C_BUGS.md decision of rlmdb is kept as rlmdb implements it
  (the differential test exercises the cursor-state ones with rlmdb's
  repairs of C's side).

## Platforms: what was tested

"The C tests" below are the `tests` module against C LMDB 0.9.37 and
1.0.3, built on or for that platform. "The interop matrix" is rlmdb's,
with the Go peer (`tests/gopeer/README.md` has the results).

### Linux

x86-64 and arm64, with glibc and with musl, with and without cgo. The C
tests pass too. The interop matrix passes with glibc on both, and with
musl on arm64.

s390x, a big-endian system, is tested under QEMU emulation with glibc:

```sh
LINUX_TEST_IMAGE=golang:1.25-trixie LINUX_TEST_PLATFORM=linux/s390x \
    scripts/linux-test.sh
```

Without a command, this runs the root module only. Both modules last ran
on 2026-12-17, at `e6669f6`. The one failure was a bug in the page audit of
`tests/gopeer`, which is fixed. Tests of recovery after a dead lock owner are skipped, because QEMU
has no robust mutexes. ppc64 and mips64 build and are untested.

### macOS

arm64, and x86-64 under Rosetta, with and without cgo. The C tests pass on
both, and the interop matrix on arm64.

### Windows

x86-64 on Windows 10, with Go 1.27 and the C programs built with
MinGW-w64. Both modules pass, also with `-race`. The tests that depend on
the file system ran on exFAT and on NTFS. The interop matrix passed on
2026-11-03. arm64 builds and vets, and has not run.

`go vet` of the `tests` module reports "possible misuse of unsafe.Pointer"
in `tests/cgolmdb`. That is the pinned copy of lmdb-go v1, which is never
edited.

### FreeBSD

15.1 on arm64, with Go 1.26 and the system's clang, on 2026-11-03. The
root module passes with and without cgo. The C tests, then with C LMDB
0.9.36 and 1.0, and the interop matrix pass, but for the results below.
Later changes have not run there. Known results that are
not bugs of this port:

* rlmdb's `killed_writer` scenario did not count FreeBSD's locks as
  robust. It then fails for C against C as well.
* On two CPUs, the `--nosync` writer of `concurrent_writers_readers` can
  fill the 512 MiB map while a reader is preempted. This happens with
  readers of every implementation.
* `-race` is not available on freebsd/arm64.

### OpenBSD

7.9 on arm64, with Go 1.26 and the system's clang, on 2026-11-02. The root
module passes with and without cgo, and so do the C tests. Later changes
have not run there.

* After a failed write of the last meta page, a plain copy differs from
  that of `mdb_copy` in that page, which no reader uses. C copies its
  memory map, and this port, as rlmdb, reads the file
  (`TestCopyAfterFailedMetaSync`).
* `-race` is not available on openbsd/arm64.

### NetBSD, DragonFly, and the other BSDs on x86-64

Not run. `scripts/bsd-cc-check.sh` builds and vets both modules with cgo
against the headers of each system. It also compares the lock-file layouts
with those of C compiled for it. On macOS, the lock-file tests run the
semaphores and layouts of these systems as far as macOS has them.

To test one, use a VM with Go and the system's `cc`. Run `go test ./...`,
build the C programs with `tests/cmd/build-c-oracles`, and run the `tests`
module.

### Android, illumos, Solaris and iOS

Compile-checked only, by the owner's decision. Nothing has run there. The
lock-file layouts are computed from C's declarations
(`TestLayoutsPerPlatform`).

* `android/arm64`: built without cgo. `shared_cgo.go` has not been compiled
  against bionic, because there is no Android NDK here and zig has no
  bionic. `android/amd64` links only with cgo.
* `illumos/amd64` and `solaris/amd64`: built without cgo. There is no C
  toolchain for them here, so `shared_cgo.go` has not been compiled.
* `ios/arm64` and `ios/amd64`: both modules built with cgo against Xcode's
  SDKs. Without cgo the libraries compile, but Go cannot link programs.

rlmdb tests Android in a Termux container and illumos in an OmniOS VM. The
same would work here.

## Sync with rlmdb `5a2ebd2..e48ebe0`

The commits since the old pin (`9ea2373`, which is `5a2ebd2` in the
restructured history), oldest first:

| rlmdb | what | here |
|---|---|---|
| `760fae9` | vendor the C 0.9.36 and 1.0 sources in `tests/lmdb-c` | the oracle scripts build from them (byte-identical to the old oracle's sources) |
| `ab4c3d1` | workspace at the repository root, vendored C sources in the builds | `tests/internal/coracle`, `scripts/*`, docs: new paths |
| `d97d02a` | docs: paths and commit ids | not applicable |
| `c1caf42` | CI | not applicable |
| `86a4d1b` | NO_LOCK: track read transactions in memory | the port did from the start (rule 2a); compared, see the NoLock row |
| `d3d9239` | NO_LOCK handles of one file share the reader table and writer lock | ported (`registry.go`, `MemLock` shared, new-file set-up under the writer lock; tests) |
| `d039bf9` | 1-byte `MDB_DUPFIXED` items; the interop page audit accepts them | ported: `leaf2Count`, `copyUsed`; gopeer's audit and data set; tests |
| `5015941` | refuse a root split that would overflow the cursor stack (row 36) | ported (`checkRootPush`, `splitPeer`; rlmdb's handbuilt test) |
| `8dcdb22` | `P_LEAF2` free space wraps like C's 16-bit counters (row 37) | ported (`sizeLeft`, `Page.SizeLeft`; the wrap test against `writeops10_ndebug`) |
| `1ade420` | a CursorId names its arena | no change needed: a `Cursor` holds its `*Txn`, the arena is never replaced and keeps its generations (test ported) |
| `ade31f0` | NO_LOCK readers publish the committed txnid before copying the meta page | ported in stage 4 (`noLockSnapshot`); compared again, see the NoLock row |
| `774f8d0` | rlmdb-capi: clear C comparators when an abort closes a handle | no change needed: comparators live in the DBI slot that every close clears (test ported); `lmdb` has no comparator API |
| `e48ebe0` | `LockMap::read_bytes` dead code on Linux | not applicable |

Also from rlmdb's decisions, then not yet a commit on its main: row 38, which
landed in `dc90f21` (next section).

## Sync with rlmdb `e48ebe0..3df6995`

The engine's sync (branch `stage7-sync2`), oldest first. The Windows
commits are the Windows port's (next section), the BSD ones the BSD
port's (`stage7-bsd`).

| rlmdb | what | here |
|---|---|---|
| `9c854c2` | scripts: clippy in the Linux container too | not applicable |
| `e4a5ad9` | FreeBSD, OpenBSD, NetBSD and DragonFly with C's lock primitives (row 39) | BSD port |
| `bfef7e6` | CI and docs for the BSDs | BSD port |
| `12a6731` | the OpenBSD `msync` row is number 39 | ledger numbering only (row 39: BSD port) |
| `ce88ec6` | the shared C-oracle build directory is locked and rebuilt when stale | not applicable: the tests here take built oracles (`RLMDB_DIR`, `RLMDB_BIN`, `LMDB_ORACLE_BIN`) and build none into a shared directory |
| `bf3a0c0` | a failed sync after the meta write is fatal and restores the old txnid; a plain copy never emits a meta newer than its snapshot (row 41) | the port had both since stage 4; compared: a copy whose own meta page does not hold the snapshot no longer fails (ledger); rlmdb's tests ported (`Env.FailNextMetaSync`, `TestMetaWriteFailureIsFatal` with another `NoLock` handle, `TestFailedFullFsyncIsFatal` on macOS, `tests/engine` `TestCopyAfterFailedMetaSync` and `TestPlainCopyHidesANewerMeta` with a real lock file and C's `mdb_copy`) |
| `ee87eb1` | ledger row 40: the robust-mutex repair validates the meta pages | the port does the same (ledger); no change |
| `3811bea` | retry a torn meta copy when the published txnid moved | ported: both reader paths, at most 16 failed copies (`maxTornCopies`; the NoLock path retried without bound, the lock-file path not at all); rlmdb's three tests (`torncopy_test.go`, through `testHookSnapshotMeta`) |
| `dc90f21` | MDB_CURRENT never stores a DUPSORT value on overflow pages; repair files where C did (row 38) | compared with the port's version and aligned (ledger: the check before the spill and touch, mdb_node_add's test, the MDB_MULTIPLE batch going on, the overflow pages freed before the sub-DB root is allocated, the maximum-size check, 16-bit `mp_upper` of a `P_LEAF2` sub-DB root); tests ported (`TestDifferential*CurrentSingleItem` with the `cr` op, `TestSingleItemOnOverflowPages*`, `TestDifferential10DupfixedItemsOverAQuarterPage` with 64 KiB pages, `TestDupsortCurrentReplacesThroughASubDB`); `pagecmp` leaves out 0.9's uninitialised `mp_pad` of ordinary pages (rlmdb's `canonical09`) |
| `9155a5d` | the NO_LOCK snapshot stress test reserves a 1 GiB map | ported together with the test (`TestNoLockReadersPinTheSnapshotTheyRead`), which came with `ade31f0` and was not ported then |
| `2e5101f` | tests and the C page audit no longer assume a little-endian host | mirrored: `pagecmp` reads `mn_lo`/`mn_hi` in host order, the literal `mdb_cmp_cint` loops of both byte orders, the meta tests' field pokes, a byte-swapped magic is MDB_INVALID; the C page audit is rlmdb's (`cpeer check-freelist`, built from its sources). The s390x run found one engine bug here: `Page.OverflowPages` combined `mp_lower`/`mp_upper` as on little-endian hosts |
| `8230c7c` | `scripts/linux-test.sh`: `LINUX_TEST_TARGET` runs the suites cross-built under QEMU | here `LINUX_TEST_PLATFORM=linux/s390x` (image `golang:1.25-trixie`) runs everything under QEMU; `LMDB_TEST_NO_ROBUST_MUTEX` for its `INTEROP_NO_ROBUST_MUTEX` |
| `5773e0a` | nightly big-endian job; byte order documented | the docs (`README.md`, this file, `internal/format/arch_unsupported.go`): tested on s390x under emulation; no CI here |
| `56e5f45` | `diff_current_single_item` does not assume a little-endian host | covered by `pagecmp`'s host-order node fields |
| `0bf0553`, `24571fa`, `bf7d115`, `a933f11` | Windows | Windows port (next section) |
| `44ca757` | the cross route registers the VM's amd64 handler alongside QEMU | mirrored in `scripts/linux-test.sh`: missing handlers (QEMU's, Rosetta) are registered from a privileged holder container, never removed |
| `0092556` | the C cursor and write helpers read their scripts from stdin (FreeBSD `ARG_MAX`) | not applicable: `writeops` already reads stdin here, and the Go tests do not run `cursorops` |
| `1009bbd` | FreeBSD tested in CI | BSD port |
| `63b591c`, `b3ed51e`, `d27e68f`, `03fccb3`, `86563af`, `7dcf511`, `ea1bbdb` | MSVC builds of the C test programs, Windows CI, the mtest seed shim, the C library's DLL, rlmdb-tools' `atoi` and `maxreaders=-1` | Windows port / not applicable (no C API, no mtest, no C-tool clones here) |
| `5d8bc38` | a compacting copy stops when it outgrows its source (row 44) | ported (`copyWriter.limit`; rlmdb's hand-built test, `TestCompactingCopyOfSharedPagesStops`) |
| `3df6995` | interop holds outlast slow scenarios; stale reader and row 42 on Windows | the holds: `tests/lockfile` gives its C peers' `--until-stdin` holds 600 s (`holdSecs`); row 42: Windows port |

## Sync with rlmdb `3df6995..3a52745`

Branch `stage11-rlmdb-sync3`, oldest first. "Already there" means the
test named also passes on the code before this sync; the tests of
"ported" rows fail there.

| rlmdb | what | here |
|---|---|---|
| `bd5d644` | docs: Windows tested in CI with MSVC and MinGW | not applicable (rlmdb's CI) |
| `f679226` | a differential dump mismatch shows where, and if it was a misread | ported: `tests/engine` `dumpDiff`, the second dump, `keepEnv` |
| `9dc16eb` | the Windows toolchain file for `windows-test.sh` is in the repository | ported: `scripts/windows-env.cmd`, the script's header points at it |
| `3a97557` | a leaked nested transaction blocks every ancestor | not applicable as such: Go cannot leak a child that took its parent's state (`mem::forget`), and the end of an ancestor ends its descendants, as in C; already there, tested (`TestActiveDescendantsAtAnyDepth`, `TestFailedDescendantFailsTheCommit`, `lmdb` `TestTxn_Commit_descendants`, from `capi_write.c`) |
| `a91d9f5` | read-only readers pin mti_txnid's snapshot also while it is 0 (row 45) | ported (`takeSnapshot`, `Env.AfterNextMetaWrite`, `tests/engine` `TestReadOnlyReaderSkipsUnpublishedFirstCommit` with C's `mdb_dump` and `mdb_dump10`) |
| `4762f54` | refuse an environment under another name before its lock file | the data file under another name was refused before the lock file already (`register`); ported: the lock file's claim, parked descriptors, the meta descriptor's claim (ledger; `TestEnvUnderAnotherNameIsRefusedBeforeItsLockFile`, `tests/engine` `TestSecondOpenUnderAnotherNameLeavesTheFirstAlone` with C's `mdb_stat -r`) |
| `fe9fd67` | `mdb_del` does not read the data of a non-DUPSORT database | already there, tested (`lmdb` `TestTxn_Del_ignoresVal`) |
| `769f352` | a read cursor searches with the comparators set after it opened | ported (`Cursor.refreshOrders`; `TestComparatorsSetAfterAReadCursorOpened`); `lmdb` has no comparator API, so only the engine's callers see it |
| `54a8645` | `mdb_cmp` and `mdb_dcmp` take the C function from the core | no C API here; the comparators already live in the DBI slot that a reopen restores, tested (`TestComparatorsFollowAReopenedHandle`) |
| `0bfd914` | `mdb_load -N` does not count skipped records toward a batch | not applicable (no `mdb_load` here) |
| `16feee5` | `mdb_cursor_get` checks a failed transaction before its operation | already there, tested (`lmdb` `TestCursor_Get_failedTxn`) |
| `a59627f` | `mdb_env_copyfd` of descriptor -1 is `EBADF` | already there, tested (`lmdb` `TestEnv_CopyFD_badDescriptor`) |
| `2fb635e` | refuse a SysV set at the lock file's key that is not ours (row 46) | ported (`checkReusable`, `sysvHasThird`; `TestSysVCreateRefusesALargerSet`, `TestSysVCreateReusesASetOfTwo`) |
| `7d9054f` | an opener that finds the semaphores removed probes again (row 47) | ported (`lockfile.OpenClaimed`; `lmdb` `TestOpenCloseRace`, which fails within a few dozen opens without it; `TestOpenWithItsSemaphoresRemoved`) |
| `607fc5a` | take the data file's size before mapping it | ported (`sys.MapData` on Unix; on Windows the size was read first already) |
| `7b11099` | refuse 0.9 files of pages below 2 KiB (row 48) | ported (`Layout.MinPageSize`; `TestSmall09PagesAreRefused`; the root-split test and the fuzz seeds at 2 KiB) |
| `cafb356` | `leaf_size` computes the overflow node size without wrapping | already the right value (Go's signed `int`); the order follows rlmdb's; tested (`TestLeafSizeOfAnOverflowNode`) |
| `b405e6a` | `page_merge` adds a depth change of a lying `md_depth` as C does | already the right value (Go's `int16` wraps instead of panicking); tested (`TestMergeWithALyingDepthCommits`) |
| `f4003a3` | no transaction begins on a snapshot without its meta pages (row 49) | ported (`setSnapshot`; `TestSnapshotsWithoutTheirMetaPagesAreRefused`) |
| `0d455ff`, `0c9c238` | walks over branch pages that share children stop; the limit is the snapshot's pages plus the allocations (row 50) | ported (`walk`, `rcursor.step`, `Txn.walkLimit`, `Txn.allocations`, `nextTxnidKey`, `FreePages`; `TestWalksOfAFreeDBWithSharedChildrenStop`, `TestCursorWalksOverSharedChildrenStop`, `TestQueueWalksInAWriteTxnAreNotBoundedByTheFile`); the leaf-step fast path is untouched |
| `270fe7a` | dropping a tree of shared children fails instead of listing pages twice (row 50) | ported (`drop0Walk`, `freelistSave`; `TestDropsOfSharedChildrenStop`) |
| `bb97159` | link `-ldl` only where `dlopen` is a library of its own | already there (`tests/cmd/build-c-oracles` `hasLibdl`) |
| `5f8b5c8` | the shared-children dump test reads the tools' output as text | not applicable (no C-tool clones here) |
| `6329f7f` | the Windows env template says how to put build output and scratch on another drive | ported with `9dc16eb` |
| `c37a067` | the shared C builds are keyed by toolchain too | not applicable (the tests here take built oracles) |
| `c6a6760` | tests that touch files behind an open environment work on OpenBSD | already there in this port's own form (`writeAsCommit`, `sameButFailedMetaPage`); the new tests use it (`writeBehind`) |
| `26c2fc5` | OpenBSD's `getopt` messages and `mdb_stat -r` exit code | not applicable (no C-tool clones here; the tests here do not check `mdb_stat -r`'s exit code) |
| `fd6b00a`, `4e8d5c5` | the mtest programs' `rand()` shim | not applicable (no mtest here) |
| `27b108b` | the interop matrix runs on OpenBSD | rlmdb's harness; the Go peer runs in it as `Peer::External` |
| `fc1d99a` | docs: OpenBSD tested by hand in a VM | not applicable (rlmdb's status; this port's is "Platforms: what was tested") |
| `7de9dfb` | the Windows `maxreaders=-1` load case runs the C tool only | not applicable (no `mdb_load` here) |
| `81cc892`, `0f902b4` | `Peer::External`, the scenario matrix with an external peer | rlmdb's harness; `tests/gopeer` is that peer |
| `a1ec6cc` | ledger rows 51 and 52 | ledger above; row 52 as C (nothing to change) |
| `3a52745` | the C references are the 0.9.37 and 1.0.3 releases | `Env.EngineVersion` (0.9.37, 1.0.3; `Version` stays 0.9.90), the comments and docs that name the reference; `mdb.c` is unchanged, so the line numbers cited hold |

## Sync with rlmdb `3a52745..7c60f17`

Branch `stage19-rlmdb-sync4` (which merged `stage11-rlmdb-sync3`),
oldest first, with the same meaning of "already there" and "ported".

| rlmdb | what | here |
|---|---|---|
| `e584fe9` | `mdb_load` takes only the `maxreaders` value `mdb_dump` writes (row 53) | not applicable (no `mdb_load` here) |
| `d7f23e1` | AGENTS: changes to what is written are opt-in features, never the default | the rule holds here through `AGENTS.md` rule 3 (layout exactness is the default oracle, a divergence needs rlmdb's justification); no opt-in feature exists |
| `3b06072` | refuse `max_dbs` beyond 1,048,576 (row 54), junk `mdb_load` headers (rows 53, 55) | ported for `max_dbs` (`format.MaxDBsLimit`; `lmdb` `SetMaxDBs`, `engine.Open`; `TestSetMaxDBsLimit`, `TestOpenRefusesCountsBeyondTheLimits`); `mdb_load`: not applicable |
| `49bb8bd` | the capability API is gone; the version string reports versions only | not applicable (this port never had the capability API) |
| `d23941a` | rlmdb-capi README: the shipped header's patch level is 37 | not applicable |
| `340b318` | version 0.0.0 | not applicable (`Version` reports 0.9.90, `EngineVersion` the C releases) |
| `ca9598c` | AGENTS: performance is judged on x86-64 Linux first | the same rule holds here (benchmarks lead with real x86-64 Linux) |
| `8d494b6` | `linux-test.sh` runs a 2 GiB container; large interop environments one at a time | already there (`scripts/linux-test.sh`, `AGENTS.md` "2 GB of RAM"); the interop part is rlmdb's harness |
| `ed2377e` | FreeBSD: the harness and the tools know its libc | the harness is rlmdb's (its `killed_writer` scenario expects the recovery on FreeBSD, which the Go peer has had since `7bfc806`); no tools here |
| `2c62301` | interop: `concurrent_writers_readers` runs on a 1 GiB map | rlmdb's harness |
| `4e1856b` | AGENTS: benchmark numbers are relative, in commit messages | the same rule holds here |
| `96f57b1` | `MDB_CURRENT` keeps a sub-DB duplicate where searches find it (row 56) | already there: fixed here first and aligned with rlmdb's fix (`b778cca` before the restructuring of its history) on branch `stage18-current-56` |
| `a9bbd2c` | cite ledger rows as "row nn", never "#nn" | already there (`f4d60c1`), and the comments merged from `stage11-rlmdb-sync3` |
| `25240d2` | copy: the free-DB walk's double-count comment cites row 50 | the comment in `copy.go` cites it |
| `be4f7b0` | a 0.9 data file on Windows is extended under the writer mutex, never cut (row 57) | ported (`Env.extendForMap` in `Open` and `SetMapSize`, `extendUnder`, `sys.ExtendFile`, `sys.MapNeedsFileLength`; `sys.MapData` no longer extends the file; `TestExtendingReadsTheSizeAgainUnderTheLock`, `TestExtendingUnderTheLockNeverCutsACommit` on every system, `TestExtendFile`, Windows `TestExtendFileNeverShortensTheFile`) |
| `9e54d28` | on Windows too, an opener that finds the lock objects gone probes again (row 47) | ported (`attachLocks` on Windows: `ERROR_FILE_NOT_FOUND` is `errLocksRemoved`; `lmdb` `TestOpenCloseRace` builds on Windows) |
| `e1292d1` | the alias-path test skips where the scratch volume has no links | ported (`fileNamesOf` and the late-link case of `TestOpenTwiceWithLockFile` skip a link the volume refuses on every system, not only on Windows; the other link tests already skipped) |
| `f4c708e` | refuse `max_readers` beyond 1,048,576 (row 60) | ported (`format.MaxReadersLimit`; `lmdb` `SetMaxReaders`, `engine.Open`; `TestSetMaxReadersLimit`, `TestOpenRefusesCountsBeyondTheLimits`, `TestLockFileBeyondTheReaderLimit`) |
| `7c60f17` | ledger: row 54 cites `mdb_env_set_maxdbs` at 1.0's line 5231 | not applicable |

## Sync with rlmdb `7c60f17..c263389`

Branch `stage26-rlmdb-sync5`, oldest first, with the same meaning of
"already there" and "ported". The C-API commits build rlmdb's three C
libraries (`librlmdb` and two `liblmdb` stand-ins) and ship LMDB 1.0's
`lmdb.h`; this port has no C API.

| rlmdb | what | here |
|---|---|---|
| `be6cf0e` | `MDB_CURRENT` keeps the cursor's key (row 58) | ported (`currentKeyIfOther`; `TestCurrentWithAnotherKey`; `tests/engine`: the `cw` op, `TestDifferential09CurrentOtherKey`, `TestDifferential10CurrentOtherKey`, the generated scripts send another key as `cw`; `lmdb` `TestCursor_Put_currentKeepsTheKey`); rlmdb's `canonical09` fix: already there (`pagecmp` reads an overflow run as its header and value) |
| `a508e1b` | `mdb_cursor_count` of a cursor after another cursor's put (row 14) | already there, tested (`TestCountAfterAnotherCursorsPut`; `tests/engine` `TestCgoCountAfterAnotherCursorsPut` against C 0.9: C's count stale, the positions C's) |
| `57e1406` | `mdb_put` and `mdb_del` position on the write cursor's stack in DUPSORT trees too | ported (`seeksInPlace` takes a fresh main cursor whose sub-cursor holds no pages; `resetSubInPlace`, `enterDups`, `firstDupReadable`; `readItem` reports a node with duplicates; `TestPositioningInPlaceMatchesTheReadPath`, `TestPositioningInPlaceMatchesTheReadPathWithDuplicates`, also with `MDB_DUPFIXED`, `TestPositioningOnADamagedSubPageMatchesTheReadPath`); same file bytes; interleaved A/B on x86-64 Linux: DUPSORT puts 3 to 4 % faster, the other rows neutral (the commit message has the numbers) |
| `5c323c0` | `mdb_put` and `mdb_del` check the DBI without copying its entry out | already there: `dbiEntry` and `refreshed` work on a `*txnDB` (`mdbPut`, `userDBI`), nothing is copied out of the table |
| `3f09fee` | inline the in-place descent into its two callers | not applicable: a fix to LLVM's code for an out-of-line `Result`; Go's register ABI returns `descend`'s page and error in registers |
| `027e3f7` | a sub-DB record without a root is corrupt when positioning in place | ported with `57e1406` (`enterDups`; `TestASubDBRecordWithoutARootIsCorrupt`, both formats) |
| `1a361a3` | the C writer under pinned snapshots is one bounded transaction | not applicable (rlmdb's `mtest` concurrency tests; no `mtest` here) |
| `555309b` | a move after a failed search sets the sub-cursor up from the node (row 59) | ported (`reenterDups`; `TestMovesAfterAFailedSearch`); rlmdb's cursor differentials against C that accept C's stale walk: not needed here (the write differential moves a cursor whose search failed with `MDB_FIRST` first, and no read differential walks after a failed search) |
| `1a4625b` | the model moves cursors after failed searches (row 59) | ported to `FuzzWriteModel` (`fzPos.missed` replaces `fzPos.lost`) |
| `c6c4fdf` | moves after a failed search against C and rlmdb (row 59) | ported (`tests/engine` `TestCgoMovesAfterAFailedSearch` against C 0.9 through `tests/cgolmdb`; the cases C crashes on against the Go engine only) |
| `7714524` | a fallback format for new environments that ask for none | not applicable: it serves rlmdb's 1.0 stand-in library; here the chain is the request (`SetFormat`), the process default (`SetDefaultFormat`), `RLMDB_DEFAULT_FORMAT` (`LMDBGO_DEFAULT_FORMAT` at that sync), then 0.9, as rlmdb's without a fallback |
| `0e596dd`, `0274572`, `4c0d0d9`, `bfe083a`, `d0dfb7e`, `51e5c78`, `b0f25c4`, `304122c`, `bd3fee0`, `8992e10` | the C libraries, LMDB 1.0's 13 functions, their installation, headers, versions and docs | not applicable (no C API here; `Version` stays 0.9.90) |
| `5baa6ca` | `RoCursor::is_db` and `RwCursor::is_db`, LMDB 1.0's `mdb_cursor_is_db` | already there in the engine with the same meaning (`Cursor.IsDB`); no API in package `lmdb`, as lmdb-go v2 has none |
| `4cfda85` | a new database's record goes where C's `mdb_dbi_open` puts it | already there (`findOrCreateNamedDB`, `f19cfe7`); comments aligned |
| `593ddd2` | a nested transaction's abort keeps the handles of its parent's databases | already there (`Txn.hasView`, `e559ba3`, the same test as `TxnDb::is_live_view` plus the table's generation); rlmdb's tests ported (`TestChildAbortKeepsHandlesAfterTheParentEmptiedTheMainDB`, `TestChildAbortClosesTheHandleOfADatabaseOnlyTheChildHad`, `TestChildAbortClosesTheHandleOfADatabaseDeletedElsewhere`; `tests/engine` `TestCgoChildAbortAfterEmptiedMain` against C 0.9) |
| `c263389` | a main DB out of order, against C 0.9 and C 1.0 | ported: the unsorted-main tests break the order with a comparator changed for one put (`unsortedMain`) and expect the records of its C trace; `tests/engine` `TestCgoSortedMainManyDatabases` (600 databases) against C 0.9 |

## Sync with rlmdb `c263389..bd52132`

Branch `t3/rlmdb-bd52132-sync` and the branches merged into it, oldest
first (merge commits left out), with the same meaning of "already there"
and "ported". Three parts were ported on their own branches, merged into
this one: the lock files and platforms ("lock-file branch": "Platforms"
below), the incremental backups ("incremental branch": "Incremental
backups" below) and the interop peer's and the write differential's
two-phase steps ("gopeer branch": "tests, interop, CI" below); their rows
say so.

| rlmdb | what | here |
|---|---|---|
| `53dac33` | the SysV exclusive opener takes over the set its stale lock file names | lock-file branch |
| `328d805`, `49dc0d6` | two-phase commit | already there ("Two-phase commit" below) |
| `cbc01d4`, `78bd864` | two-phase commit in the write differential and across processes | gopeer branch |
| `efe64c0` | docs: two-phase commit is implemented | not applicable (rlmdb's docs; `lmdb/DEVIATIONS.md` has the port's) |
| `9ff9be3`, `0a1afd3` | rlmdb's C test programs and `install-libs.sh` | not applicable (no C API here) |
| `a3e2d28` | nested transactions refused under `MDB_WRITEMAP`, as C | ported (`beginNested`; `TestNestedTransactionsAreRefusedWithWriteMap`, `lmdb` `TestWriteMapNested`) |
| `d3f42e9` | `MDB_WRITEMAP` through the C API against C 0.9 and C 1.0 | ported as `TestWriteMapLeavesTheSameFiles` and `tests/engine` `TestCgoWriteMapLimits` (against C 0.9 through `tests/cgolmdb`); superseded by "Sync with rlmdb `bd52132..a790e921`: MDB_WRITEMAP" |
| `4b26033` | `MDB_WRITEMAP` for a write open refused on OpenBSD (`ENOTSUP`) | ported (`sys.CheckWriteMap`; `TestWriteMapIsRefusedOnOpenBSD`); removed by "Sync with rlmdb `bd52132..a790e921`: MDB_WRITEMAP" |
| `a4b351c` | docs: `MDB_WRITEMAP` with C's limits | ported (`lmdb/DEVIATIONS.md`, the flag's docs) |
| `719bdf0`, `99a561d`, `e18b157`, `6a80e93`, `ec9e0af`, `06a8f59`, `375e540`, `3ac5df8`, `3a334eb`, `1287231`, `ab25f66`, `b343326`, `87076f7` | rlmdb's scripts, CI, Cargo profile and test scopes | not applicable |
| `836e3e9` | rows 65 and 66: C 1.0's incremental load | incremental branch |
| `eed4cb5` | `MDB_PREVSNAPSHOT`, for both formats | ported (`readHeader`'s previous, `metaByIn`, `endPrevSnapshot`, `register`'s claim; `lmdb` `prevsnapshot_test.go`) |
| `7af058c` | `MDB_PREVSNAPSHOT` against C 1.0 | ported (`tests/lockfile` `TestPrevSnapshotFilesAsC`, `TestPrevSnapshotCWaitsForTheFirstCommit`, `TestPrevSnapshotReadOnlyNextToC`; C 0.9 audits the 0.9 files) |
| `b38ed0e` | the tools' `-v` | not applicable: the commands in `cmd/` keep lmdb-go's options |
| `0b0e5f7`, `a66e203` | the interop `MDB_PREVSNAPSHOT` scenario | gopeer branch (`--prevsnapshot`); after the merge the scenario passes with the Go peer next to the peers that open with the flag, and its steps pass by hand with gopeer opening with it ("tests, interop, CI" below) |
| `53aac47` | docs: `MDB_PREVSNAPSHOT` is implemented | ported (`lmdb.PrevSnapshot`'s docs, `lmdb/DEVIATIONS.md`) |
| `9ce7815` | a handle closing with the exclusive lock publishes the newest txnid (row 70) | ported (`publishNewestAtClose`) |
| `eff18f3` | `MDB_PREVSNAPSHOT` with two-phase commit; no rollback while the flag lasts | ported (`writeMeta` ends the flag; `TestPrevSnapshotPreparedCommitEndsTheFlag`) |
| `b629dcb` | a rollback while the flag lasts is C's, then ends the flag (row 71) | ported (`Rollback`; `TestPrevSnapshotRollbackEndsTheFlag`) |
| `e89a4eb`, `ea7e2cf`, `8c91617`, `5feca14`, `d8672be`, `a6e9b28`, `455730f`, `222dfd5`, `d846177`, `aa4b81b`, `3a14f9b`, `670702e`, `4355c6d`, `bdde3a0`, `d7f478a` | incremental backups and their tests | incremental branch |
| `a6ee0b0`, `42195c4` | the interop scenarios' item counts scale with small pages; `pagesize10.rs` at 16 KiB pages | not applicable (rlmdb's interop harness) |
| `a30b9e5` | a C callback that unwinds aborts | not applicable (no C callbacks here) |
| `b35bbe2`, `d21f053`, `8ac4ff9`, `ecbc020` | READMEs and rlmdb's `AGENTS.md` | not applicable |
| `74817b2` | opt-in features by name, environment variables per environment | ported (`feature.go`, `variables.go`, `sys.SecureGetenv`; `lmdb` `Features`, `Env.EnableFeature`, ...; rlmdb's `feature.rs`, `features.rs`, `default_format.rs` and `capi_features.c` tests); `LMDBGO_DEFAULT_FORMAT` replaced by `RLMDB_DEFAULT_FORMAT` (owner's decision) |
| `aeabf98` | docs: features and variables | ported (`lmdb/DEVIATIONS.md`, the README) |
| `b69e89b` | the cursor differential accepts row 59 one op later | not applicable: rlmdb's random cursor differential against C's `mtest`; row 59 here: `TestMovesAfterAFailedSearch`, `tests/engine` `TestCgoMovesAfterAFailedSearch` |
| `251405c`, `37106c9`, `72a2aaf`, `04b083c` | the feature `split-freelist`, a half-written pair left as it is | ported (see the ledger); rollback of a no-op commit refused (`d4dbc84`'s `rollback.rs`: `TestRollbackSameSnapshot`) |
| `9a9aef5` | `NO_LOCK`: a writer names the file's newest snapshot at its begin | ported (`beginWrite`; `TestNoLockWriterNamesTheNewestSnapshot`) |
| `8d61bc6`, `6852d62`, `394f91b`, `7ab147d`, `67511dd`, `90d95a4`, `d61b31b`, `dd0a89a`, `458d67a`, `adb1b23`, `d56d55b`, `3af7256`, `5d0878e`, `e16da88`, `eab054b`, `70d44ee`, `f8b799b`, `686fe4e`, `c337f0d` | rlmdb's documentation site | not applicable |
| `9ffe9ab` | cargo 1.100's build directory | ported where the tests find rlmdb's binaries (`coracle.InteropBin` looks in both layouts), on this branch and the gopeer branch alike; the merge keeps the latter's (`a39bd24` below) |
| `8aab953`, `5923abb`, `b8ca2cb` | Android | lock-file branch |
| `8530349` | every Apple system | lock-file branch |
| `a9c055d` | illumos and Solaris | lock-file branch |
| `300f36d`, `43125f6` | rlmdb's interop tool time limits, the tools' binary names | not applicable (the tests here run `rtools`, whose name stays) |

## Sync with rlmdb `bd52132..a790e921`: engine fixes, locks, tests

Branch `t3/port-engine-lock-fixes`: rlmdb's engine fixes, the lock-file
fix, the fork fixes, the FreeBSD and oracle rows and the corrected
comments of the range. `MDB_WRITEMAP` (`6ef66562` and its follow-ups,
rows 84 to 86) and the write-cursor stepping and C API safety commits are
other branches'.

| rlmdb | what | here |
|---|---|---|
| `67756bff`, `9ddcc2e9` | an overflow run read from the file must end within the file, unless this transaction or an ancestor wrote it (row 78); the test skipped on Windows | ported (`Txn.checkRun`, `runWrittenOrInFile`, `sys.DataMap.WithinFile`; `TestOverflowRunsPastTheFileEnd`, skipped on Windows as in rlmdb) |
| `725d8426` | a write transaction refuses a mapped page whose header names another page (row 79) | ported (`Txn.mappedPageToWrite`, from `Txn.page` in a write transaction and `pageNotDirtyHere`; `cleanPage` unchecked as rlmdb's `clean_page`; `TestPageHeaderNamesAnotherPage`) |
| `a817bc83` | docs: a page referenced from two places is one more damage that breaks MVCC | ported (`sys.DataMap`'s comment, the one list of these cases here) |
| `b822082c` | the exclusive opener sets up the lock file only if it is empty, starts with the magic (either format) or is zeros as far as the header goes; anything else is `MDB_INVALID`, unchanged (row 80) | ported (`lockfile.mayInitialise` in `setup`, before the file is extended; `lmdb` `TestLockFileThatIsNotOne`, rlmdb's cases for both formats, read-write and read-only, symlinks on Unix; `lmdb/DEVIATIONS.md`) |
| `0ce7b9af` | the incremental load records its meta pages as written when it writes the first, so a failed later write or last sync still publishes the snapshot the file holds; that sync honours `fail_next_meta_sync` | ported (`heldMetas.commit` sets `loaded.metas` before each write and calls `injectedMetaSyncError` after the last sync; `TestIncrFailedSyncAfterTheMetaPagesStillPublishesThem`, which fails without the change) |
| `ed965a9a` | the NoLock handles of a file share the oldest-reader cache (`me_pgoldest`), which a load resets, so another handle's writer does not reuse pages a reader of an older loaded snapshot sees | already there in another form, kept by the owner's decision of 2026-12-11 (found by this port: `beginWrite` bounds the value by the snapshot the writer begins from; the ledger above); rlmdb's test ported (`TestIncrLoadBackToAnOlderSnapshotKeepsItsReadersPages`); it and `TestIncrLoadOfAnOlderHistoryKeepsReadersSafe` fail without the bound |
| `5a10cd09`, `0109eaff`, `6af347ad`, `a092a70b` | a forked child that closes an inherited environment clears only its own reader slots (C's `getpid()` at the close, not the opener's pid) and leaves `mti_txnid` alone with `MDB_PREVSNAPSHOT`; tests and docs of a child that closes and opens again | not applicable: a Go program cannot fork and go on running Go code (the runtime's other threads do not survive `fork`; `syscall.ForkExec`, which `os/exec` uses, makes only raw system calls in the child before `exec`, never this package's code), so the process that closes is always the one that opened, and `Region.Close`'s comparison with the opener's pid is C's `getpid()` there |
| `c9c60e0a` | FreeBSD: the steps in which a process waits to open while a holder with `MDB_PREVSNAPSHOT` closes are skipped (rows 81 and 82, "Ported": C's behaviour kept) | mirrored: `lmdb` `TestPrevSnapshotOthersWaitForTheFirstCommit` runs only its first part on FreeBSD, `tests/lockfile` `TestPrevSnapshotCWaitsForTheFirstCommit` its later parts only on Linux; rows 81 and 82 hold here as in rlmdb (the same libthr mutexes through cgo, no workaround); C behaves the same, so `lmdb/DEVIATIONS.md` does not list them. Not run on FreeBSD here (no VM for this branch) |
| `dba05305` | the C oracles carry a patch on Windows, 0.9 (`patches/0.9/0001`) and 1.0 (`patches/1.0/0004`), for the compacting copy's lost wake-up (row 83: both threads wait on one auto-reset event; `mdb_copy -c` and `cpeer copy --compact` could hang for ever) | the oracles build from rlmdb's tree, where the patches are applied, so `scripts/build-c-oracles.sh`, `scripts/build-c-writeops.sh` and `tests/cmd/build-c-oracles` need no change; `AGENTS.md` describes the 0.9 patch. The port's compacting copy (`copy.go`) has no writer thread, as rlmdb's. No test here skipped or worked around the hang. To be rerun on Windows with the oracles rebuilt from `a790e921` (`WINDOWS_ORACLES=1`): `tests/engine` (the compacting copies against `mdb_copy -c`), `tests/lockfile` and the interop matrix with the Go peer |
| rows 41 and 57 of `KNOWN_C_BUGS.md` (text changed in `6ef66562` and the merges of `t3/implement-writemap`) | both rows now also describe `MDB_WRITEMAP`: a failed meta sync writes the old txnid back through the map (row 41), and C's `ftruncate` to the map size with the flag on Unix, which rlmdb does not port (row 57) | no change on this branch: the rows' decisions without the flag are unchanged and hold here as before (`commit.go`, `Env.extendForMap`); their `MDB_WRITEMAP` parts belong to the `MDB_WRITEMAP` port |
| `4f9fc13d` | CI: the whole test suite on FreeBSD and OpenBSD, weekly; `COMPATIBILITY.md`, `docs/DETAILS.md` | not applicable (rlmdb's CI and docs; no CI here, and the BSD VMs are used by hand) |
| `174b8bdf` | rlmdb-capi's test compares the `EPERM` and `EDEADLK` texts with the system's `strerror` (illumos says "Not owner") | not applicable: no test here compares the text of a system error (`lmdb` `Errno.Error` gives Go's `syscall.Errno` text for codes that are not LMDB's) |
| `d4c789b5` | interop: `ps -ww` on OpenBSD, `s`, `args` and `pargs -l` on illumos for the report of a hung peer | not applicable (rlmdb's interop harness; the tests here report a hung peer by its output and the test's timeout) |
| `9096439e` | rlmdb-capi's misuse test: integer keys of odd sizes on big-endian hosts, the thread-exit case skipped under QEMU (`INTEROP_NO_ROBUST_MUTEX`, which `linux-test.sh` sets) | not applicable: C API tests (the C API safety port is another branch's); `scripts/linux-test.sh` here already sets `LMDB_TEST_NO_ROBUST_MUTEX` under QEMU, and the owner-death tests skip with it |
| `02b1a290` to `70405ffa` (with `c1d08cba`, rlmdb's `AGENTS.md`), `0113592d` | comments rewritten in plain language, context restored | not ported (wording only); the rewrites of the `MDB_WRITEMAP`, write-cursor and C API safety comments are those branches' |
| `a3be356f`, `4a0d810c`, `24a4e054` | comments that the rewrite got wrong or that were out of date | the same wrong facts fixed here: in a write transaction every value `Txn.Get` returns is valid only until the next change, not only one on a dirty page (`txn.go`); a `P_LEAF2` page of a 0.9 file below 2 KiB cannot hold two 511-byte items (`format.Layout.MinPageSize`, `TestSmall09PagesAreRefused`, `lmdb/DEVIATIONS.md`); C 1.0's commit fails after an empty prepare (`tests/engine` `twoPhaseScript`); the shared locks outlive their last user wherever they are mutexes in the lock file, not only on Linux (`tests/lockfile` `mutexesOutliveLastUser`). The others name code that is not ported (rlmdb-capi, the interop harness, the tools, rlmdb's own tests) or were already right here (`seekLast`, the cursors of an ancestor through a nested transaction, `MDB_PREVSNAPSHOT` accepted, row 32 for `MDB_APPENDDUP`) |

## Two-phase commit: rlmdb `328d805`, `49dc0d6` (ahead of the sync point)

LMDB 1.0's two-phase commit, ported before the next sync (the owner chose
the API, `lmdb/DEVIATIONS.md`). rlmdb's later commits for it (`cbc01d4`
the write differential, `78bd864` the interop scenario, `efe64c0` docs,
`9ff9be3` C test programs) came with the oracle at `bd52132` ("Sync with
rlmdb `c263389..bd52132`: tests, interop, CI" below).

| rlmdb | what | here |
|---|---|---|
| `328d805` | `RwTxn::prepare`, `PreparedTxn`, `Environment::rollback`; `write_meta_page` shared by commit and rollback; `WriterState::last_meta` removed; `adopt_txnid` adopts a differing txnid | ported: `Txn.Prepare` (`prepare0` and `writeMeta`, the state flag `txnPrepared`, C's `MDB_TXN_PREPARE`, in `txnBlocked`), `Env.Rollback` (`rollback.go`), `Env.writeMetaPage`, `writerState.lastMeta` removed (a write transaction reads the meta page `mti_txnid` names), `adoptNewestTxnID` takes a differing txnid; `lmdb` `TestPrepare*`, `TestRollback*` (both formats, with and without a lock file, another process's rollback), `tests/lockfile` `TestTwoPhaseWithC` and `TestPreparedProcessKilled` against C 0.9 and C 1.0 |
| `49dc0d6` | `mdb_txn_prepare` and `mdb_env_rollback` in the C API | its behaviour on handles is the model of package `lmdb` (`Txn.Prepare`, `Env.Rollback`): after the prepare every operation, of the transaction and of its cursors (detached, not freed), fails with `MDB_BAD_TXN`, a second prepare with `MDB_TXN_PENDING`; an empty prepare's `Commit` returns nil |

## Sync with rlmdb `c263389..bd52132`: tests, interop, CI

Branch `t3/sync-rlmdb-two-phase-interop`, with the C oracles, `rpeer` and
the interop harness at `bd52132`: the commits of the range that change
tests, the interop harness, CI or documentation, oldest first. The
engine's, MDB_PREVSNAPSHOT's, the incremental dump's, the opt-in
features' and the lock file's commits of the range are in the sections of
their own branches. A merge commit stands for the commits it merged (named
in brackets where there is one).

| rlmdb | what | here |
|---|---|---|
| `cbc01d4` | two-phase commit in the write differential against C 0.9 and C 1.0: `writeops` ops that end the top-level transaction and begin the next (`tc`, `tp`, `ta`, `rb:<delta>`); at every `tp` the file between the phases is the committed one with the meta pages from before | ported: `tests/engine/twophase_test.go` (`twoPhaseScript`, `checkBetween`, `goEndTop`, `driver.endTop`; `TestDifferential09TwoPhaseCommit` on OS-size pages, `TestDifferential10TwoPhaseCommit` at 256 B to 64 KiB pages, each plain, DUPSORT and with Go-side spills); `level` hands the top-level ops to `runRound`, which begins the next transaction. Beyond rlmdb's: the committed files are compared page by page (`pagecmp`) at every `tp` in 0.9 too, and after every `rb` both meta pages are C 1.0's byte for byte, so the page a rollback writes is checked against C, not only against `lmdb` `TestRollbackMetaPage`'s own expectation |
| `78bd864` | interop: the peer commands `prepare` and `rollback`, the `two_phase_commit` scenario for every pair; `external_peer_knows_every_command` asks an external peer for the commands C implements and no others | ported to `tests/gopeer` (`cmdPrepare`, `cmdRollback`, `fillInTxn`, `--abort`; `impl.go`: `hasTwoPhase`, `prepareTxn`, `rollbackEnv`): `--impl port` implements both for both formats; `--impl cgo` (C 0.9) lists them as not implemented and exits 4 with a `NOT-IMPLEMENTED` line, as `cpeer`, so the scenario lets the other peer prepare or skips |
| `efe64c0` | docs: LMDB 1.0's two-phase commit is implemented | not applicable (rlmdb's docs; here `lmdb/DEVIATIONS.md`, "Two-phase commit") |
| `9ff9be3` | the two-phase C test programs after `rlmdb.h` lost LMDB 1.0's declarations | oracle build only: `cpeer.h` declares the two prototypes for `cpeer_capi`, which is not built here; `cpeer` and `cpeer10` build from the same sources as before (`scripts/build-c-oracles.sh`, `tests/cmd/build-c-oracles`) |
| `0a1afd3` | `install-libs.sh`: long prefixes on macOS | not applicable (no C libraries here) |
| `719bdf0` | `linux-test.sh`: the docker context's daemon, an unshared checkout, no core dumps | mirrored in `scripts/linux-test.sh`: `DOCKER_HOST` from the current docker context (Colima), Lima's and Colima's sockets as fallbacks, an error that says so when `/work` or `/rlmdb` arrive empty, `--ulimit core=0` |
| `99a561d` | `windows.yml`: 900 s for a peer command | not applicable (rlmdb's CI); a slow Windows machine running the matrix with the Go peer may need `INTEROP_TIMEOUT_SECS` as there |
| `c8b694b` (`e18b157`) | CI on pushes to main and on pull requests, not both | not applicable (no CI here) |
| `87076f7` | `COMPATIBILITY.md`: Linux x86-64 runs in CI | not applicable (rlmdb's status) |
| `b35bbe2` | a simpler README | not applicable |
| `9d0c167` | test speed: `RLMDB_TEST_SCOPE=platform`, `$RLMDB_TEST_SCRATCH`, the dev profile at opt-level 1, the interop scenarios' item counts scaled below 4 KiB pages, `pagesize10.rs` at 16 KiB, CI jobs; `a30b9e5`, a C API callback that unwinds | not applicable: rlmdb's harness and CI (the matrix with the Go peer runs at rlmdb's default, the full scope); `a30b9e5` is rlmdb-capi's (no C API here) |
| `1563243` (`bdde3a0`) | `incr10`: QEMU's all-or-nothing write in the freed-run test | the incremental backups' (section below) |
| `db48bd8` (`8ac4ff9`) | `AGENTS.md`: write in clear language | not applicable (rlmdb's `AGENTS.md`; this repository has its own) |
| `b672bdf` | `b69e89b`: the random cursor differential takes row 59 one op later; `4355c6d`: the incremental dump test's writer stops on its own | `b69e89b`: not applicable (rlmdb's read-cursor differentials over `mtest` data, which this port does not have; see `555309b` in the previous sync); `4355c6d`: the incremental dump's |
| `c78527b` | the documentation site, the crate documentation, pages on locking, byte order, features and split-freelist | not applicable (rlmdb's docs) |
| `a39bd24` (`9ffe9ab`) | the tests find cargo's outputs in cargo 1.100's build directory | ported: `coracle.InteropBin` also looks in `target/release/build/rlmdb-interop/<hash>/out/bin` (`TestInteropBinInBothLayouts`) |
| `3595728` (`b343326`) | CI: `docker/setup-qemu-action` v4 | not applicable |
| `2459100` (`300f36d`) | a time limit on the tools the interop tests run | rlmdb's harness (`wait_with_output`, `command_output`); nothing in the peer changes |
| `ea508ea` (`43125f6`) | rlmdb-tools: the binaries are named `rlmdb_stat`, `rlmdb_dump`, ... | no change: the tests here run C's tools from the interop build (`mdb_stat`, `mdb_dump`, ..., not renamed), never rlmdb's; `rtools` keeps its name |
| `5553fce` | docs: operations pages, the new tool names | not applicable |
| `bd52132` (`ecbc020`) | `AGENTS.md`: how to write code comments that are easy to read | not applicable (rlmdb's `AGENTS.md`) |

Also on this branch, for rlmdb's `0b0e5f7` (the `prev_snapshot` scenario,
whose engine side is MDB_PREVSNAPSHOT's): gopeer takes `--prevsnapshot`
as the C peers do, a usage error with `--impl cgo` (LMDB 0.9, as `cpeer`)
and `lmdb.PrevSnapshot` for `Env.Open` with `--impl port`, which `Open`
refused (`EINVAL`) on this branch and accepts since the merge into
`t3/rlmdb-bd52132-sync`. The harness does not ask an external peer for
it yet (`Peer::opens_prev_snapshot`), so the scenario runs with the Go
peer only next to a peer that opens the previous snapshot: after the
merge, of the `prev_snapshot` tests (macOS arm64) the 2 of
`external_pairs` and the 6 of `external_pairs10` that pair Go with Rust,
C on Rust or C 1.0 pass, and the 4 that pair Go with Go or C 0.9 skip.
The scenario's steps run by hand with gopeer
opening with `--prevsnapshot` (as the reader, the writer with the flag
and the holder, next to Go, Rust, C 0.9 and C 1.0 on their formats, and
next to Rust and C 1.0 opening with it) pass as well. rlmdb's interop matrix with the Go peer at `bd52132`
(`tests/gopeer/README.md`), on macOS arm64 and Linux arm64 (glibc):
`external_peer` 5, `external_pairs` 175 and `external_pairs10` 245
tests, all passing with `--impl port`; with `--impl cgo` too, the 1.0 ones
skipped and `two_phase_commit` prepared by Rust or skipped.

## Incremental backups: rlmdb `t3/incr-dump` (merged in `d7ffad5`)

LMDB 1.0's `mdb_env_incr_dump`, `mdb_env_incr_dumpfd` and
`mdb_env_incr_loadfd`, ported ahead of the sync to `bd52132` on branch
`t3/lmdb-incremental-backup`. The API is the owner's choice, in the style
of `Copy` and `CopyFD` (`lmdb/DEVIATIONS.md`): `Env.IncrDump(path,
txnid)`, `Env.IncrDumpFD(fd, txnid)`, `Env.IncrLoadFD(fd)`, txnids as
`uintptr`. The branch's other commits (two-phase commit after `328d805`,
`MDB_WRITEMAP`, `MDB_PREVSNAPSHOT`, CI) belong to the rest of that sync;
the incremental-backup commits, oldest first:

| rlmdb | what | here |
|---|---|---|
| `836e3e9` | `KNOWN_C_BUGS.md` rows 65 and 66, C 1.0's incremental load | their decisions ported with `e89a4eb`, `222dfd5` (the ledger above) |
| `e89a4eb` | `Environment::incr_dump`, `incr_dump_to_path`, `incr_load`; `begin_with_meta_pages` shared with the plain copy; `try_lock_writer_state`, `lock_map`, `pinning_readers`, `lock_if_unowned` | ported: `incr.go` (`IncrDumpTo`, `IncrDump`, `IncrDumpFD`, `IncrLoadFrom`, `IncrLoadFD`), `beginWithMetaPages` (`copy.go`, split from `copyPlain`); the exclusivity as `writerMu.TryLock`, the writer lock (`TryLockWriter` without a lock file), `loadGate` and `snapshotPinned` (the ledger above); C's walk itself was replaced by `a6e9b28` |
| `ea7e2cf` | rlmdb-capi: `mdb_env_incr_dump`, `_dumpfd`, `_loadfd`; a descriptor that cannot be one fails at the first write or read | the model of package `lmdb` (`lmdb/incr.go`) and of `IncrDumpFD` and `IncrLoadFD` (`handle`: a duplicate, or the error of `EBADF`, on Windows `ERROR_INVALID_HANDLE`, for -1 and NULL, `sys.InvalidHandle`); `ENOTSUP` for 0.9 before anything is created |
| `8c91617` | rlmdb-tools: `mdb_dump -i`, `mdb_load -i` | not applicable: `cmd/` has no dump or load tool (only `lmdb_copy` and `lmdb_stat`) |
| `5feca14` | interop `incr10.rs` and `tools10.rs` against C 1.0 | ported: `tests/engine/incr10_test.go` (C 1.0 and the Go engine write the source in turns, the dumps against `mdb_dump10 -i` at 256 B, 1 KiB, the OS page size and 64 KiB, chains loaded both ways and audited by C), `tests/lockfile/incr10_test.go` (a C 1.0 reader makes the load fail, a C 1.0 holder reads its result, a C 1.0 writer makes it wait); `tools10.rs`: not applicable (no tools) |
| `d8672be` | docs: incremental backups are implemented | `README.md`, `lmdb/DEVIATIONS.md`, this file |
| `a6e9b28` | the dump holds only the file's own pages (row 72 not ported) | ported (`fileView.walk`, `recordPages`); rlmdb's tests: `TestIncrStaleOverflowPagesAreNotRecords`, `TestIncrEveryPageOfTheSnapshotIsDumped`, and against C `TestIncrC10RestoresTheSourceFromGosDumpOfAFreedRun`, `TestIncrC10RestoresALiveRunC10sDumpStepsOver` |
| `455730f` | rlmdb-tools: `mdb_load -i` always means LMDB 1.0 | not applicable (no tools) |
| `222dfd5` | the load writes each dump's meta pages last, synced (row 65) | ported (`heldMetas`; `TestIncrInterruptedLoadKeepsTheBaseSnapshot`, `TestIncrLongerInterruptedIncrementNeedsTheDumpAgain`, `TestIncrDumpsBackToBackCommitOneByOne`) |
| `d846177` | incremental backups with `MDB_PREVSNAPSHOT`; the load publishes only after writing meta pages | ported: the dump's bound is the transaction's snapshot (the previous one under the flag), the load publishes only when it wrote meta pages and then ends the flag (`publishLoaded`, `endPrevSnapshot`; finished after the merge into `t3/rlmdb-bd52132-sync`, which has the flag); rlmdb's `prev_snapshot_dumps_and_loads` as `TestIncrPrevSnapshotDumpsAndLoads` (with a lock file and NoLock), `a_load_ends_prev_snapshot_for_other_processes` as `tests/lockfile` `TestIncrLoadEndsPrevSnapshotForC10` |
| `aa4b81b`, `670702e` | rlmdb-tools: the errno `mdb_dump -i` reports for a rejected txnid (row 76), C's patch 0001 | not applicable (no tools) |
| `3a14f9b` | incremental backups on Windows: restored files compared by pages, C's Windows load and copies (rows 34, 66, 72, 75) | ported where it applies: `samePages` (zeros past the shorter file), `copy10` makes the base with the Go engine where C's unbuffered copy fails (row 34), `ERROR_NOACCESS` for C's stale run on Windows; run on Windows: not yet (no machine) |
| `d7f478a` | tests: C 1.0's Windows load and `mdb_strerror` patched (0002, 0003) | nothing to port: the oracles come from rlmdb's build; with the patched C, `mdb_load10 -i` takes a pipe on Windows too, as the tests here feed it |
| `bdde3a0` (merge `1563243`) | incr10: QEMU's all-or-nothing write in the freed-run test | ported: `scripts/linux-test.sh` sets `LMDB_TEST_NO_PARTIAL_WRITE` for the QEMU-emulated platforms, and the test expects no stale page in C's dump then, as on Windows |

## Windows: rlmdb's Windows commits (up to `3df6995`)

The Windows port of rlmdb, ported on branch `stage7-windows`; the other
commits of `e48ebe0..3df6995` are the engine sync's. Every Windows
decision is in the file comments of `internal/sys/datamap_windows.go`,
`io_windows.go`, `internal/lockfile/filelock_windows.go`,
`mutex_windows.go` and `locks_windows.go` (rlmdb keeps them in one module
comment, `os/windows.rs`).

| rlmdb | what | here |
|---|---|---|
| `0bf0553` | the OS layer on 64-bit Windows | ported without cgo (`golang.org/x/sys/windows`, ntdll for `NtCreateSection`, `NtMapViewOfSection`, `NtExtendSection`): `sys.MapData` (0.9 extended to the map size and mapped whole, since
`be4f7b0` extended by the engine first, see the sync to `7c60f17`; 1.0 reserved section, `DataMap.CommitPages` where pages are taken from the end of the map, section extended to the file size), `Env.renewShortMap` for read-only maps of the file as it was, the files with C's sharing, `FILE_FLAG_WRITE_THROUGH` meta handle, copy target, file identity, `IsMissing`, registry key of an unresolvable directory; the lock file (`MutexNames`, `MutexHash`, `LockFileEx`, named mutexes, abandoned mutexes as dead owners, no pid locks, `OpenProcess` liveness with `SYNCHRONIZE`, `mr_tid` a `DWORD` at 12, `mti_format` `0x1` and `0x08138002`); rlmdb's Windows unit tests (`*_windows_test.go`) and the Windows layout, computed on every host |
| `24571fa` | rlmdb-capi, tools, tests and interop on Windows | the parts that apply: the C oracles built with MinGW-w64 as interop/build.rs builds them (`tests/cmd/build-c-oracles`), `.exe` names (`coracle.Exe`), `scripts/windows-test.sh`; test expectations that differ on Windows (lock byte not writable through another handle, owner-death tests); rlmdb-capi and rlmdb-tools: not applicable |
| `bf7d115` | CI workflow and docs | docs here (this file, `README.md`, `AGENTS.md`, `lmdb/DEVIATIONS.md`); no CI in this repository |
| `a933f11` | refer to `KNOWN_C_BUGS.md` rows 42 and 43 | the comments cite them |
| `b3ed51e` | interop: argv[0] copies; CI temp directory on the local disk | not applicable (the harness is rlmdb's); run the tests with `TMP` on a local disk, as there |
| `5d8bc38` | a compacting copy stops when it outgrows its source (row 44) | not Windows-specific: the engine sync's |
| `3df6995` | interop holds outlast slow scenarios; stale reader and row 42 on Windows | rlmdb's interop harness (the Go peer runs in it as `Peer::External`, in rlmdb's main since `0f902b4`) |
| `63b591c`, `d27e68f`, `03fccb3`, `86563af`, `7dcf511`, `ea1bbdb` | MSVC builds of the C test programs, the C library's DLL, rlmdb-tools' `atoi` per C runtime | not applicable (no MSVC build here: the oracles are built with MinGW-w64) |

Divergences from rlmdb on Windows (none changes a file):

* The copy target is created without `FILE_FLAG_NO_BUFFERING` (rlmdb sets
  it for pages of at least the OS page size, C always), as the Unix copy
  target is not opened with `O_DIRECT`: it changes no byte of the copy.
* Errors are Go's: the system's error codes as `syscall.Errno` (C:
  `GetLastError()`), and LMDB's own errno values as Go's `syscall`
  constants (`syscall.EINVAL` ...; rlmdb returns the C runtime's numbers),
  which is what lmdb-go v1 returned on Windows (`lmdb/DEVIATIONS.md`).
  `format.Strerror` keeps "Invalid error code" for unknown negative codes
  (rlmdb on Windows: the system's empty message).
* The OS page size is `GetSystemInfo`'s, cached once per process.

## The BSDs: rlmdb's BSD commits (up to `3df6995`)

rlmdb's BSD support, ported on branch `stage7-bsd`. The decisions are in
the file comments of `internal/lockfile/layout.go` (the per-BSD table),
`layout_freebsd.go`, `layout_bsd.go`, `sem.go`, `sysv.go`, `semname.go`
(`SysVKey`) and `internal/sys/sync_freebsd.go`, `sync_bsd.go`,
`sync_dragonfly.go`, `datamap_unix.go` (`Invalidate`).

| rlmdb | what | here |
|---|---|---|
| `e4a5ad9` | FreeBSD, OpenBSD, NetBSD and DragonFly with C's lock primitives (row 39) | ported: FreeBSD's robust mutexes (the cgo pair covers `linux \|\| freebsd`; `layout_freebsd.go`); named semaphores for 0.9 lock files on the other three (macOS's files shared: `sem.go`, `sem_cgo.go`, `-lrt` on NetBSD), NetBSD's 14-character names and 8-byte `dev_t` in the hashed struct (`semNamesV09`, `lockFileID`); the SysV set of 1.0 lock files (`SysVSemaphores`, `sysv.go`, `sysv_cgo.go`, `SysVKey` = rlmdb's `ftok_key`); the last user removes semaphores and the set (`removedByLastUser`); `MDB_FDATASYNC`, `MDB_DSYNC` and `madvise` per BSD; OpenBSD's `MDB_Invalidate` at rlmdb's three call sites (`Txn.invalidateMap`, `sys.DataMap.Invalidate`, widened to whole OS pages: row 39); rlmdb's tests (layouts and lock formats of every platform, names, the SysV protocol on macOS, `ftok` against libc in `tests/lockfile`, `data_map_invalidate`); the C API link lines and the interop lock-line helper: not applicable |
| `bfef7e6` | CI and docs for the BSDs | docs here (this file, `README.md`, `AGENTS.md`, `lmdb/DEVIATIONS.md`); no CI in this repository |
| `12a6731` | the OpenBSD `msync` row is number 39 | the comments cite row 39 |
| `1009bbd` | FreeBSD tested in rlmdb's CI | rlmdb's status; this port is tested on FreeBSD 15.1 and OpenBSD 7.9 arm64 ("Platforms: what was tested") |

Divergences from rlmdb on the BSDs (none changes a file):

* The locks are taken through cgo, as on Linux: a BSD build without cgo
  has `NoLock` only (`shared_nocgo.go`). rlmdb always has them (Rust
  links libc either way).
* The SysV code is built on macOS in cgo builds too (rlmdb: in its test
  builds only), so the Region tests run the BSDs' 1.0 layout, and
  NetBSD's 0.9 layout, against macOS's kernel (`bsd_darwin_test.go`); no
  macOS lock file uses it.
* The SysV flag is read and set with two atomic operations under the
  semaphore, as C does (rlmdb: one swap); only the holder touches it.
* FreeBSD's `fdatasync` is called by its system call number and its
  `O_DSYNC` (`0x01000000`) is a constant here: neither package `syscall`
  nor `golang.org/x/sys/unix` v0.30.0 has them for FreeBSD.
* OpenBSD has no `O_DIRECT` for copies: nothing to do, the copy target is
  never opened with it here ("Design decisions").

## Platforms: rlmdb's lock and platform commits of `c263389..bd52132`

The commits of the sync to `bd52132` that touch `internal/lockfile`,
`internal/sys` and the build constraints, ported on branch
`t3/extend-platform-lock-support`; the engine's are in the sync section
above. "Compile-checked" means built and vetted for that `GOOS`, nothing
run there.

| rlmdb | what | here |
|---|---|---|
| `53dac33` (merged in `ad8b561`) | the SysV exclusive opener takes over the set its stale lock file names (row 46) | ported (`namedSet`, read before the table is reset; `checkReusable` checks the size first, then takes the set the lock file names, then one that passes the owner check, and turns that check's `EPERM` and `EACCES` into `EEXIST`); rlmdb's tests on macOS's SysV semaphores, with `notOwner` playing another account (`TestSysVCreateTakesOverTheSetTheLockFileNames`, `TestSysVCheckReusableRefusesAnUnnamedSetOfAnotherAccount`, `TestSysVNamedSetNeedsATableOfThisFormat`, the named case of `TestSysVCreateRefusesALargerSet`); not run on a BSD |
| `8aab953`, `5923abb`, `b8ca2cb` (merged in `47cc32a`) | Android: plain process-shared mutexes (bionic has no robust ones; C turns `MDB_USE_ROBUST` off), `fsync` for `MDB_FDATASYNC`; bionic's `getopt` in the tools, the system libraries of `librlmdb.a`, Termux tests and CI | ported: `GOOS=android` builds the linux files, so `shared_cgo.go` leaves out `PTHREAD_MUTEX_ROBUST` and `pthread_mutex_consistent` under `__ANDROID__`, and `internal/sys/sync_android.go` (`fsync`) replaces `sync_linux.go`; the layout follows bionic's 40-byte, 4-byte aligned mutex through cgo (version 2: reader mutex at 20, `mti_format` `0x2c1e8002`, computed from C's declarations: `TestLayoutsPerPlatform`, `TestLockDesc`; `TestLayoutsMatchCompiledC` takes `android-arm64` and `android-amd64` probe objects, which no script here builds yet); the tests that need a robust mutex skip there (`robustMutexes` in `region_test.go`, `lmdb/recovery_linux_test.go`). Compile-checked only ("Platforms: what was tested"); the tools, the C library's link line, `termux-test.sh` and CI: not applicable |
| `a9c055d` (merged in `5f60625`) | illumos and Solaris as C builds them: robust process-shared mutexes in the lock file (24 bytes), `pthread_t` an `unsigned int` (`mr_tid` 4 bytes at 12; `READER_TID`, `READER_TID_SIZE` follow `pthread_t`), Solaris's `pwritev`, no `O_DIRECT` for copies on Solaris; the tools, the C library's link line, OmniOS tests and CI | ported: the `solaris` build constraint covers illumos, so `shared_cgo.go` and `shared_nocgo.go` take `solaris` (cgo for the mutexes, `NoLock` only without it, as on Linux), `layout_solaris.go` (`hostPlatform` with a 4-byte `pthread_t`, `ReaderTID` 12, `ReaderTIDSize` 4; `layout_unix.go` is `unix && !solaris`), `internal/sys/sync_solaris.go` (`fdatasync`, `O_DSYNC`, `madvise`); the layouts, computed from C's declarations (`illumos` in `TestLayoutsPerPlatform`, `TestLockDesc`: version 1 reader mutex at 8, txnid at 32, version 2 reader mutex at 24 and `mti_format` `0x2ad72002`, readers at 128 in both; `TestLayoutsMatchCompiledC` takes `illumos-amd64` and `solaris-amd64` probe objects, which no script here builds yet); the robust-mutex tests count illumos and Solaris (`tests/lockfile`, `lmdb` `TestTxn_Commit_wrongThread`); `pwritev` and `O_DIRECT`: nothing to do (the commit gathers a run into one `pwrite` outside Linux, and copies are never opened with `O_DIRECT` here, "Design decisions"). Compile-checked only, without cgo (no illumos or Solaris C toolchain here; "Platforms: what was tested"); the tools, link line, OmniOS VM and CI: not applicable |
| `8530349` (merged in `8d89e84`) | every Apple system built as macOS (`target_vendor = "apple"`: named semaphores, `F_FULLFSYNC`, `F_NOCACHE`); the SysV code of the macOS tests on macOS only (tvOS and watchOS have no `fork`) | Go has `darwin` and `ios` only, and `GOOS=ios` builds the darwin files, so iOS had macOS's locks and syncs already; one check named `darwin`: the `F_FULLFSYNC` after the meta page's `O_DSYNC` write (C's `__APPLE__` in `mdb_env_write_meta`) tested `runtime.GOOS == "darwin"`, false on iOS, now `sys.DSyncNeedsFdatasync` (`darwin` or `ios`). The SysV code stays in iOS builds (the SDK has `semget`; no iOS lock file uses it). Compile-checked: `ios/arm64` and `ios/amd64` vet, build and `go test -c` of both modules with cgo against Xcode's SDKs; without cgo the libraries compile ("Platforms: what was tested") |
| `9f2140d` | rlmdb-capi's README rewritten as a user guide, its details moved to `rlmdb-capi/DETAILS.md`; `os/unix.rs`: one comment's pointer to that file | the comment of rlmdb's `DataMap` has no counterpart here (`sys.DataMap` cites no rlmdb-capi document); this port's pointers to sections that moved follow (`AGENTS.md` sources of truth, `lmdb/DEVIATIONS.md`) |

## Sync with rlmdb `bd52132..a790e921`: write cursors, API safety

Branch `t3/write-cursor-api-safety`: rlmdb's write-cursor steps and the
safety work of its C API, checked against package `lmdb`. The other
commits of the range are ported on other branches (`MDB_WRITEMAP`; the
engine's robustness fixes, oracles and platforms).

Measurements: `tests/bench/wscan_test.go` (`BenchmarkWriteCursor`: one
`Cursor.Get` per iteration, 100 000 keys of 16 bytes with 100-byte
values, or 10 000 keys with 10 duplicates of 32 bytes on sub-pages, as
rlmdb's measurement of `c5f96b69`), Apple M6 (arm64, macOS, 16 KiB
pages), Go 1.25, two test binaries run in turn in one session (8 rounds
of 2 000 000 calls each), medians in ns/op; "after/before" is the port
after over the port before (below 1: faster), "after/v1" the port after
over lmdb-go v1 (`tests/cgolmdb`, below 1: the port is faster). No case
allocates, before or after.

| case | v1 | before | after | after/before | after/v1 |
|---|---|---|---|---|---|
| write txn, `Next` | 27.6 | 52.0 | 23.4 | 0.45 | 0.85 |
| write txn, `Prev` | 27.3 | 51.3 | 23.5 | 0.46 | 0.86 |
| write txn with every leaf dirty, `Next` | 27.8 | 40.4 | 18.7 | 0.46 | 0.67 |
| DUPSORT, write txn, `Next` | 29.6 | 67.7 | 35.5 | 0.52 | 1.20 |
| DUPSORT, write txn, `Prev` | 29.3 | 67.1 | 40.3 | 0.60 | 1.37 |
| DUPSORT, write txn, `NextNoDup` | 32.4 | 75.7 | 40.0 | 0.53 | 1.23 |
| DUPSORT, write txn, `Set` then `NextDup` to the end | 38.4 | 79.0 | 47.0 | 0.59 | 1.22 |
| read txn, `Next` | 27.6 | 13.0 | 12.7 | 0.98 | 0.46 |
| DUPSORT, read txn, `Next` | 30.0 | 22.0 | 22.3 | 1.01 | 0.74 |

| rlmdb | what | here |
|---|---|---|
| `9c6e2d30` | a write cursor's `MDB_NEXT`, `MDB_PREV` and their `_DUP` / `_NODUP` forms step within its leaf on its own state, without building read cursors for the whole stack and storing them back | the port had the cost (above: "before"); ported: `Txn.stepInPlace` (`wcursor.go`), `stepOnPage` and `neighbourOnPage` (`cursor.go`; `itemInLeaf` takes the cursor's flags and key size instead of the read cursor), tried first by `writeCursorGet`; the general path is `writeCursorGetGeneral`. rlmdb's test: `TestStepsInPlaceMatchTheGeneralPath` (`wcursor_step_test.go`: mixed sequences, two cursors in the same state, one through each path, every result and the whole cursor state compared, both formats, 512-byte to 16 KiB pages, nested transactions, spilled pages; mistakes injected in each branch make it fail); `TestCursorStress` with `LMDB_TEST_STRESS=1` passes |
| `c5f96b69` | the same in trees with duplicates: the sub-cursor's step on its page, the main cursor's to a neighbour with a single data item | ported (`stepInPlace`'s DUPSORT part); the test's trees with duplicates, fixed-size and integer duplicates |
| `84bcf7cd` | the same onto a neighbour whose duplicates are on a sub-page | ported (`enterSubpage`; `subpageDB` and `dupOrder` taken out of `xcursorInit1`, which uses them) |
| `95139ab7` | `mdb_cursor_get` in a read transaction: `MDB_NEXT` and `MDB_PREV` straight to the step within the page | the port's read `Cursor.Get` had this for `Next` only; `Prev` added, for cursors without duplicates only (`!c.hasX`: `stepInLeaf` leaves those to the general path, and testing them first made a DUPSORT `Prev` 4.6% slower). Read txn, ns/op before -> after (12 rounds of 3 000 000 calls, interleaved): `Prev` 14.95 -> 12.46 (0.83), `Next` 12.77 -> 12.66, DUPSORT `Next` 22.30 -> 21.37, DUPSORT `Prev` 21.92 -> 21.90, DUPSORT `Set` + `NextDup` 27.44 -> 27.46 |
| `ca9e4183` | `mdb_cursor_get` on a write cursor asks whether it was positioned only for `MDB_PREV_MULTIPLE` | not applicable: package `lmdb`'s `Cursor.Get` asks nothing of the cursor before the operation |
| `b6e2a4f9` | comments of the above in plain language | taken over in the comments of the ported functions |
| `de5cb947` | C API: `EDEADLK` for a second write transaction on a thread that has one of the handle open; `EPERM` from `mdb_txn_commit` / `mdb_txn_prepare` on another thread than the one that began a top-level write transaction, where the writer lock belongs to a thread (robust mutex, Windows mutex) | the port waited for ever (`writerMu`; C and v1 too); ported in the engine (`thread.go`): `beginWrite` pins the goroutine to its thread for the transaction, also under `NoLock` (`pinWriter`), records the thread (with a lock file `lockfile.Region.ThreadToken`, new: `pthread_self` through the lock's cgo calls, Windows `GetCurrentThreadId`; without one `sys.ThreadID`, new: `gettid`, `thr_self`, `_lwp_self`, `lwp_gettid`, `thread_selfid`, `GetCurrentThreadId`, none on OpenBSD, illumos, Solaris, where the checks of `NoLock` handles are off) and refuses a second begin on it with `EDEADLK`; `Prepare` on another thread returns `ErrOtherThread` and changes nothing; where `lockfile.Region.WriterBelongsToThread` (new) says so. Tests: `TestSecondWriteTxnOnOneThreadIsEDEADLK`, `TestEndOnAnotherThread` (a thread-owned stand-in for the lock region), `lmdb` `TestEnv_BeginTxn_secondOnThread`, `TestTxn_Prepare_wrongThread`, the misuse case `txn-rw-open/BeginTxn-write`. Cost: one thread name per write transaction (one more at `Commit` where the lock belongs to a thread) and the pin; the end reads none (a thread-owned lock's failed unlock says it ran elsewhere). `lmdb` `BenchmarkTxn_commit` (an empty `Update`) and `BenchmarkTxn_abort`, interleaved rounds, medians, ns/op, before -> after: Apple M6 (16 rounds) commit 481.1 -> 505.9, abort 504.1 -> 526.4; Linux arm64 glibc in a VM on it commit 170.1 -> 224.8, abort 170.8 -> 203.1. The first version named the thread by `sys.ThreadID` with a lock file too: macOS commit 482.8 -> 598.6 (714.6 with a second read at the end), Linux commit 227 -> 533, abort 226 -> 403; in that VM `gettid` cost about 140 ns and a cgo `pthread_self` about 20 ns (measured by a probe calling each in a loop), hence `ThreadToken` |
| `485e1314` | `mdb_txn_commit` on another thread ends the transaction without committing it; the lock stays with the beginning thread, whose next write transaction gets `EDEADLK` | ported for the commit (`commitWrite`: abort, the unlock fails and the mutex stays held; `ErrOtherThread` wrapped with `ErrWriterUnlock` and the errno; package `lmdb` maps it to `ErrTxnWrongThread` as before). Before, the port committed and returned the error (`lmdb/DEVIATIONS.md`). Not ported: `EDEADLK` for the beginning thread after such an end. rlmdb keeps a counter in thread-local storage; Go has only thread ids, which Linux, FreeBSD and Windows reuse, and a stale id could refuse a later thread for good. The thread's next write transaction takes the mutex as C does (Linux and FreeBSD: it waits for ever); kept so by the owner's decision of 2026-12-15 (kernel thread ids would mostly do, but were judged not worth reading for now). `Abort` on another thread panics and leaves the transaction open (owner, 2026-12-15; rlmdb's C API ends the process; Go's `Abort` has no error to return, and aborting would leave the mutex held without a word) |
| `eec91392` | the thread check on the right systems: every Apple system is a semaphore, Android's mutex is not robust | ported (`writerBelongsToThread`: pthread mutexes except on Android, Windows mutexes); illumos and Solaris have a robust mutex and are checked through the lock file's `pthread_self` (`ThreadToken`); compile-checked only there |
| `9f032fc1` | C API: a reset detaches the read transaction's cursors; they return `EINVAL` until `mdb_cursor_renew`, also after `mdb_txn_renew` (before: `MDB_BAD_TXN`, and after the renew they started over) | package `lmdb` detaches them at the reset already (`CursorList.DetachAll`); rlmdb's race was there too: `Cursor.Renew` onto another transaction read the old transaction's list while another goroutine used it (`TestCursor_Renew_detachedFromResetTxn` under `-race`). Fixed: `Cursor.Renew` of a detached cursor does not touch the old list. Results as rlmdb's (owner, 2026-12-15: the port follows rlmdb unless there is a good reason, and argues a change in rlmdb first): `EINVAL` until `Cursor.Renew`, also after `Txn.Renew`, `Cursor.Txn` nil meanwhile (`lmdb/DEVIATIONS.md` "Cursors of a reset transaction"); cursors of a prepared transaction return `EINVAL` too, as rlmdb's C API, where they returned `BadTxn` |
| `0f5cc25a` | C API: `EINVAL` for a parent transaction of another environment | the port began the child (the engine's on the parent's environment, package `lmdb`'s handle on the other one); ported (`beginTxn`): `EINVAL`; `TestEnv_BeginTxn_parentOfOtherEnv`, the misuse case `txn-rw-open/BeginTxn-other-env` (v1 not run: C mixes the environments' limits and state) |
| `3fc5dd4a`, `d9a04826` | C API: a transaction stays borrowed while `mdb_txn_commit` commits it; the abort message names both causes | not applicable: lmdb-go has no comparison callbacks into which a program could re-enter, and no handle borrowing |
| `0bd4d981` | C API: value sizes checked before a slice is built over them | not applicable: Go slices carry their length. The refusals it checks match: an empty key, a key above the maximum key size, a value of 4 GiB or more (`BadValSize`), a `DupFixed` value of another size (`BadValSize`), an `IntegerKey` key of another size (accepted, only its bytes read) |
| `fc155527` | C API docs: `fork()`, shared read transactions, re-entering callbacks | not applicable: Go programs cannot use an environment after `fork()` (the runtime offers only `fork` + `exec`); read transactions shared by goroutines are lmdb-go's documented case (`View`); no callbacks |
| `a587e2b8` | the C API misuse cases of rlmdb's safety review | the cases that exist in Go's API are in `tests/misuse` (handles after their end or reset, already there; a second write transaction on a thread, a parent of another environment: added) and the tests above; NULL handles and arguments, `MDB_val` sizes, comparison callbacks and C threads have no Go counterpart |
| `f8072123` | C API tests under AddressSanitizer and ThreadSanitizer | not applicable (no C code here but the locks); the race detector runs the Go tests (`-race`) |
| `c87d898e`, `8b544e18`, `d12fec49`, `4f045439` | docs: what C API mistakes do | the port's counterpart is `lmdb/DEVIATIONS.md` ("Write transactions and threads", "Cursors of a reset transaction", "A parent of another environment") |

## Sync with rlmdb `bd52132..a790e921`: MDB_WRITEMAP

Branch `t3/writemap-support`: the `MDB_WRITEMAP` part of that range
(rlmdb's other commits there are ported on other branches). "Ported"
means as in the sections above. The rows `d3f42e9` and `4b26033` of the
previous sync are superseded: the files are no longer those written
without the flag (`TestWriteMapLeavesTheSameFiles` became
`TestWriteMapWorkload` and the lock-step differentials below), and
OpenBSD no longer refuses the flag (`sys.CheckWriteMap` and its test are
gone).

| rlmdb | what | here |
|---|---|---|
| `6ef6656` | `MDB_WRITEMAP` implemented: a write transaction's dirty pages are pages of a writable map, the meta page is written through it (its fields, a fence, then `mm_txnid`), both synced with `msync` (`MDB_MAPASYNC`: `MS_ASYNC`); the data file extended to the map size, never shortened (row 57); a 0.9 environment spills the pages that became dirty last, a 1.0 one never spills; a failed meta page sync puts the old page back and is fatal (row 41); the dirty list refuses overlapping pages and a copy onto its source; OpenBSD's `ENOTSUP` removed, the incremental load syncs the map first there | ported: `sys.DataMap` mapped writable on request (`MapData`'s `writable`: `PROT_WRITE`; on Windows `SECTION_MAP_WRITE` and `PAGE_READWRITE` views, also for the pages `CommitPages` commits in a 1.0 file's reserved view), `WritablePage`, `WriteMeta`, `Overlap`, `Sync` (`msync`, widened to OS pages, `EINTR` retried; Windows `FlushViewOfFile`); `sys.MapNeedsFileLength` with the flag on Unix; the dirty list's map mode (`useMap`, `add`, `initInPlace`, `overlaps`, `pgnosByAge`); `freelist.go`, `spill.go` (age order for 0.9, none for 1.0: `dirtyRoom` unbounded), `commit.go` (`writeMetaMapped`, `storeMetaMapped`, `syncMetaMapped`, the duplicate meta of a two-phase commit, no page writes), `Env.Sync` and `syncPages` (`msync` up to the newest snapshot's last page, as C 1.0 and rlmdb), `IncrLoadFrom` (`sys.MapNeedsInvalidate`); `sys.CheckWriteMap` removed. Tests: `internal/engine/writemap_test.go` (rlmdb `tests/write_map.rs`: `TestWriteMapWorkload` with puts, reserves, deletes and spills in both formats and page sizes, `TestWriteMapFileIsExtendedNeverShortened`, `TestWriteMapReadersKeepTheirSnapshots`, `TestWriteMapFailedMetaSyncIsFatal`, `TestNestedTransactionsAreRefusedWithWriteMap`, `TestWriteMapFlagAsC`), `internal/sys` `TestWritableMapPages` (rlmdb's `map_pages`), `lmdb` `TestAllocsWriteMap` (allocation guards: the same counts as without the flag) |
| `6ef6656` | the same pages as C with the flag, in lock step (`write_differential.rs` `diff_write_map`, `diff10_write_map`), and C and Rust processes writing one environment with it (interop `write_map_writers`) | ported: `tests/engine` `TestDifferential09WriteMap`, `TestDifferential09WriteMapSpill` (a dirty limit of 64: the spills in C 0.9's age order) and `TestDifferential10WriteMap` (1, 4, 16 and 64 KiB pages; `writeops10_ndebug`, row 84) through `writeops`' new environment-flags argument, every round's data files compared and their lengths checked (`checkWriteMapLengths`); `TestCgoWriteMapLimits` also compares the file length with v1 on C 0.9; `tests/lockfile` `TestWriteMapWritersWithC` (C 0.9's `cpeer`, C 1.0's `cpeer10_ndebug` and the Go peer write one environment with the flag in turns, then C checks the free list); the Go peer takes `--writemap` (`tests/gopeer`, `--impl port` and `cgo`), which rlmdb's `write_map_writers` passes to an external peer: its 12 pairs pass with `--impl port` (the 5 of 0.9 with `--impl cgo`, the 1.0 ones skipped). The oracle scripts (`scripts/build-c-oracles.sh`, `scripts/build-c-writeops.sh`, `tests/cmd/build-c-oracles`) build `cpeer10_ndebug` |
| `ad598ee` | docs: an `MDB_WRITEMAP` page | the port has no docs site: `lmdb/DEVIATIONS.md` ("`WriteMap`") and the README |
| `5b97497` | `MDB_WRITEMAP` comments rewritten in plain language | the facts taken (the C citations, the ledger rows); this port's comments are its own |
| `d535970`, `efa29b3` | `write_map_writers` and `diff10_write_map`: no map-size file on Windows for 1.0 (its reserved view grows with the pages written) | ported: `checkWriteMapLengths` and `TestWriteMapWritersWithC` expect a file at least as long as the map except for 1.0 on Windows |
| `2e837cb`, `5d13c04` | rlmdb-bench `--writemap`, `--baseline-writemap` | ported: `tests/bench` `lmdb-bench -writemap`, `-ab-writemap`, the Go benchmarks' `-lmdb.writemap`, through rlmdb's variable `LMDB_BENCH_WRITEMAP` |

The decisions, row by row (rlmdb `KNOWN_C_BUGS.md`, `COMPATIBILITY.md`,
`rlmdb-capi/DETAILS.md`). `lmdb/DEVIATIONS.md` has those that a caller can
see:

* Row 57: with the flag the data file is extended to the map size under
  the writer mutex (`extendForMap`) and never shortened, where C's
  `ftruncate` in `mdb_env_open` and `mdb_env_set_mapsize` also shortens
  it. On Windows a 1.0 file is not extended (its reserved view commits
  pages as they are written, as without the flag).
* Row 41: a failed sync of the meta page (`msync`, plus `F_FULLFSYNC` on
  macOS) writes the previous meta page back into the map and makes the
  environment fatal, as without the flag.
* Row 84: C 1.0's upstream build (assertions on) aborts with the flag
  at the first commit of a transaction that has loose pages and has not
  read the free DB yet. The port commits it, as C's release builds do; the lock-step
  differential and the cross-process test use C 1.0 built with `NDEBUG`
  (`writeops10_ndebug`, `cpeer10_ndebug`), as rlmdb does.
* Row 85: C 1.0 stores a page size below the OS's as its OS page size and
  aligns the meta page's `msync` to it, so every synced commit fails. The
  port's `msync` starts on an OS page (`sys.DataMap.Sync`), so such
  environments commit (`TestWriteMapWorkload` with 1 KiB pages, synced).
* Row 86: on Windows C 0.9's synchronous commit flushes the view
  (`FlushViewOfFile`) but not the file. The port also calls
  `FlushFileBuffers` after the meta page, as C 1.0 does (C 0.9's
  `mdb_env_sync` already does it after the map, and so does `Env.Sync`).
* `MDB_MAPASYNC` (COMPATIBILITY.md, DETAILS.md): honoured, `MS_ASYNC`
  for commits and `Env.Sync(false)` with the flag; no effect without it.
* DETAILS.md, damage: a write transaction never has two views of one
  page. Should a damaged free list hand it a page or overflow run that
  overlaps one it has, or a copy target that is its source, it fails with
  `MDB_CORRUPTED` (`dirtyList.overlaps`, `sys.Overlap`), where C would
  write both through the same memory.
* New pages taken from the map are zero-filled (and a copied page's gap,
  as without the flag), where C leaves what the map held: bytes nothing
  reads; the differentials compare files as before.
* `Env.Sync` with the flag syncs the map up to the newest snapshot's last
  page (C 1.0 and rlmdb), not the whole map (C 0.9).

Go-specific: the meta page's `mm_txnid` is stored with
`atomic.StoreUint64` on the map (`sys.DataMap.WriteMeta`, an 8-byte
aligned word), a release store after the plain copy of the other fields:
the fence plus store that C (`mdb_env_write_meta`) and rlmdb
(`store_meta_mapped`) use. The pages `WritablePage` hands out are slices
whose capacity ends at the page, so an `append` cannot run into the next
one.

## Sync with rlmdb `a790e921..387a1543`: documents only

Four commits, no source change (the C oracles build from the same code).
Checking the corrected statements found a bug here (`30ccdba4` below).
Row numbers of `KNOWN_C_BUGS.md` stay; its rows are now sections
(`#row-nn` anchors). The section names of `rlmdb-capi/DETAILS.md` this
port cites ("Thread rule", "Transactions and threads") stay.

| rlmdb | What | Here |
|---|---|---|
| `12718d0d` | `KNOWN_C_BUGS.md`: an overview table and one section per row | nothing to port; citations by row number still hold |
| `158b41a8` | `rlmdb-capi/DETAILS.md`: one short section per difference from C | nothing to port |
| `51039f3b` | `COMPATIBILITY.md`: one short section per promise, its tests listed | nothing to port |
| `30ccdba4` | five statements corrected | one did not hold here, now fixed: `Txn.Drop` of the main DB of a 1.0 environment returned `DBIsBusy` only for handles the transaction had used, and dropped the named databases while a handle the transaction had not used was open in the environment (C 1.0 checks every handle open when the transaction began; `namedDBIOpen`, `TestTxn_Drop_mainV10`). The others hold: Solaris and illumos are among the systems whose writer lock belongs to a thread (`writerBelongsToThread`); a 1.0 file on Windows grows with the writes, also with `WriteMap` (`lmdb/DEVIATIONS.md`); the encryption and checksum functions and crypto modules have no API here; lmdb-go has no `mdb_txn_flags` |

## Sync with rlmdb `387a1543..1863dfd5`

| rlmdb | What | Here |
|---|---|---|
| `8078a0cc` | C API: `mdb_env_rollback`, the plain copies and `mdb_env_incr_dump`/`mdb_env_incr_dumpfd` return `EDEADLK` on the thread of an open write transaction of the handle, and create no file; on Windows with a lock file (a recursive mutex) the copy and the dump work as in C, the rollback is refused; the writer thread is forgotten only after the commit has released the lock (compare-and-swap) | the port's own change (`writerOnThisThread`, which this port proposed to rlmdb) now follows rlmdb's: `writerHeldForSnapshot` lets the copy and the dump run on Windows with a lock file, taking neither writer lock again, and the callers that create a file check before they create it (`TestEnv_writerLockOnWriterThread`). The record's lifetime: the port clears `writerThread` after the region's unlock (`unlockWriter`), under `writerMu`, so a later writer cannot record itself before the clear; and no program code runs during a commit here (lmdb-go has no comparison functions), so rlmdb's `cmp_begins_write_txn_during_commit` has no counterpart |
| `047a16a0` | tests: per-run scratch directories, cleaned up | nothing to port (this port's tests use `t.TempDir`) |

## Open items

* The FreeBSD and OpenBSD tests have not been repeated since early
  November 2026.
* The case of a read-only file system, where `OpenLock` returns nil, is
  only tested with a stand-in for the lock file (`registry_test.go`).
* Performance: see `tests/bench/RESULTS.md`.
