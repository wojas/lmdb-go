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

Numbers are from Linux x86-64 unless said otherwise. Ratios are new/old
time: below 1 means faster.

### Checks the compiler can prove

Write a bounds check in the form the compiler can use, such as
`p < 0 || p > len(b)-2` or `off > len(b)-8`. Then slice the region once
(`nd := b[off:]`) and read only within that slice. The compiler drops the
bounds checks and slice masks that per-read sub-slices of the page cost.
Putting the loop in a function of its own keeps its few values in
registers.

`searchMemn` in `internal/engine/cursor.go` does this (`eb6c009`). It cut
the bounds checks per probe from 5 to 1. The page search alone became
24-27% faster (7-16% on Apple silicon). End to end, gets went to 0.92-0.96
and puts to 0.97-0.99.

The same pattern in the node accessors of `internal/format/node.go`
(`9ee1eda`): `KeyAndData` and `InlineData` read the node header at fixed
offsets after one length check and slice the data once, and `DataSize`
and `ChildPgno` read `mn_lo | mn_hi << 16` as one native 32-bit word
(C swaps the two fields on big-endian hosts for exactly that; tested on
s390x). Reads went to 0.94-0.97 end to end, scans on macOS to 0.90-0.95.
And in `deleteNode`'s loop over the pointer array, sliced once (`76ad33c`):
166 -> 110 ns per delete, within the noise end to end.

### 8-byte key prefixes as integers

In the default (memcmp) order, the search compares the first 8 bytes of
both keys as big-endian `uint64` values. It calls `bytes.Compare` only
when they are equal or a key is shorter. This is also in `searchMemn`.
Puts went to 0.95-0.99 and in-cache lookups to 0.93 (RESULTS.md, "Linux
x86-64 on real hardware").

### One search, not two

Pass the position a search found to the next step instead of searching
again, and fill a slot in place instead of copying a temporary into it.
`dirtyPages.add` does this with `overlapsAt`, `insertAt` and `occupy`
(`416c882`). One-put commits with `WriteMap` gained 2-3% in a micro
benchmark; end to end it is within the noise.

### Reuse instead of allocate

One write `Txn` per `Env` keeps its tables, dirty list, page pool, cursor
arena and scratch buffers from one transaction to the next, as C reuses
`me_txn0` (`writerState.txn`, `wstate`). A parent keeps its last child's
memory for the next child (`spareChild`), and overflow runs are pooled by
length. An `Update` with one put went from 30 allocations to 1, and a
one-put commit on macOS from 18.5 to 8.4 us (RESULTS.md, "Stage 3").

### Reader slots kept for reuse

A read transaction that ends keeps its reader slot, idle, for the next
one, so a read transaction takes neither the reader mutex nor a cgo call
(`internal/engine/slotpool.go`; RESULTS.md, "Stage 4").

### Copy only the used parts of a page

Touching a page copies its header, pointers and nodes, as C's
`mdb_page_copy` does, and zeroes the free gap between them instead of
copying it (`copyPage`, `internal/engine/pageops.go`). One-put commits
became 5% faster and puts 4%.

### pwritev on Linux

Runs of contiguous pages go to `pwritev(2)` from an iovec array kept in
the transaction (`internal/sys/pagewrite_linux.go`). Puts went to
0.97-0.98.

### Write cursors step within the page

A write cursor's `Next` and `Prev` stay on the page when they can, as
rlmdb's do (`stepInPlace`, `internal/engine/wcursor.go`). A write cursor's
`Next` went from 52 to 23 ns (lmdb-go v1: 27.6).

## Tried, not kept

**`unsafe` loads in the page search** (`513e989`, reverted in `75f5621`).
The owner rejected them: no new `unsafe` without approval. The plain
version above turned out faster anyway.

**Fixed-size array views of pages** (`(*[65536]byte)(...)`), to drop the
remaining checks. The owner found it too hacky and fragile; it was never
built.

**A branch-free binary search.** It is not equivalent to C's probe
sequence on pages that need not be sorted. Masking C's own step instead
was 15-40% slower.

**Page references in the write cursors.** Built and tested, it gained
1-2% on random writes and cost 2% on appends (RESULTS.md, "Not kept: page
references").

**Copying a touched page whole** instead of zeroing its gap was 2-5%
slower, and it would change the gap bytes written.

**Header writes through the node slice in `insertNode`.** Bounds checks
went from 24 to 16, and the function itself got about 9% faster, but puts
were 0.99-1.01 end to end and sequential appends 1.01 in two runs, for a
reason not measured. Kept aside on `t3/measured-bounds-checks-insertnode`.

**Where the compiler cannot help without a clever construction:** the
dirty list's binary search (neither `sort.Search` nor a plain loop drops
its check; only a reslicing form would), and header reads at constant
offsets (the compiler folds `PageHdr - 8 + field` and keeps one check per
use). The hot spot after the page search in random gets is the first load
of each child page's header, a cache miss, not a check.

**Smaller items below the noise of a whole commit:**

* a 4096-entry cache in front of the dirty list's search (0.99 at
  n = 1 000 000);
* positioning the free-list save's cursors on their own stack (1.00 and
  0.99);
* `slices.Sort` for the free list's sort;
* `GOAMD64=v3` builds and `-gcflags=-B`;
* a smaller search loop body without the provable checks (1.5-2.5%, 30% on
  Apple silicon), superseded by the checks above.

## What remains

The write path's gap to C is spread over every step: a one-put commit with
`WriteMap` runs about 30 500 instructions against C's 8 700, no function
above about 10%. On a large database the free-list save takes about half
of a small commit (the same algorithm as C). Both need the restructuring
of how write cursors reach pages (RESULTS.md, "What remains, and why"),
which is beyond a local change. Each write transaction's finalizer costs
about 185 ns, as in lmdb-go v1.
