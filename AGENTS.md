# Working on this repository

This repository is a fork of `PowerDNS/lmdb-go` (v1, `master`, LMDB 0.9)
with the bundled C library removed. The goal is a Go implementation of
LMDB behind lmdb-go's public API, ported from **rlmdb**, the Rust rewrite
of LMDB, and binary compatible with C LMDB: a C process, a Rust (rlmdb)
process and a Go process must be able to use one environment at the same
time. The package and module names are not decided. The module path
stays `github.com/PowerDNS/lmdb-go` (do not change it: the owner tests the
port as a drop-in `replace` of lmdb-go v1); the package stays
`lmdb`. Do not call the project "pure Go" anywhere (names, docs, commit
messages) until that is established.

This file holds the rules. `internal/engine/PORTING.md` says which rlmdb
commit the port is at, how it maps to rlmdb, and what was tested on each
platform.

## Package layout

* `internal/format`: pages, nodes, meta pages and database records of both
  formats, constants, comparators, ID lists. From rlmdb's `format/`
  (without the lock file), `consts.rs`, `flags.rs`, `cmp.rs`, `idl.rs`.
* `internal/lockfile`: the lock file. Its layouts per platform, how it is
  opened, the record locks, the reader table, and the locks shared with C.
  From rlmdb's `format/lockfile.rs`, `os/shared_lock.rs`, `core/reader.rs`
  and the lock-file parts of `os/unix.rs` and `os/windows.rs`.
* `internal/sys`: the memory map, file I/O, syncs, page size. From
  rlmdb's `os/`.
* `internal/engine`: environments, transactions, cursors, the B-tree, the
  free list, commits and copies. From rlmdb's `core/`. It uses the lock
  file only through the interface `LockRegion` (`lockregion.go`).
* `lmdb`: the public API of lmdb-go, on top of `internal/engine`. It
  behaves as rlmdb's C API (`rlmdb-capi`).
* `lmdbscan`, `exp/lmdbsync`, `cmd/`, `exp/cmd/`: from lmdb-go.
* `tests/`: a nested module that may use cgo. Everything that compares
  with C: `tests/engine` (file contents), `tests/lockfile` (C and Go
  processes on one environment), `tests/misuse` (handles used after they
  ended, next to lmdb-go v1), `tests/bench` (benchmarks), `tests/gopeer`
  (the Go peer for rlmdb's interop tests) and `tests/cgolmdb` (the pinned
  copy of lmdb-go).

Names follow rlmdb's concepts in Go style (`numKeys`, `childPgno`), with
the C name in the doc comment.

## Following rlmdb

* New features and improvements land in rlmdb first and are then ported
  here.
* rlmdb sets the behaviour, not the structure of the code. Stay close to
  its structure where that costs nothing, since it makes porting easier.
  Write idiomatic Go where Go is better served, and note larger
  differences in `internal/engine/PORTING.md`.
* `internal/engine/PORTING.md` records the rlmdb commit the port is synced
  to. For each sync it lists the commits that were ported, skipped (with
  the reason) or replaced by a Go solution.
* Report bugs found here that rlmdb also has to the rlmdb side.

## Sources of truth

* **rlmdb**, a checkout pinned at the commit `internal/engine/PORTING.md`
  names (`$RLMDB_DIR`; its repository root is the Cargo workspace). Where
  it is on this machine is in `AGENTS.local.md` (git-ignored; ask the
  coordinator if it is missing). Read-only for you: do not
  commit there, do not edit sources there. Building in it is fine (its
  `target/` is already built in release mode, see below). Its documents are
  the specification of behaviour:
  * `DESIGN.md`: on-disk and lock-file format, architecture.
  * `COMPATIBILITY.md`: the compatibility contract and which test checks it.
  * `KNOWN_C_BUGS.md`: C bugs rlmdb does not port (and the few it does).
    The Go port follows rlmdb's decisions, row by row.
  * `DUAL_FORMAT.md`: the LMDB 1.0 data file and lock file.
  * `rlmdb-capi/README.md` (a user guide) and `rlmdb-capi/DETAILS.md`: C
    API argument checks, error codes, deviations. lmdb-go is a thin
    binding of the C API, so this is the closest model for how the Go API
    must behave.
  * `AGENTS.md`: rlmdb's rules. Its sections 1 (binary compatibility),
    2 (do not port C bugs, track them) and 8 (C is the oracle) apply here
    unchanged; translate "Rust" to "Go".
