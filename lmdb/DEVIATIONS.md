# Differences from lmdb-go v1

Package `lmdb` in rlmdb-go has the API of lmdb-go v1. lmdb-go v1 calls the
C LMDB library. rlmdb-go has its own implementation of LMDB, ported from
[rlmdb](https://github.com/wojas/rlmdb). This file lists where the two
behave differently.

Everything not listed here works as in lmdb-go v1.9.4, which contains
C LMDB 0.9.35. The data files and lock files are the same, so programs on
either package can use an environment at the same time.

In this file:

- An error such as `EINVAL` or `NotFound` is an `*OpError` with that code.
  Check for it with `IsErrnoSys`, `IsErrno` or `errors.Is`.
- *Format 0.9* and *format 1.0* are the file formats of LMDB 0.9 and 1.0.
- A link such as [row 57][57] leads to the entry of a C LMDB bug in
  rlmdb's list of them. The entry has the details.

Contents:

- [Before you switch](#before-you-switch)
- [Builds and platforms](#builds-and-platforms)
- [Opening an environment](#opening-an-environment)
- [Environment flags](#environment-flags)
- [Read transactions](#read-transactions)
- [Write transactions and threads](#write-transactions-and-threads)
- [Ending and closing](#ending-and-closing)
- [Database handles](#database-handles)
- [Cursors](#cursors)
- [Writing](#writing)
- [Errors and returned values](#errors-and-returned-values)
- [Damaged files and C bugs](#damaged-files-and-c-bugs)
- [Additions to the API](#additions-to-the-api)
- [For maintainers: differences from rlmdb](#for-maintainers-differences-from-rlmdb)
- [For maintainers: changed tests](#for-maintainers-changed-tests)

## Before you switch

A program that uses lmdb-go v1 correctly needs to know only this:

- rlmdb-go supports [64-bit platforms only](#64-bit-platforms-only).
- On Linux and the BSDs you still [need cgo](#builds-without-cgo), unless
  you open the environment with `NoLock`.

A program that breaks the rules of LMDB may behave differently. Mistakes
that make v1 wait for ever, crash or damage data mostly return an error
here. Examples are [opening an environment
twice](#one-env-per-data-file-in-a-process), an
[`Update` inside an `Update`](#a-second-write-transaction-on-one-thread),
and [using a transaction after it ended](#handles-used-after-they-ended).

## Builds and platforms

### Builds without cgo

lmdb-go v1 always needs cgo. rlmdb-go needs it only for the locks shared
with other processes, and only on some systems:

- **macOS and Windows:** not needed. Everything works without cgo.
- **Linux, Android, the BSDs, illumos and Solaris:** needed to open an
  environment with a lock file. Without cgo, `Env.Open` returns
  `ErrNoSharedLocking` before it touches any file. Environments opened
  with `NoLock` work.

Go turns cgo off when you cross-compile and when it finds no C compiler.
`SharedLockingAvailable` reports whether the program can use lock files.

### 64-bit platforms only

lmdb-go v1 also builds for 32-bit platforms. C LMDB has a different file
format there, which 64-bit programs cannot read. rlmdb-go does not
support it. A build for a 32-bit platform fails with `undefined:
lmdb_requires_a_64_bit_platform`.

### Version numbers

In v1, `Version` and `VersionString` report the version of the C library,
0.9.35. rlmdb-go reports 0.9.90. That is the 0.9 series, with a patch
level above every C release, so that a program can tell them apart.

`VersionString` also lists the optional [features](#features-and-environment-variables)
of the build.

### Windows: error codes

v1 translates the error codes 2, 5, 12, 13, 16, 22 and 28 as if they came
from the C runtime. Windows uses some of these numbers for other errors.
For example, `ERROR_ACCESS_DENIED` (5) becomes `syscall.EIO`.

rlmdb-go returns the Windows code of a system error unchanged. Errors that
LMDB itself returns are still `syscall.EINVAL`, `syscall.EACCES` and so on.

### Windows: length of the data file

A format 0.9 file that is open for writing is as long as its map size, as
in v1. But C LMDB also shortens a file that is longer than the map. This
can cut off data that another process has committed, or make `Open` fail
([row 57][57]). rlmdb-go never shortens the file.

### Windows: `ReaderCheck`

`ReaderCheck` clears the slots of a process that has exited, also while
some program still holds a handle to that process. C LMDB waits until the
last handle is closed ([row 42][42]).

### OpenBSD: reads after writes

On OpenBSD, a program must refresh its memory map after it writes to the
file. rlmdb-go always does. C LMDB 0.9.35, the version in lmdb-go v1.9.4,
does not, so v1 can read old data there. C LMDB 0.9.37 does it, but not
for pages smaller than those of the system ([row 39][39]).

If you share an environment with a C program on OpenBSD, that program
needs LMDB 0.9.37 or 1.0.3, or later. After a write by an older version,
all processes that use the environment can read old data.

### OpenBSD, NetBSD and DragonFly: semaphores of format 1.0

For format 1.0, LMDB uses a SysV semaphore set on these systems. Another
program can have a set with the same key. C LMDB 1.0 resets that set and
uses it. With rlmdb-go, `Open` returns `EEXIST` and leaves the set alone
([row 46][46]).

A set that another account left behind can cause the same error. Remove
it with `ipcrm`.

## Opening an environment

### One `Env` per data file in a process

LMDB does not allow a process to open an environment twice. v1 does not
check this. Closing one `Env` then drops the file locks of the other, and
other processes can overwrite data that is still in use.

In rlmdb-go, the second `Open` returns `EBUSY`. It notices other names of
the same file too: symlinks, hard links, and the data file opened with
`NoSubdir`. The same happens when the new environment would use a lock
file that the process already uses. Share one `Env` in your program, or
close the first one.

A failed `Open` may leave a file descriptor open until the first `Env` is
closed. Closing it earlier would drop the locks.

Several `Env`s opened with [`NoLock`](#nolock) are allowed.

### Files of LMDB 1.0

With v1, opening a file of LMDB 1.0 fails with `Invalid`. rlmdb-go opens
it. `Env.Format` reports the format of an open environment.

In a format 1.0 environment:

- `MaxKeySize` depends on the page size. It is 1978 bytes with 4 KiB
  pages, instead of the 511 bytes of format 0.9. Before `Open`, it is the
  limit of the format that a new environment would get.
- `Txn.Drop` on the root database also deletes the named databases. It
  returns `DBIsBusy` while a handle of one is open.
- Encryption and page checksums are not supported. `Open` returns an error
  for such a file.

See [The LMDB 1.0 format](#the-lmdb-10-format) for how to create one.

### Files that `Open` refuses

- **Format 0.9 with pages smaller than 2 KiB:** `Invalid`. C LMDB opens
  such a file, but its largest keys do not fit on the pages
  ([row 48][48]). C LMDB does not create these files.
- **Files of the LMDB prerelease in lmdb-js:** `ErrFormatUnsupported`.

### A lock file that is not one

If `lock.mdb`, or the `-lock` file with `NoSubdir`, is some other file,
`Open` returns `Invalid` and leaves the file as it is. This can happen
when `lock.mdb` is a symlink to the wrong file. v1 overwrites the start of
that file ([row 80][80]).

An empty file, or one that starts with zeros, is still set up as a lock
file.

### `Open` while the last user closes

On macOS, OpenBSD, NetBSD, DragonFly and Windows, `Open` in v1 can fail
when another process closes the environment at the same moment. The error
is `ENOENT`, or `ERROR_FILE_NOT_FOUND` on Windows. rlmdb-go tries again,
up to 100 times, before it returns `ENOENT` ([row 47][47]).

### `Open` after a failed `Open`

You may call `Open` again on the same `Env`. C LMDB allows only `Close`
then.

### `Open` with mode 0

New files get mode 0644. v1 creates them with mode 0, so that nobody can
open them.

### Limits of `SetMaxDBs` and `SetMaxReaders`

Both return `EINVAL` for more than 1,048,576. v1 accepts larger numbers:

- With more than about 35 million databases, C LMDB breaks
  ([row 54][54]).
- The lock file holds 64 bytes per reader. It would be 256 GiB with four
  billion readers ([row 60][60]).

An existing lock file with more readers can still be used.

### Methods before `Open` and after `Close`

Methods that need an open environment return an error. v1 can crash there.
This error is not always an `*OpError`.

## Environment flags

### `NoLock`

In C LMDB, `NoLock` removes all locking. The program itself must allow
only one writer at a time, and must make sure that no reader is active
while data it reads is overwritten.

In rlmdb-go, `NoLock` removes only the locking between processes. Inside
the process, write transactions still wait for each other, and a writer
never overwrites data that a reader can see.

You can open one data file in several `Env`s with `NoLock`. They protect
each other in the same way. This has two consequences:

- A goroutine with a write transaction in one of these `Env`s must not
  begin one in another `Env` of the same file. It must not start a plain
  `Copy` there either. Both wait for ever.
- An `Env` with `NoLock` and one with a lock file cannot have the same
  file open in one process. The second `Open` returns `EBUSY`.

As in v1, nothing protects the environment from other processes.

### `WriteMap`

`WriteMap` works as in v1, with these differences:

- C LMDB shortens a data file that is longer than the map size. rlmdb-go
  never shortens it ([row 57][57]).
- If the sync at the end of a commit fails, rlmdb-go puts the previous
  state back in the file. C LMDB leaves the failed commit there
  ([row 41][41]). Later transactions fail with `Panic`, as in v1.
- On Windows, a synced commit is on disk when `Commit` returns. With
  C LMDB 0.9 it may not be ([row 86][86]).
- Format 1.0 environments with pages smaller than those of the system work
  with the flag. With C LMDB 1.0.3, their synced commits fail
  ([row 85][85]).

### Ignored flags

`FixedMap` and `NoMemInit` have no effect. `Flags` still reports them. The
map is never at a fixed address, and new pages are always filled with
zeros.

## Read transactions

### Reader slots stay in the reader table

A read transaction takes a slot in the reader table of the lock file. v1
gives the slot back when the transaction ends. rlmdb-go keeps some slots
for later read transactions, which then do not need the shared reader
lock.

You see these idle slots in `ReaderList`, and in `mdb_stat -r` of other
processes. Their transaction ID is shown as `-`. The thread ID is that of
the thread that first took the slot.

Idle slots do not keep old data alive. An `Env` keeps at most a quarter of
`MaxReaders`, and never more than 64. It gives them back when the table is
nearly full, and when it is closed.

### `SetMapSize` while read transactions are active

`SetMapSize` on an open environment works while read transactions are
active. They keep the map they began with. In v1, no transaction may be
active.

As in v1, it returns `EINVAL` while the `Env` has a write transaction. It
also does so while a write transaction is waiting to begin, or while a
plain copy is starting.

### Read-only environments before the first commit

In v1, a `Readonly` environment can read the very first commit of a new
environment before that commit is complete. The commit may still fail.
With rlmdb-go, it sees an empty environment, with transaction ID 0, until
the commit is complete ([row 45][45]).

### `Txn.ID` of a reset transaction

`ID` returns 0 between `Reset` and `Renew`. v1 returns the ID from before
the reset.

### `ReaderList` with a nil function

This returns `EINVAL`. v1 returns an `OpError` with the meaningless
code -1.

## Write transactions and threads

The rule is the same as in v1. A write transaction must begin and end on
one goroutine that is locked to its OS thread. `Update` takes care of
this. What differs is what happens when a program breaks the rule.

`BeginTxn` of a write transaction now also locks the goroutine to its
thread itself, until the transaction ends.

### A second write transaction on one thread

A thread that has a write transaction open gets `EDEADLK` when it begins
another one in the same `Env`. The common case is an `Update` inside an
`Update`. In v1 this is a deadlock. With `NoLock`, v1 starts over in the
open transaction, whose changes are lost.

Use `Txn.Sub` for a nested transaction. Read transactions are not
affected.

On OpenBSD, illumos and Solaris, an environment opened with `NoLock` does
not detect this. The second transaction waits for ever there.

### Copies and rollbacks inside a write transaction

These calls wait for the writer lock. On a thread that has a write
transaction of the `Env` open, they return `EDEADLK` and create no file:

- `Copy` and `CopyFD`, and `CopyFlag` and `CopyFDFlag` without
  `CopyCompact`
- [`IncrDump`, `IncrDumpFD`](#incremental-backups) and
  [`Rollback`](#two-phase-commit)

In v1 a copy waits for ever there, or succeeds with `NoLock`. A compacting
copy does not need the lock, and works.

There are two exceptions:

- On Windows, with a lock file, copies and dumps work inside a write
  transaction, as in C LMDB. `Rollback` returns `EDEADLK`.
- On OpenBSD, illumos and Solaris, with `NoLock`, these calls wait for
  ever.

### `Commit` or `Abort` on another thread

On Linux, FreeBSD, illumos, Solaris and Windows, the writer lock belongs
to the thread that took it. No other thread can release it. v1 ends the
transaction anyway, and the lock stays held. The next writer, in any
process, then waits for ever.

With rlmdb-go, on another thread:

- `Commit` commits nothing. The transaction ends, its changes are lost,
  and `Commit` returns `ErrTxnWrongThread`.
- `Prepare` returns the same error. The transaction stays open for its own
  thread.
- `Abort` panics, because it cannot return an error. The transaction stays
  open for its own thread.

Check for the error with `errors.Is(err, lmdb.ErrTxnWrongThread)`. It also
wraps the system's error, `EPERM` or on Windows `ERROR_NOT_OWNER`. It is
not an `*OpError`.

After a refused `Commit`, the lock stays held until the thread that began
the transaction exits. The next writer then recovers it. Until then every
writer waits, also one on that same thread.

The finalizer still aborts a write transaction that your program lost. The
lock is recovered in the same way, when the thread exits.

On macOS, Android and the other BSDs, and with `NoLock`, another thread
can end the transaction, as in v1. The goroutine that began it then stays
locked to its thread until it exits.

### `RawRead` in a write transaction

`RawRead` has no effect in a write transaction. `Get` always returns copies
there.

In v1 the slices point into pages that the next write can change. If you
pass such a slice to `Put`, v1 can store wrong data without an error.

### A parent of another environment

`BeginTxn` with a parent transaction of another `Env` returns `EINVAL`. v1
begins a transaction that mixes the two environments.

## Ending and closing

### Handles used after they ended

Using a transaction or cursor after it ended returns `EINVAL`. In v1 this
can crash the program. A cursor of a committed write transaction can even
write into the next transaction.

This applies to:

- a `Txn` after `Commit` or `Abort`
- a `Cursor` after `Close`, or after its transaction ended
- a copy of a `Cursor` value, after the cursor was closed

`Abort` and `Close` do nothing then. `Cursor.Renew` still works for a read
cursor whose transaction ended, as in v1.

In v1, `Sub` on an ended write transaction began a new, independent write
transaction. It now returns `EINVAL`.

### Nested transactions that are still active

When a parent transaction commits or aborts, an active nested transaction
ends with it, as in v1. In v1, its `Txn` then points to freed memory, and
the finalizer may abort an unrelated transaction. In rlmdb-go, the `Txn`
counts as ended, and the finalizer does nothing.

### Transactions that outlive `Env.Close`

All transactions should end before `Close`. In v1, using one afterwards
uses freed memory. With rlmdb-go it is safe, and the transaction can only
end:

- `Abort` works. So does `Commit` of a read transaction.
- `Commit` of a write transaction aborts it and returns `EINVAL`.
- All other methods, and those of its cursors, return `EINVAL`. But
  `Reset` does nothing, and `ID` still returns the ID.
- Slices that you got with `RawRead` stay valid until the transaction
  ends.

The environment stays open in the background until its last transaction
ends, also if that transaction is reset. Until then:

- Opening the same environment again in this process returns `EBUSY`. With
  `NoLock`, it works.
- On Windows, the files cannot be removed.

`Close` does not wait. A read, commit or copy that is already running
finishes. A copy that has not taken its snapshot yet fails with `EINVAL`.

## Database handles

### Handles of existing databases

When you open an existing database, its handle is valid at once for all
transactions. It stays valid when the transaction aborts. In v1, other
transactions can use the handle only after the transaction has committed,
and an abort closes it.

This applies to `OpenDBI` in read and write transactions. The handle of a
database that the transaction *creates* works as in v1.

### A handle that is closed while in use

After `CloseDBI`, a transaction that already used the handle gets `BadDBI`
for it. In v1 that transaction can still read the database.

### Flags of `OpenRoot` in a read transaction

`OpenRoot` ignores its flags in a read transaction. In v1 they change how
the transaction sees the root database, for example in `Txn.Flags`.

### `Drop` in a nested transaction that aborts

When a nested transaction deletes a database and then aborts, the handle
works again in the parent. In v1 the handle stays closed. If the parent
had changed the database, its commit fails with `BadDBI` ([row 20][20]).

## Cursors

### Cursors of a reset transaction

`Txn.Reset` detaches the cursors of the transaction. They return `EINVAL`,
also after `Txn.Renew`. Call `Cursor.Renew` to use one again. It then has
no position. `Cursor.Txn` returns nil until then.

In v1 such a cursor returns `BadTxn`, or `EACCES` for a write. After
`Txn.Renew` it continues on old data, without an error.

### `Cursor.Renew` with a transaction of another environment

This returns `EINVAL`. v1 does not check it, and corrupts memory.

### `GetMultiple` on a key with one value

`GetMultiple` returns that value, as a page with one item. So
`WrapMulti(page, stride)` works for every key. v1 returns an empty slice,
or in some cases the values of the previous key ([row 27][27]).

### The key of `FirstDup` and `LastDup`

`Cursor.Get` returns the current key with the value. If the key has
several values, v1 returns an empty key instead. With `RawRead` it panics.

### Moves after a search that fails

When `Set`, `SetKey` or `GetBoth` does not find its key, the cursor stays
on the next key. If that key has several values, a following `Next`,
`Prev`, `NextDup`, `PrevDup` or `NextMultiple` returns them in order, each
one once. `Count` is right too.

In v1 the result can be wrong: values of another key, only some of the
values, or the first value twice. It can also crash ([row 59][59]).

### Several cursors in a write transaction

When one cursor changes a key, v1 can return wrong results from other
cursors. rlmdb-go returns the right ones:

- `Count` includes the values that another cursor added ([row 14][14]).
- `Next` finds an item that was added after the last one, also if the
  cursor was at the end before ([row 28][28]).
- `Next` does not return the current value again after another item was
  deleted ([row 29][29]).

### `Count` past the end

`Count` returns `NotFound` when the last search left the cursor past the
end of the database. v1 returns a meaningless number ([row 5][5]).

## Writing

### `Txn.Del` with a nil value

On a `DupSort` database, `Del(dbi, key, nil)` deletes all values of the
key. This is what `mdb_del` does in C when the data is `NULL`.

v1 passes an empty value to C instead. A `DupSort` database cannot contain
empty values. So in v1 this call never deletes anything, and always
returns `NotFound` or `BadValSize`.

An empty slice that is not nil still means an empty value.

### `PutMulti` with an empty page

`PutMulti` returns `EINVAL` for an empty page, and for a stride below 1.
v1 stores one zero byte when the stride is 1, and panics for most other
strides. A page that is not a multiple of the stride still panics.

### `Current` with another key

With `Current`, the key that you pass must be the key under the cursor. If
it is another one, rlmdb-go keeps the key of the cursor and stores the new
value there. This applies to `Cursor.Put` and `Cursor.PutReserve`.

v1 can write the other key in the wrong place. Searches then miss that key
and others near it ([row 58][58]).

### `Current` in a `DupSort` database

When `Cursor.Put` with `Current` replaces one of several values of a key,
v1 can store the new value where searches do not find it. Later writes can
then store values out of order ([row 56][56]).

In these cases rlmdb-go deletes the old value and inserts the new one. The
same happens for `PutMulti` with a single value. Other cursors on the old
value then move on.

### `Current` on a cursor without an item

`Cursor.Put` with `Current` returns `NotFound` when a failed search left
the cursor past the end. v1 can return a wrong error or damage the page
([row 13][13]).

### Writes that are refused

These writes can crash v1 or damage the data. rlmdb-go returns an error:

- A value of another size in a `DupFixed` database: `BadValSize`
  ([row 12][12]).
- `PutReserve` in a `DupSort` database: `EINVAL` ([row 16][16]).
- Any put in a database with `DupFixed` but not `DupSort`: `Incompatible`
  ([row 17][17]).

## Errors and returned values

### `errors.Is` and `errors.As`

`OpError` has an `Unwrap` method, so `errors.Is(err, lmdb.NotFound)`
works. In v1 it is always false. `IsNotFound`, `IsErrno` and the other
functions work as before.

### Shared `NotFound` errors

`Txn.Get` and `Cursor.Get` return the same `*OpError` value every time
they find nothing. Do not change its fields.

### Messages of LMDB 1.0's codes

`Errno.Error` knows the messages of the error codes of LMDB 1.0. v1 says
"Invalid error code".

### Allocations

`Cursor.Get` without `RawRead` copies the key and the value into one
allocation. v1 makes two. If you keep the key, the memory of the value
stays in use too. You can safely append to the key.

Read transactions and cursors reuse the memory of earlier ones. Each needs
one small allocation.

## Damaged files and C bugs

### Damaged files

rlmdb-go detects more kinds of damage than C LMDB, and returns
`Corrupted`. Files that are not damaged see no difference. Examples:

- A transaction does not begin if the recorded end of the data is
  impossible ([row 49][49]).
- Cursors, `Drop` and compacting copies stop when parts of a tree are
  linked more than once. C LMDB can walk such a tree for hours
  ([row 50][50], [row 44][44]).
- `Commit` fails if it would list a page as free twice ([row 50][50]).
- Deleting or replacing a large value fails if its recorded length is
  impossible ([row 78][78]).
- A write fails on a page that contains the number of another page
  ([row 79][79]).
- With `WriteMap`, a write transaction fails if the list of free pages
  gives it a page that it already has.

### Other C bugs

rlmdb does not copy the bugs of C LMDB, and rlmdb-go follows it. This file
has the ones that a Go program is most likely to notice. The full list is
rlmdb's [KNOWN_C_BUGS.md](https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md).
The few entries marked **Ported** behave as in C LMDB.

One more example: on macOS, when the last sync of a commit fails, all
later transactions fail with `Panic`. In v1 the failed commit can become
visible later ([row 41][41]).

## Additions to the API

This part says what is new. The documentation of each method has the
details: `go doc github.com/PowerDNS/rlmdb-go/lmdb`.

### The LMDB 1.0 format

The API is that of lmdb-go v2. An existing file is opened in its own
format. For a new one, call `Env.SetFormat(V10)` before `Open`, or
`SetDefaultFormat(V10)` for the whole process.

- `Format`, `FormatUnknown`, `V09` and `V10` name the formats.
- `Env.Format` reports the format of an environment, and `SniffFormat`
  that of a file.
- `Open` returns `ErrFormatConflict` if the file has another format than
  the one you asked for with `SetFormat`.
- `Env.EngineVersion` returns an `EnvVersion`. It names the C release that
  the environment is compatible with: 0.9.37 or 1.0.3.
- `Env.SetPageSize` sets the page size of a new format 1.0 environment.
  For format 0.9, `Open` then returns `EINVAL`. lmdb-go v2 does not have
  this method.
- The error codes of LMDB 1.0 are defined, from `Problem` to `AddrBusy`.
- The other new errors are `ErrInvalidFormat`, `ErrFormatUnsupported` and
  `ErrVersionUndetermined`.

Compared with lmdb-go v2:

- The environment variable for the default format is
  `RLMDB_DEFAULT_FORMAT`, with the values `0.9` and `1.0`
  (`DefaultFormatEnvVar`). It is not `LMDBGO_DEFAULT_FORMAT`. It is
  experimental, as in v2.
- [`PrevSnapshot`](#prevsnapshot) also works with format 0.9. In v2 it
  returns `EINVAL` there.

### `PrevSnapshot`

This flag of LMDB 1.0 opens the environment as it was before the last
commit. It works with both formats. v1 returns `EINVAL` for it.

- With write access, the process must be the only user. Otherwise `Open`
  returns `EnvBusy`. Other processes wait until the first commit.
- The first commit that writes something ends the flag, and so does
  `Rollback`. After a `Prepare`, it is the `Commit` that ends it.
- An [incremental load](#incremental-backups) that changes the state also
  ends the flag.
- Plain copies and incremental dumps contain the previous state.
- With `NoLock`, no other `Env` in the process can open the file until the
  first commit.

At the time of writing, with LMDB 1.0.3, C LMDB has bugs with this flag
that can lose commits. rlmdb's
[list of differences](https://github.com/wojas/rlmdb/blob/main/rlmdb-capi/DETAILS.md#diff-prevsnapshot)
describes them.

### Two-phase commit

`Txn.Prepare` writes the changes of a transaction to disk without
committing them. `Commit` or `Abort` then decides. `Env.Rollback(id)`
undoes the last commit. Both work with both formats.

`Prepare` does not end the transaction, so you can use it in `Update`. The
return value of your function then decides between commit and abort.

- If there is nothing to write, `Prepare` ends the transaction. `Commit`
  then returns nil, and `ID` returns 0.
- A nested or read transaction cannot be prepared. `Prepare` returns
  `EINVAL` and changes nothing.
- The cursors of a prepared transaction return `EINVAL`. You can still
  close them.
- `Rollback` returns `CantRollback` and changes nothing if `id` is not the
  last commit, if a read transaction uses that commit, or if the commit
  before it is no longer in the file. So it works only once in a row.
- `Rollback` returns `EACCES` in a read-only environment.

rlmdb's documentation lists the
[differences from C LMDB 1.0](https://github.com/wojas/rlmdb/blob/main/rlmdb-capi/DETAILS.md#two-phase-commit-and-rollback).

### Incremental backups

`Env.IncrDump` and `Env.IncrDumpFD` write the pages that changed since a
given transaction. `Env.IncrLoadFD` applies such a dump to a copy of the
environment. They need format 1.0. With format 0.9 they return `ENOTSUP`
and create no file.

The dumps have the format of LMDB 1.0, which can load them.

- The environment must not be in use during a load. `IncrLoadFD` returns
  `EBUSY` while the `Env` has a write transaction, or while a read
  transaction of any process is active. With `NoLock` it only sees the
  transactions of its own process.
- New transactions, `Info` and `Stat` of this process wait until the load
  is done.
- A load always syncs, also with `NoSync`. A load that stops early does
  not make a half-loaded state current.
- A damaged or cut dump gives an error, `Corrupted` or `EIO`. A dump that
  is cut exactly between two pages cannot be detected.

At the time of writing, with LMDB 1.0.3, the tools of C LMDB have bugs
that make incremental backups unreliable. rlmdb's documentation lists the
[differences from C LMDB 1.0](https://github.com/wojas/rlmdb/blob/main/rlmdb-capi/DETAILS.md#incremental-backups).

### Features and environment variables

rlmdb has optional features that C LMDB does not have. They are off by
default, and C LMDB can still use the files. There is one at the moment:
[`split-freelist`](https://github.com/wojas/rlmdb/blob/main/docs/features/split-freelist.md).
It keeps large deletes from growing the data file.

With it, a commit that frees many pages gets a higher transaction ID than
the transaction had. Call `ID` after `Prepare` to get it. Such a commit is
fully synced also with `NoMetaSync`, but not with `NoSync`. `Rollback`
cannot undo it.

Turn a feature on before `Open`, with `Env.EnableFeature`. The other
functions are:

- `Features` and `FeatureDefault` list the features and their defaults, as
  `FeatureInfo` and `FeatureState`.
- `Env.DisableFeature` and `Env.FeatureEnabled`.
- The errors `UnknownFeature` and `FeatureIsFixed`.

`Open` reads these environment variables:

- `RLMDB_FEATURES` (`FeaturesEnvVar`) turns features on or off. `Open`
  fails with `UnknownFeature` for a name it does not know.
- `RLMDB_DEFAULT_FORMAT` (`DefaultFormatEnvVar`) sets the format of new
  environments.

What the program sets itself has priority. `Open` reads neither variable
after `Env.SetReadEnvironment(false)`, if `RLMDB_IGNORE_ENV`
(`IgnoreEnvVar`) is set, or in a setuid or setgid process.

## For maintainers: differences from rlmdb

rlmdb-go should behave like rlmdb and its C API, unless there is a good
reason not to. This part records every remaining difference, with its
reason. `internal/engine/PORTING.md` has the differences inside the
engine.

"rlmdb" below is its C API, as described in
[DETAILS.md](https://github.com/wojas/rlmdb/blob/main/rlmdb-capi/DETAILS.md).

### The API is that of lmdb-go

These differences follow from keeping the API of lmdb-go v1 and v2:

- `Open` returns `ErrFormatConflict` and `ErrFormatUnsupported`. rlmdb has
  `MDB_VERSION_MISMATCH` and no separate error for lmdb-js files.
- An unknown data version gives `VersionMismatch`, as in C LMDB and
  lmdb-go v2. rlmdb returns `MDB_INVALID`.
- There is no method for what lmdb-go never had, such as custom comparison
  functions and `MDB_PREV_MULTIPLE`.
- The version is 0.9.90, where rlmdb's library for format 0.9 reports
  0.9.85. This tells the two apart. 90 reads as "go".
- New files get mode 0644 for mode 0. rlmdb passes the 0 on, as C LMDB
  does.

### Results of `GetMultiple`, `FirstDup` and `LastDup`

`GetMultiple` on a key with one value returns the value. `FirstDup` and
`LastDup` return the key. rlmdb leaves the caller's variables unchanged, as
C LMDB does. A C program still has the value or key from its previous call
there. A Go program would get an empty slice.

### `Abort` on another thread

`Abort` panics and leaves the transaction open. rlmdb ends the process.
Both do so because the function cannot return an error. Aborting anyway
would leave the writer lock held, and every later writer would wait
without any message. A panic can be recovered, and the right thread can
still end the transaction.

### The error of `Commit` on another thread

`Commit` and `Prepare` return an error that wraps `ErrTxnWrongThread` and
the error of the lock. On Windows that is `ERROR_NOT_OWNER`. rlmdb returns
a plain `EPERM` everywhere. The named error says what went wrong.

### The next write transaction after such a `Commit`

After a refused `Commit`, the thread that began the transaction still
holds the writer lock. rlmdb returns `EDEADLK` for its next write
transaction. rlmdb-go lets it wait for the lock, as C LMDB does. On Linux
and FreeBSD it waits for ever.

rlmdb numbers the threads itself, in thread-local storage, and never uses
a number twice. Go programs have no such storage. rlmdb-go uses the thread
IDs of the C library, which are reused soon after a thread exits. An old
ID could then refuse a write transaction of an unrelated new thread. The
kernel's thread IDs are reused much later. The owner decided on 2026-12-15
that reading them for every write transaction is not worth it for now.

### `NoLock` on OpenBSD, illumos and Solaris

With `NoLock`, rlmdb-go tells threads apart by the kernel's thread IDs. It
does not read them on these systems. So the calls that should return
`EDEADLK` wait for ever there. rlmdb uses its own numbers everywhere.

### `Txn.ID` after an empty `Prepare`

`ID` returns 0 when `Prepare` had nothing to write. rlmdb returns the ID
that the transaction began with. The next writer commits under that ID. A
program that passed it to `Rollback` could undo another transaction's
commit. `Rollback(0)` is always refused.

### `Prepare` of a nested or read transaction

`Prepare` returns `EINVAL` and changes nothing. rlmdb commits and frees the
transaction, as C LMDB 1.0 does. The changes of a nested transaction can
only reach the disk with those of its parent, so there is nothing to
prepare.

### Idle reader slots

rlmdb gives a reader slot back when the read transaction ends.
rlmdb-go [keeps some](#reader-slots-stay-in-the-reader-table).
Every `View` begins a new read transaction. Without this, each one would
take the shared reader lock and call into the C library.
`internal/engine/slotpool.go` explains why it is safe. The change is still
to be proposed for rlmdb.

### Incremental load next to a reset transaction

With `NoLock`, rlmdb's load returns `EBUSY` while any `Env` of the file has
a reset read transaction. In rlmdb-go the load goes on, and the
transaction sees the loaded data after `Renew`. The idle reader slots that
rlmdb-go keeps look like reset transactions, so they must not stop a load.
The owner decided this on 2026-12-11.

### Incremental load into a read-only file system

A load into a read-only environment that has no lock file, because the
file system is read-only, fails at the first write, with `EBADF`. An empty
dump succeeds. rlmdb returns `EBUSY` for both. The owner kept this on
2026-12-11, because C LMDB has the same error, and rlmdb too for a
read-only environment with a lock file.

### `Env.Close` with open transactions

rlmdb leaves this undefined, as C LMDB does. Go programs can do it without
noticing, because the finalizer of a lost transaction runs at any time. So
rlmdb-go [keeps the environment open](#transactions-that-outlive-envclose)
until then.

### The parent of an active nested transaction

While a nested transaction is active, every call on the parent returns
`MDB_BAD_TXN` in rlmdb. In rlmdb-go, `Txn.Flags` on the parent still works,
and a call with an invalid `DBI` returns `EINVAL`. C LMDB and lmdb-go v1 do
the same. No reason for this is recorded.

### `RawRead` in write transactions

rlmdb returns pointers into the page also in a write transaction, as C LMDB
does. To make it safe to pass them to a write, it first copies keys, and
values up to 16 KiB. rlmdb-go
[returns copies](#rawread-in-a-write-transaction) instead. This covers
values of every size, and programs that keep a slice after a write. The
owner decided this on 2026-12-17.

### `SetMapSize` with several `NoLock` `Env`s

`SetMapSize` returns `EINVAL` while a write transaction of this `Env` waits
for one of another `Env` of the same file. rlmdb allows it, because it
takes its locks in another order. `internal/engine/PORTING.md`, "Lock
order", has the order used here.

### Copies and the page cache

rlmdb writes a copy around the system's page cache where it can, as C LMDB
does. rlmdb-go writes it through the cache. The copy is the same.

## For maintainers: changed tests

The tests of lmdb-go v1 for packages `lmdb` and `lmdbscan` run unchanged,
except for these:

- `lmdb/msgfunc_test.go` is gone, with the code it tested. That code
  passed Go callbacks through C.
- `TestVal` no longer tests `getBytes`, which made a Go slice of C memory.
- `TestTxn_Reset_readonly_C_free` checks the reused state of a read
  transaction instead of C memory.
- `Env.Open` gets its flags from `testFlags`. It adds `NoLock` in builds
  without shared locking, and with `LMDB_TEST_NOLOCK=1`. A test that needs
  a lock file is skipped then. `lmdbtest.NewEnv` adds `NoLock` in the same
  builds.
- On Windows, removing the directory of an environment is tried again for
  up to five seconds. A transaction that outlives `Close` keeps the files
  open.

The tests of lmdb-go v2 for its format API use `testFlags` too.
`TestEnv_PrevSnapshot` expects the flag to work with format 0.9, where v2
returns `EINVAL`.

The tests of what this file describes are mostly in `lmdb/port_test.go`
and the other new test files of package `lmdb`. `tests/misuse` compares
handles used after they ended with lmdb-go v1.

[5]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-5
[12]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-12
[13]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-13
[14]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-14
[16]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-16
[17]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-17
[20]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-20
[27]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-27
[28]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-28
[29]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-29
[39]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-39
[41]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-41
[42]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-42
[44]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-44
[45]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-45
[46]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-46
[47]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-47
[48]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-48
[49]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-49
[50]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-50
[54]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-54
[56]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-56
[57]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-57
[58]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-58
[59]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-59
[60]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-60
[78]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-78
[79]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-79
[80]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-80
[85]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-85
[86]: https://github.com/wojas/rlmdb/blob/main/KNOWN_C_BUGS.md#row-86
