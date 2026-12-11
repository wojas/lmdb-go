// Cursor steps in a write transaction (Cursor.Get with Next, Prev,
// NextDup and NextNoDup on a cursor of a write txn; the cases _ro: the
// same in a read transaction, for comparison), the port against the
// cgo reference: the cost rlmdb's write-cursor step in place (rlmdb
// 9c6e2d30, c5f96b69, 84bcf7cd; internal/engine/wcursor.go stepInPlace)
// removes. Not one of rlmdb-bench's groups, so a plain Go benchmark: one
// b.N iteration is one Cursor.Get call.
//
//	go test ./bench -run '^$' -bench WriteCursor -count 6 | tee new.txt
//	benchstat -col /impl new.txt

package bench

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	port "github.com/PowerDNS/lmdb-go/lmdb"
	cgo "github.com/PowerDNS/lmdb-go/tests/cgolmdb"
)

// The data of the write-cursor benchmarks: wcKeys keys of 16 bytes with
// 100-byte values (plain), and wcKeys/wcDups keys with wcDups duplicates
// of 32 bytes each, on sub-pages (dupsort), as rlmdb's measurement of
// c5f96b69.
const (
	wcKeys = 100_000
	wcDups = 10
)

// wcKey is key i: big-endian, so the keys sort by i.
func wcKey(buf *[16]byte, i int) []byte {
	binary.BigEndian.PutUint64(buf[8:], uint64(i))
	copy(buf[:8], "wckey---")
	return buf[:]
}

// wcCase is one benchmark: a database kind and the operation repeated.
type wcCase struct {
	name  string
	dups  bool
	dirty bool // overwrite every value in the txn first: every leaf dirty
	ro    bool // a read transaction instead (the read path, for comparison)
	op    string
}

var wcCases = []wcCase{
	{"plain/next", false, false, false, "next"},
	{"plain/prev", false, false, false, "prev"},
	{"plain/next_dirty", false, true, false, "next"},
	{"plain/next_ro", false, false, true, "next"},
	{"plain/prev_ro", false, false, true, "prev"},
	{"dupsort/next", true, false, false, "next"},
	{"dupsort/prev", true, false, false, "prev"},
	{"dupsort/next_nodup", true, false, false, "next_nodup"},
	{"dupsort/set_next_dup", true, false, false, "set_next_dup"},
	{"dupsort/next_ro", true, false, true, "next"},
	{"dupsort/prev_ro", true, false, true, "prev"},
	{"dupsort/set_next_dup_ro", true, false, true, "set_next_dup"},
}

func BenchmarkWriteCursor(b *testing.B) {
	for _, c := range wcCases {
		b.Run(c.name+"/impl=cgo", func(b *testing.B) { wcCgo(b, c) })
		b.Run(c.name+"/impl=port", func(b *testing.B) { wcPort(b, c) })
	}
}

// wcDir is a fresh environment directory under the test's temporary one.
func wcDir(b *testing.B) string {
	dir := filepath.Join(b.TempDir(), "env")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatal(err)
	}
	return dir
}

// wcVal is value j of the plain database or duplicate j of a key.
func wcVal(buf []byte, j int) []byte {
	for i := range buf {
		buf[i] = byte(j + i)
	}
	binary.BigEndian.PutUint32(buf, uint32(j))
	return buf
}

func wcCgo(b *testing.B, c wcCase) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	env, err := cgo.NewEnv()
	check(b, err)
	defer env.Close()
	check(b, env.SetMapSize(1<<30))
	check(b, env.SetMaxDBs(2))
	check(b, env.Open(wcDir(b), cgo.NoSync, 0o644))
	var dbi cgo.DBI
	var kb [16]byte
	val := make([]byte, 100)
	check(b, env.Update(func(txn *cgo.Txn) error {
		var flags uint = cgo.Create
		if c.dups {
			flags |= cgo.DupSort
		}
		if dbi, err = txn.OpenDBI("wc", flags); err != nil {
			return err
		}
		return wcFill(c, func(k, v []byte) error { return txn.Put(dbi, k, v, 0) }, &kb, val)
	}))
	var flags uint
	if c.ro {
		flags = cgo.Readonly
	}
	txn, err := env.BeginTxn(nil, flags)
	check(b, err)
	defer txn.Abort()
	txn.RawRead = true
	if c.dirty {
		check(b, wcFill(c, func(k, v []byte) error { return txn.Put(dbi, k, v, 0) }, &kb, val))
	}
	cur, err := txn.OpenCursor(dbi)
	check(b, err)
	defer cur.Close()
	get := func(k []byte, op uint) error { _, _, err := cur.Get(k, nil, op); return err }
	wcRun(b, c, get, cgo.IsNotFound, cgo.First, cgo.Last, cgo.Next, cgo.Prev, cgo.NextNoDup,
		cgo.NextDup, cgo.Set, &kb)
}