* **Behaviour is rlmdb's (owner's rule).** Where the port can behave like
  rlmdb (its C API, which lmdb-go binds, and its engine), it does, unless
  there is a good reason not to; lmdb-go v1 doing it otherwise is not
  one by itself. If the port should behave differently, first make the
  case for changing rlmdb to the owner. Record every remaining difference
  from rlmdb, with its reason, in `lmdb/DEVIATIONS.md`.
* **The feature set is rlmdb's**: both data formats (LMDB 0.9 and 1.0),
  everything rlmdb implements, nothing rlmdb lacks (no `MDB_WRITEMAP`
  unless rlmdb has it; accept and ignore the flags rlmdb ignores).
* **The public API is lmdb-go's** (`git show upstream/master:lmdb/<file>`
  for the original cgo sources, and `upstream/master`'s tests). Same
  package names, types, method sets, signatures, error values
  (`*OpError`, `Errno`, `IsNotFound`, ...), flag constants, doc comments
  where they still hold. Existing lmdb-go users must be able to switch by
  changing an import path. For the 1.0 format, take the API of lmdb-go v2
  (`git show upstream/v2-dual-lmdb-versions:lmdb/env.go`, `sniff.go`,
  `version.go`): `Format`, `V09`, `V10`, `Env.SetFormat`, `Env.Format`,
  `SniffFormat`, `ErrFormatConflict`, the `LMDB_DEFAULT_FORMAT`-style
  default (use rlmdb's `RLMDB_DEFAULT_FORMAT` semantics, experimental).
* **C is the oracle.** C LMDB 0.9.37 and 1.0.3, whose
  sources rlmdb vendors (`tests/lmdb-c/0.9`, `tests/lmdb-c/1.0`), with
  the patches in `tests/lmdb-c/patches/0.9` and `patches/1.0` applied in
  the tree (both: the compacting copy's lost wake-up on Windows, rlmdb's
  KNOWN_C_BUGS.md row 83; 1.0.3 also `mdb_dump -i`'s stale errno,
  `mdb_strerror`'s buffer and the end of a pipe in the incremental load
  on Windows, rows 76, 75 and 66), are built by rlmdb's interop crate; the binaries are in
  `$RLMDB_DIR/target/release/build/rlmdb-interop-*/out/bin/` (cargo 1.100
  and later: `build/rlmdb-interop/<hash>/out/bin/`) (`cpeer`,
  `cpeer10`, `writeops`, `writeops10`, `writeops10_ndebug`, `mdb_stat`,
  `mdb_dump`, `mdb_load`, `mdb_copy`, their `*10` versions, `layout_dump`,
  `mtest*`), plus `rpeer` and `rtools` in `$RLMDB_DIR/target/release/`.
  These are binaries of the host's architecture; for Linux build them in
  the container from the same sources (`scripts/build-c-oracles.sh`,
  `scripts/build-c-writeops.sh`; see "Testing"). lmdb-go v1 itself
  (`github.com/PowerDNS/lmdb-go v1.9.4`, cgo) is the API oracle, and its
  Go code in the pinned reference `tests/cgolmdb` (on C 0.9.36 plus
  ITS#10615, ITS#10642 and ITS#10643, the same code as 0.9.37 and as the
  oracles' C 0.9; the released v1.9.4 bundles C 0.9.35) is the benchmark
  baseline.

## Hard rules

1. **cgo only for the shared locks.** The writer and reader-table locks
   are libc objects (Linux, FreeBSD, illumos, Solaris: process-shared
   robust `pthread_mutex_t`s inside the lock file, on Android the same
   mutexes without robustness, as C there; macOS and iOS: POSIX named
   semaphores; OpenBSD, NetBSD, DragonFly: POSIX named semaphores for 0.9
   lock files, a SysV semaphore set for 1.0 ones), taken and released
   through libc, which keeps interop exact on glibc, musl, bionic, macOS,
   the BSDs, illumos and Solaris. They
   live in `internal/lockfile`, selected by the standard `cgo` build
   constraint only (no extra build tags):
   * Linux, FreeBSD, illumos and Solaris (and Android, which builds the
     linux files; the `solaris` constraint covers illumos): cgo, in one
     small file pair (`shared_cgo.go` / `shared_nocgo.go`:
     `//go:build (linux || freebsd || solaris) && cgo` / `!cgo`; Android's
     difference is C's `#ifdef __ANDROID__` inside it).
     The size of `pthread_mutex_t` (which moves the reader table) comes
     from cgo, not from a table. Built with `CGO_ENABLED=0`, the library
     compiles and works with `NoLock` (C's `MDB_NOLOCK`: no lock file at
     all); `Env.Open` without `NoLock` returns a clear error saying that
     shared locking on these systems and the BSDs needs a cgo build.
   * OpenBSD, NetBSD, DragonFly: cgo for the named semaphores (`sem.go`,
     `sem_cgo.go`) and the SysV set (`sysv.go`, `sysv_cgo.go`); without
     cgo, `NoLock` only (`shared_nocgo.go`), as on Linux.
   * macOS (and iOS, which builds the darwin files): `sem.go` on one
     small set of semaphore calls with two
     implementations, cgo in a cgo build (`sem_cgo.go`, the
     default) and libSystem stubs in a build without cgo
     (`sem_libsystem_darwin.go` and its `.s` trampolines: the
     `golang.org/x/sys/unix` mechanism, `//go:cgo_import_dynamic` plus
     `//go:linkname` to `syscall.syscall` / `syscall.syscall6`). macOS
     builds therefore share locks with C with and without cgo, and
     cross-compile to macOS without a C toolchain. Both implementations
     must pass the same tests (`sem_darwin_test.go`, and `tests/lockfile`
     against C): run them once normally and once with `CGO_ENABLED=0`.
     Keep the cgo path: should a Go release break that linkname (a link
     error in `CGO_ENABLED=0` macOS builds), cgo builds are unaffected. No
     other runtime linkname, and no third-party package (purego) for this.
   * Windows: no cgo at all. The locks are named kernel mutexes, as in C
     LMDB there, and they, the `LockFileEx` locks and the maps go through
     `golang.org/x/sys/windows` (and ntdll for the section calls C 1.0
     makes); the `*_windows.go` files of `internal/sys` and
     `internal/lockfile` list every Windows decision.

   Everything else (B-tree, mmap, file I/O, fsync, `fcntl` record locks)
   is Go using `syscall` / `golang.org/x/sys/unix` (`x/sys/windows` on
   Windows), without cgo. No cgo or
   semaphore call on the read path: reader slots the process already owns
   are reused without the reader mutex, as rlmdb does.
   The cgo reference lives in exactly one place: the nested module
   `tests/` (`module github.com/PowerDNS/lmdb-go/tests`, `replace`s the
   parent with `../`). Its package `tests/cgolmdb` is a pinned copy of
   the `lmdb` package of lmdb-go at `e5af975` (v1.9.4's Go code, C LMDB
   0.9.36 plus ITS#10615, ITS#10642 and ITS#10643), generated by
   `scripts/update-cgolmdb.sh` (never edit it). Code there imports both
   `github.com/PowerDNS/lmdb-go/lmdb` (the port) and
   `cgolmdb "github.com/PowerDNS/lmdb-go/tests/cgolmdb"` and runs them
   side by side in one binary. Benchmarks, comparison tests, the Go
   interop peer and any cgo test helper go in that module, not in extra
   `go.mod` files or mod-file switches. One process cannot have the same
   environment open through both implementations (LMDB's file locks are
   per process, in C and in the port); tests that need that run a second
   process, normally the test binary itself (`exec.Command(os.Args[0])`).
2. **Interoperability with C locking is an absolute must**: C, rlmdb and
   Go processes exclude each other as writers, see each other's readers,
   and recover from a holder that died (Linux `EOWNERDEAD`, Windows
   `WAIT_ABANDONED`), exactly as C processes do among themselves. On macOS
   the semaphore names, and on Windows the mutex names, are stored in the
   lock file (0.9) or derived from data stored there (1.0): read them,
   never recompute what C reads (rlmdb `AGENTS.md` §1). Both
   lock-file versions as rlmdb implements them. A write transaction holds
   the writer mutex on one OS thread (`runtime.LockOSThread`), as lmdb-go
   requires today.
2a. **`NoLock` only removes the external (cross-process) locking.**
   Within the process everything stays safe: write transactions are
   serialised by an in-process writer lock, and readers are tracked in
   an in-memory reader table, which the writer consults exactly as it
   consults the lock file's table otherwise, so pages a live reader can
   still see are never reused. Several `NoLock` handles (`Env`s) of one
   data file in a process share that table and writer lock (as rlmdb, keyed
   by device and inode), so it covers the whole process; a second open of
   a data file that a handle with a lock file has open, or a lock-file
   open next to `NoLock` handles, is refused (`EBUSY`, as rlmdb).
   Nothing on disk changes (no lock file is created, as in C). This is a
   deliberate deviation from C, where `MDB_NOLOCK` leaves both to the
   caller; it is recorded in the ledger. Cross-process concurrency under
   `NoLock` remains the caller's job.
3. Binary compatibility invariants of rlmdb `AGENTS.md` §1 hold: data
   files, lock files, free list, reader slots, meta protocol, sort order.
   Layout exactness against C is the default test oracle (a Go writer
   leaves the same file bytes as C and rlmdb); a deliberate divergence
   needs the same justification and ledger as in rlmdb.
4. Malformed input returns an error, never a panic, hang or out-of-range
   access. Crafted files must not crash the process (except the MVCC
   damage cases rlmdb documents).
5. `unsafe` only where needed: the OS layer (mmap, the cgo lock calls,
   shared memory atomics) and measured hot paths. **Never add new
   `unsafe` code without the owner's approval** (owner), also for a
   measured speed-up: propose it with the numbers and wait. Each use has
   a comment saying why it is sound. Values returned to users are zero-copy slices
   into the map, as in lmdb-go, with the same lifetime caveats.
6. Commit only your own paths, staged explicitly (`git add <paths>`).
   Never `git commit -a`, `git add -A` or `git add .`. Never push; there
   is deliberately no push URL. Do not rewrite history on `main`.
7. Committed text (docs, results, commit messages) must not contain local
   paths (`/Users/...`), usernames, hostnames, exact macOS versions or
   kernel build strings. Hardware specs, "macOS 15", toolchain versions
   and container image names are fine. No bare "#nn" in commit messages,
   docs or comments either (GitHub links it to issue or PR nn): write
   "KNOWN_C_BUGS.md row nn", or "row nn" where the ledger is clear.

8. **History and attribution.** This repository carries lmdb-go's full
   git history (back to 2013: Ferenc Szalai, Bryan Matsuo and all later
   contributors) and its tags. Never rewrite, squash or filter it; branches
   are merged into `main`, not rebased over published history. Keep
   `LICENSE.md` (lmdb-go, BSD), `LICENSE.mdb.md` (OpenLDAP Public License,
   which also covers the engine, a derivative of LMDB through rlmdb), the
   README's credits for the fork's history, and any copyright notices in
   files you replace or port. When porting lmdb-go's own files (the
   public API), keep every existing declaration in place (same file,
   order, signature line and doc comment) and only fill in the bodies, so
   `git blame` survives; put new code in new files or after the existing
   declarations. New docs credit rlmdb and LMDB (Howard Chu,
   Symas) as the sources of the engine. The pinned copy in
   `tests/cgolmdb` keeps the license headers of the C sources.

## Testing

* `go vet ./...`, `gofmt -l` clean, `staticcheck` if available.
* `CGO_ENABLED=0 go build ./...` must pass for the library packages, and
  the `NoLock` tests must pass in that build.
* **Test cost follows risk.** While developing, run the local target
  (the machine you work on; fast, native) and only the other targets a
  change can affect: Linux glibc arm64 for
  anything OS-, layout- or lock-related; musl and x86-64 (emulated) only
  when the change touches libc-dependent code (lock file layouts, the cgo
  lock calls, `internal/sys`, build constraints) or cross-process
  behaviour. A change to the macOS lock calls runs on macOS with and
  without cgo, and, since each architecture has its own trampolines,
  also with `GOARCH=amd64` (Rosetta). Pure engine, API or test changes
  need the local target plus one other platform run at most. The full
  matrix (macOS, glibc arm64, glibc x86-64, musl, `CGO_ENABLED=0`) runs
  once, before a stage or task is declared done.
  Run slow targets in the background while continuing other work rather
  than waiting on them.
* musl is supported: run the Linux tests in Alpine as well
  (`LINUX_TEST_IMAGE=golang:1.25-alpine scripts/linux-test.sh sh -c 'apk
  add -q build-base && go test ./...'`), with C peers built against musl
  for the interop tests. glibc and musl lock files differ on arm64
  (`pthread_mutex_t` is 48 vs 40 bytes); test each against C of the same
  libc.
* Before declaring done, run everything on macOS **and** Linux:
  `scripts/linux-test.sh` runs a command in a Debian golang container
  (arm64 native; `LINUX_TEST_PLATFORM=linux/amd64` for x86-64 under
  emulation, slow but it checks the x86-64 `pthread_mutex_t` layout).
  `RLMDB_DIR=<rlmdb checkout>` mounts rlmdb read-only at `/rlmdb`; build
  the Linux C oracles from its vendored sources into a directory under
  `/tmp` (the container's tmpfs), never into the mounted checkout.
* Windows: `scripts/windows-test.sh` runs a command in a copy of the
  checkout on a Windows machine over ssh, with the toolchain its work
  directory's `env.cmd` names (see its header); with `RLMDB_DIR` and
  `WINDOWS_ORACLES=1` it also builds the C oracles there
  (`tests/cmd/build-c-oracles`, MinGW-w64). Use it only when the
  coordinator says the machine may be used. Without it, cross-check with
  `GOOS=windows GOARCH=amd64` and `arm64` builds, `go vet` and
  `go test -c`.
* The BSDs: an OpenBSD and a FreeBSD arm64 VM may be available (how to
  reach them and their rules are in `AGENTS.local.md`; use them only when
  the coordinator says so); there is no machine for NetBSD and DragonFly.
  `scripts/bsd-cc-check.sh` builds,
  vets and compiles the test binaries of both modules with cgo for each
  BSD (zig for FreeBSD, NetBSD and OpenBSD; a sysroot under `$HOME/sdk`
  for DragonFly; see its header), with `RLMDB_DIR` also the C oracles,
  and checks the lock-file layouts against C's. Run it when a change
  touches the lock files, `internal/sys` or build constraints.
* Android, illumos, Solaris and iOS are compile-checked only (owner):
  `go vet ./...` without cgo for `android/arm64`, `illumos/amd64` and
  `solaris/amd64`, and with cgo against Xcode's iOS SDKs for `ios/arm64`
  and `ios/amd64` (`internal/engine/PORTING.md`, "Platforms: what was tested"). Run them
  when a change touches the lock files, `internal/sys` or build
  constraints.
* Environments for tests and benchmarks live on local file systems only:
  `$TMPDIR` / `t.TempDir()` on macOS, `/tmp` (tmpfs) in the container.
  Never on bind mounts.
* Test scratch directories are per test process.
* Not run by default: `internal/engine`'s `TestCursorStress` (many cursors
  on one tree through splits, merges, nested transactions and spills). Run
  it with `LMDB_TEST_STRESS=1` (or a number of seeds per shape) after
  changes to cursor tracking, splits, merges, spilling or nested
  transactions.
* **2 GB of RAM (owner).** Every test suite, fuzz target (as `FUZZING.md`
  runs it) and benchmark of this repository runs on a machine with 2 GB
  of RAM in total, which also holds the Go toolchain building the tests,
  parallel test binaries, cgo and the C oracles, peer processes, tmpfs
  contents and the page cache. `scripts/linux-test.sh` runs its container
  as such a machine (2 GB without swap, at most 8 CPUs, `/tmp` a tmpfs
  inside the 2 GB), prints the memory peak and fails a run in which the
  OOM killer ended a process. Keep every suite below 1.5 GiB there (its
  processes and `/tmp`; page cache the kernel can reclaim does not
  count), so that 512 MiB stays free for an OS: size test data for it,
  free what a test generated before the next, stream instead of
  materialising, and bound concurrency (goroutines, subprocesses,
  environments open at once) instead of letting it grow with the CPUs;
  under `-race` every allocation costs several times its size. Do not raise
  `LINUX_TEST_MEMORY` to make something pass: a test that needs more
  memory is gated (off by default) and only with the owner's approval.
* Cross-process tests (C and Go processes on one environment at once) are
  required for anything that touches the lock file, reader table, writer
  lock or meta pages.

## Benchmarks

`tests/bench/TECHNIQUES.md` lists the performance techniques in use, those tried and
rejected (with why), and the owner's rules for such work. Read it before
performance work, and add what you tried to it afterwards.

The baseline is the pinned reference `tests/cgolmdb` (lmdb-go v1.9.4's
Go code on C 0.9.36 plus ITS#10615, ITS#10642 and ITS#10643), including
its cgo call overhead. Interleave A/B runs in one session (machines are noisy); never
compare separate runs. Report units (ns/op) and say what a ratio is
(Go/C: below 1 means Go is faster). DUPSORT and sequential-append
performance matter less; do not spend much effort there.

## Allocations (owner)

Allocations are expensive in Go; memory is cheap on the systems this
targets. Therefore:

* Prefer predictable sizes. Slices preallocated with a realistic start
  capacity are fine; arrays are fine where they make sense (a known bound
  such as a cursor stack), and an array field can also be the initial
  backing store of a slice (`s := t.buf[:0]`) that only spills to the
  heap when it outgrows it. Check with `go build -gcflags=-m` that
  hot-path values do not escape.
* Preallocate the buffers you expect to use, and keep them in long-lived
  objects (`Env`, the reusable write `Txn`, cursors) for reuse across
  transactions, as C reuses `me_txn0`. Making `Env` or `Txn` larger by
  tens or hundreds of KiB of preallocated space is fine; do not squeeze
  memory at the cost of allocations.
* Size buffers for modern machines (many cores, GiBs of RAM, 16 KiB
  pages on Apple silicon), not for decades-old hardware.
* Give slices a realistic initial capacity (`make([]T, 0, n)` with `n` what
  a typical transaction needs) instead of letting `append` grow them
  1, 2, 4, 8, ...; reset with `s = s[:0]` to reuse.
* Measure allocations per operation (`-benchmem`, `testing.AllocsPerRun`)
  for every hot path, read and write; the target is zero steady-state
  allocations per operation wherever C has none.
* Allocation counts are guarded by tests that fail on regression: an
  `AllocsPerRun` test per hot path of the public API (read and write:
  View/Get/cursor ops/Renew/Reset, Update with one put, puts, deletes,
  commits, nested txns, big values) with the expected count as a
  constant (the measured value, never a loose margin), and benchmarks
  that report allocs/op. They run in the normal `go test` (skipped under
  `-race`, which changes allocation counts). A change that lowers a count
  lowers the constant in the same commit; raising one needs a reason in
  the commit message.

## Style

Idiomatic, documented Go. Each file starts with a comment saying what it
models and which part of `mdb.c` and of rlmdb it corresponds to. Exported
identifiers have doc comments. Comments say why. Small functions. Where
behaviour must match C exactly, say so and cite the C function.
