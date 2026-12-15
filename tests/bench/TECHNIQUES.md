# Performance: the techniques this port uses, and those it does not

A catalog of what has been tried to make the port fast: what is in use,
what was rejected and why, and what remains. The measurements behind each
entry are in `RESULTS.md` (next to this file), the commit named, or
`internal/engine/PORTING.md` ("Stage 3: performance"). Read this before
performance work, and add to it afterwards: a technique that paid, one that
did not, and one the owner rejected.

## Rules (owner)

* **Measure, interleaved.** A/B runs of two builds in one session
  (`lmdb-bench -ab`, `README.md` here), medians, units, and what a
  ratio means. Never state a cause of a speed difference that was not
  measured. Linux x86-64 matters most.
* **No new `unsafe`** without the owner's approval, also for a measured
  gain (AGENTS.md rule 5): propose it with the numbers and wait.
* **Readable code.** Plain Go patterns only. A gain that needs a clever
  construction (fixed-size array views of pages, extra fallback paths,
  tricks the compiler cannot check) is reported with its numbers, not
  committed.
* **Same behaviour.** Results, errors on damaged input (never a panic),
  and the bytes written stay as they were; a change to the bytes written
  needs the owner's decision (AGENTS.md rule 3).
* **Allocations** follow AGENTS.md "Allocations": zero steady-state
  allocations where C has none, pinned by `lmdb/alloc_test.go`.
* DUPSORT and sequential appends matter less. The thread checks of write
  transactions (about 100 ns each) stay: for speed, use fewer, larger
  write transactions, not tiny ones.

## How to look

* Profile `lmdb-bench` workloads (`-cpuprofile`), then the function.
* Bounds checks the compiler keeps:
  `go build -gcflags='-d=ssa/check_bce/debug=1' ./internal/...`, and the
  assembly (`-gcflags=-S`) for slice masks and register spills.
* A rewritten loop or accessor gets a differential test against a copy of
  the old one on random and damaged input (`TestSearchPageMemnDamaged` in
  `internal/engine/search_test.go`), also under `-race`.
* Byte-exactness against C: the `tests` module's engine differential and
  layout tests, with `RLMDB_DIR`.

## In use

| Technique | Where | Effect (Linux x86-64 unless said) |
|---|---|---|
| **Checks the compiler can prove.** One check written as the compiler needs it (`p < 0 \|\| p > len(b)-2`, `off > len(b)-8`), then slice the region once (`nd := b[off:]`) and read within it; the loop in a function of its own, so its values stay in registers | `searchMemn`, `internal/engine/cursor.go` (`eb6c009`) | bounds checks per probe 5 -> 1; page search 24-27% faster (Apple silicon 7-16%); gets 0.92-0.96, puts 0.97-0.99 end to end |
| **8-byte key prefixes as integers.** In the default (memcmp) order, the first 8 bytes of both keys compared as big-endian `uint64`, `bytes.Compare` only when they are equal | `searchMemn` | puts 0.95-0.99, lookups 0.93 (RESULTS.md, "Linux x86-64 on real hardware") |
| **One search, not two.** Pass the position a search found to the next step instead of searching again; fill a slot in place instead of copying a temporary into it | `dirtyPages.add`, `overlapsAt`, `insertAt`, `occupy` (`416c882`) | one-put commits with `WriteMap` 2-3% in a micro benchmark; noise end to end |
| **Reuse instead of allocate.** One write `Txn` per `Env` with its tables, dirty list, page pool, cursor arena and scratch (C's `me_txn0`); a parent keeps its last child's memory; overflow runs pooled by length | `writerState.txn`, `wstate`, `spareChild` | Update 30 -> 1 allocation; one-put commit 18.5 -> 8.4 us on macOS (RESULTS.md, "Stage 3") |
| **Reader slots kept for reuse.** A read transaction that ends keeps its slot, idle, for the next one: no reader mutex and no cgo call per read transaction | `internal/engine/slotpool.go` | RESULTS.md, "Stage 4" |
| **Copy only the used parts of a touched page** (as `mdb_page_copy`), zeroing the gap | `copyPage`, `internal/engine/pageops.go` | one-put commits -5%, puts -4% |
| **`pwritev` for runs of contiguous pages** on Linux, from an iovec array kept in the transaction | `internal/sys/pagewrite_linux.go` | puts 0.97-0.98 |
| **Write cursors step within the page** (rlmdb's step) | `stepInPlace`, `internal/engine/wcursor.go` | write-cursor `Next` 52 -> 23 ns (v1 27.6) |

## Tried, not kept

| Technique | Why not |
|---|---|
| `unsafe` loads in the page search (`513e989`, reverted in `75f5621`) | owner: no new `unsafe` without approval; the plain version above turned out faster |
| fixed-size array views of pages (`(*[65536]byte)(...)`) to drop the remaining checks | owner: too hacky and fragile; never built |
| branch-free binary search | not equivalent to C's probe sequence on pages that need not be sorted; masking C's step was 15-40% slower |
| page references in the write cursors | built and tested: 1-2% on random writes, 2% slower appends (RESULTS.md, "Not kept: page references") |
| a 4096-entry cache in front of the dirty list's search | 0.99 at n = 1 000 000 |
| copying a touched page whole instead of zeroing its gap | 1.02-1.05 slower, and it changes the gap bytes written |
| positioning the free-list save's cursors on their own stack | 1.00 and 0.99 |
| `slices.Sort` for the free list's sort; `GOAMD64=v3`; `-gcflags=-B` | below the noise of a whole commit |
| reshaping the search loop (smaller loop body) without the provable checks above | 1.5-2.5% on x86-64 (30% on Apple silicon); superseded by the checks above |

## What remains

The write path's gap to C is spread over every step: a one-put commit with
`WriteMap` runs about 30 500 instructions against C's 8 700, no function
above about 10%. On a large database the free-list save takes about half
of a small commit (the same algorithm as C). Both need the restructuring
of how write cursors reach pages (RESULTS.md, "What remains, and why"),
which is beyond a local change. Each write transaction's finalizer costs
about 185 ns, as in lmdb-go v1.
