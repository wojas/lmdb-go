# rlmdb-go

LMDB for Go, without the C library. This is a Go port of
[rlmdb](https://github.com/wojas/rlmdb), a Rust rewrite of LMDB, with the API of
[lmdb-go](https://github.com/PowerDNS/lmdb-go) v1. It directly tracks rlmdb:
changes there are ported here.

It uses the same data and lock files as C LMDB, so Go, C and Rust programs can
use the same database at the same time.

**Status:** unreleased and under development. The module path is still
`github.com/PowerDNS/lmdb-go`; this will change before the first release.

## Features

- The lmdb-go v1 API: existing correct programs should only need to change their import
  paths.
- Reads and writes both LMDB 0.9 and LMDB 1.0 databases. New databases use the
  0.9 format by default.
- Cross-compiling to macOS and Windows does not need a C compiler. For other
  platforms, see [below](#platforms-and-cgo).
- `NoLock` is safe within a single process.
- Support for LMDB 1.0's two-phase commit on both, and for incremental backups of 1.0 databases.
- All rlmdb extension
  [features](https://github.com/wojas/rlmdb/blob/main/docs/features/index.md).
  These are off by default and do not break compatibility with C LMDB. Currently
  there is one: `split-freelist`, which keeps large deletes from growing the
  database file.

The differences from lmdb-go v1 are listed in [DEVIATIONS.md](lmdb/DEVIATIONS.md).

## Usage

```sh
go get github.com/PowerDNS/rlmdb-go
```

If your program already uses lmdb-go v1, change the import paths from
`github.com/PowerDNS/lmdb-go` to `github.com/PowerDNS/rlmdb-go`.

A small example:

```go
package main

import (
	"fmt"
	"log"

	"github.com/PowerDNS/rlmdb-go/lmdb"
)

func main() {
	env, err := lmdb.NewEnv()
	if err != nil {
		log.Fatal(err)
	}
	defer env.Close()

	// Create the database in the LMDB 1.0 format. The default is lmdb.V09.
	if err := env.SetFormat(lmdb.V10); err != nil {
		log.Fatal(err)
	}
	// Optional: enable an rlmdb extension feature
	if err := env.EnableFeature("split-freelist"); err != nil {
		log.Fatal(err)
	}
	// The maximum size of the file and number of named databases
	if err := env.SetMapSize(1 << 30); err != nil {
		log.Fatal(err)
	}
	if err := env.SetMaxDBs(10); err != nil {
		log.Fatal(err)
	}
	if err := env.Open("example.lmdb", lmdb.NoSubdir, 0o644); err != nil {
		log.Fatal(err)
	}

	// Open the named database once, and keep the handle
	var users lmdb.DBI
	err = env.Update(func(txn *lmdb.Txn) (err error) {
		users, err = txn.OpenDBI("users", lmdb.Create)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}

	err = env.Update(func(txn *lmdb.Txn) error {
		return txn.Put(users, []byte("alice"), []byte("Alice Example"), 0)
	})
	if err != nil {
		log.Fatal(err)
	}

	err = env.View(func(txn *lmdb.Txn) error {
		name, err := txn.Get(users, []byte("alice"))
		if err != nil {
			return err
		}
		fmt.Printf("%s\n", name)
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
}
```

LMDB 0.9 cannot open databases in the 1.0 format. Leave out `SetFormat` if you
share the database with a program that uses LMDB 0.9, or to open an existing
database in whatever format it has.

LMDB has a few rules that are easy to break, for example about long-running read
transactions and about goroutines that write. Read the package documentation
before you use it: `go doc github.com/PowerDNS/rlmdb-go/lmdb`.

## Packages

- `lmdb`: the main package.
- `lmdbscan`: a scanner for ranges of keys, similar to `bufio.Scanner`.

## Platforms and cgo

Only 64-bit platforms are supported (both little-endian and big-endian).

| Platform | Needs cgo | Tested on |
|---|---|---|
| Linux (glibc and musl) | yes | x86-64, arm64, s390x (glibc, emulated) |
| macOS | no | arm64, x86-64 |
| Windows | no | x86-64 |
| FreeBSD, OpenBSD | yes | arm64 |
| NetBSD, DragonFly, illumos, Solaris, Android | yes | untested |

Where cgo is needed, it is only used for the locks shared with other processes.
Without cgo, you can still open a database with the `NoLock` flag, but then no
other process may write to it while you have it open, and you may not write to it
while another process has it open.

Go disables cgo when cross-compiling. To build for a platform that needs it,
enable cgo and set a C cross-compiler, for example [Zig](https://ziglang.org/):

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=1 CC="zig cc -target x86_64-linux-gnu" go build
```

## Performance

Compared to lmdb-go v1 on Linux x86-64:

- Random reads are about as fast, and cursor scans are faster.
- Random writes and deletes in large transactions take roughly 10 to 25% longer.
- Commits are equally fast if they are synced to disk. Without sync, small
  transactions take roughly 30 to 50% longer.
- Sequential appends and `DupSort` writes take roughly 1.5 to 2 times as long.
- With the `WriteMap` flag, the difference for writes is larger.

See [RESULTS.md](tests/bench/RESULTS.md) for the measurements, including other
platforms.

## History and credits

LMDB was written by Howard Chu of Symas Corp. The engine is ported from
[rlmdb](https://github.com/wojas/rlmdb), a Rust rewrite that follows LMDB
function by function.

The Go API and this repository's history start with Ferenc Szalai's gomdb
(2013), which Bryan Matsuo developed into
[bmatsuo/lmdb-go](https://github.com/bmatsuo/lmdb-go). PowerDNS forked it
after that repository went without updates for four years, and thanks
*bmatsuo* for creating and maintaining it until 2017. The PowerDNS fork was
renamed so it could be used without `replace` directives; versions from
1.9.0 on use the import path `github.com/PowerDNS/lmdb-go`.

## License

Except where noted otherwise, files in this repository are licensed under
the BSD 3-clause license ([LICENSE.md](LICENSE.md)). The engine, a
derivative of LMDB through rlmdb, and the copy of LMDB's C sources in
`tests/cgolmdb` are covered by the OpenLDAP Public License
([LICENSE.mdb.md](LICENSE.mdb.md)). [COPYRIGHT](COPYRIGHT) lists which
parts fall under which license and the copyright notices they carry.

This project is not affiliated with or endorsed by the OpenLDAP Project,
Symas or the authors of LMDB. Please report problems with it here, not to
them.

The Go implementation of LMDB is developed with the help of AI tools.