func wcPort(b *testing.B, c wcCase) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	env, err := port.NewEnv()
	check(b, err)
	defer env.Close()
	check(b, env.SetMapSize(1<<30))
	check(b, env.SetMaxDBs(2))
	check(b, env.Open(wcDir(b), port.NoSync, 0o644))
	var dbi port.DBI
	var kb [16]byte
	val := make([]byte, 100)
	check(b, env.Update(func(txn *port.Txn) error {
		var flags uint = port.Create
		if c.dups {
			flags |= port.DupSort
		}
		if dbi, err = txn.OpenDBI("wc", flags); err != nil {
			return err
		}
		return wcFill(c, func(k, v []byte) error { return txn.Put(dbi, k, v, 0) }, &kb, val)
	}))
	var flags uint
	if c.ro {
		flags = port.Readonly
	}
	txn, err := env.BeginTxn(nil, flags)
	check(b, err)
	defer txn.Abort()
	txn.RawRead = true
	if c.dirty {
		check(b, wcFill(c, func(k, v []byte) error { return txn.Put(dbi, k, v, 0) }, &kb, val))
	}
	cur, err := txn.OpenCursor(dbi)
	check(b, err)
	defer cur.Close()
	get := func(k []byte, op uint) error { _, _, err := cur.Get(k, nil, op); return err }
	wcRun(b, c, get, port.IsNotFound, port.First, port.Last, port.Next, port.Prev, port.NextNoDup,
		port.NextDup, port.Set, &kb)
}

// wcFill puts the case's data.
func wcFill(c wcCase, put func(k, v []byte) error, kb *[16]byte, val []byte) error {
	if !c.dups {
		for i := 0; i < wcKeys; i++ {
			if err := put(wcKey(kb, i), wcVal(val, i)); err != nil {
				return err
			}
		}
		return nil
	}
	for i := 0; i < wcKeys/wcDups; i++ {
		for j := 0; j < wcDups; j++ {
			if err := put(wcKey(kb, i), wcVal(val[:32], j)); err != nil {
				return err
			}
		}
	}
	return nil
}

// wcRun times b.N steps of the case's operation, starting over at the
// first (last) item at the end. The operation codes are passed in, since
// the two packages have their own constants.
func wcRun(b *testing.B, c wcCase, get func(k []byte, op uint) error, notFound func(error) bool,
	first, last, next, prev, nextNoDup, nextDup, set uint, kb *[16]byte) {
	op, restart := next, first
	switch c.op {
	case "prev":
		op, restart = prev, last
	case "next_nodup":
		op = nextNoDup
	}
	if err := get(nil, restart); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	if c.op == "set_next_dup" {
		// For keys in order: MDB_SET, then MDB_NEXT_DUP to the end; ns
		// per call.
		key := 0
		for i := 0; i < b.N; {
			if err := get(wcKey(kb, key), set); err != nil {
				b.Fatal(err)
			}
			i++
			for ; i < b.N; i++ {
				err := get(nil, nextDup)
				if notFound(err) {
					break
				} else if err != nil {
					b.Fatal(err)
				}
			}
			key = (key + 1) % (wcKeys / wcDups)
		}
		return
	}
	for i := 0; i < b.N; i++ {
		err := get(nil, op)
		if notFound(err) {
			err = get(nil, restart)
		}
		if err != nil {
			b.Fatal(err)
		}
	}
}

func check(b *testing.B, err error) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
}
