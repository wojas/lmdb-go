//go:build cgo

package engine

// MDB_WRITEMAP's limits against C 0.9 (tests/cgolmdb, lmdb-go v1 on the C
// of the oracles), which writes through its map: a nested transaction is
// refused with MDB_BAD_TXN and the parent stays usable, the flag cannot be
// changed on the open environment (EINVAL) and a read-only open drops it.
// The port does not use a writable map but keeps these (rlmdb a3e2d28,
// tests/write_map.rs; internal/engine TestWriteMap*).

import (
	"runtime"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/lmdb"
	cgolmdb "github.com/PowerDNS/lmdb-go/tests/cgolmdb"
)

func TestCgoWriteMapLimits(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("MDB_WRITEMAP is refused for writing on OpenBSD")
	}
	type side struct {
		name     string
		nested   func(dir string, flags uint) (nestedErr, setErr, commitErr error, roFlags uint)
		badTxn   func(error) bool
		isEINVAL func(error) bool
	}
	cside := side{
		name: "C 0.9",
		nested: func(dir string, flags uint) (error, error, error, uint) {
			env, err := cgolmdb.NewEnv()
			must(t, err)
			must(t, env.Open(dir, flags, 0o644))
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			dbi, err := txn.OpenRoot(0)
			must(t, err)
			must(t, txn.Put(dbi, []byte("a"), []byte("1"), 0))
			_, nestedErr := env.BeginTxn(txn, 0)
			must(t, txn.Put(dbi, []byte("b"), []byte("2"), 0))
			commitErr := txn.Commit()
			setErr := env.SetFlags(cgolmdb.WriteMap)
			env.Close()
			ro, err := cgolmdb.NewEnv()
			must(t, err)
			defer ro.Close()
			must(t, ro.Open(dir, flags|cgolmdb.Readonly, 0o644))
			roFlags, err := ro.Flags()
			must(t, err)
			return nestedErr, setErr, commitErr, roFlags
		},
		badTxn:   func(err error) bool { return cgolmdb.IsErrno(err, cgolmdb.BadTxn) },
		isEINVAL: func(err error) bool { return cgolmdb.IsErrnoSys(err, syscall.EINVAL) },
	}
	port := side{
		name: "port",
		nested: func(dir string, flags uint) (error, error, error, uint) {
			env, err := lmdb.NewEnv()
			must(t, err)
			must(t, env.Open(dir, flags, 0o644))
			txn, err := env.BeginTxn(nil, 0)
			must(t, err)
			dbi, err := txn.OpenRoot(0)
			must(t, err)
			must(t, txn.Put(dbi, []byte("a"), []byte("1"), 0))
			_, nestedErr := env.BeginTxn(txn, 0)
			must(t, txn.Put(dbi, []byte("b"), []byte("2"), 0))
			commitErr := txn.Commit()
			setErr := env.SetFlags(lmdb.WriteMap)
			env.Close()
			ro, err := lmdb.NewEnv()
			must(t, err)
			defer ro.Close()
			must(t, ro.Open(dir, flags|lmdb.Readonly, 0o644))
			roFlags, err := ro.Flags()
			must(t, err)
			return nestedErr, setErr, commitErr, roFlags
		},
		badTxn:   func(err error) bool { return lmdb.IsErrno(err, lmdb.BadTxn) },
		isEINVAL: func(err error) bool { return lmdb.IsErrnoSys(err, syscall.EINVAL) },
	}
	for _, s := range []side{cside, port} {
		t.Run(s.name, func(t *testing.T) {
			nestedErr, setErr, commitErr, roFlags := s.nested(t.TempDir(), cgolmdb.WriteMap|cgolmdb.NoLock)
			if !s.badTxn(nestedErr) {
				t.Errorf("nested transaction: %v, want MDB_BAD_TXN", nestedErr)
			}
			if commitErr != nil {
				t.Errorf("the parent's commit: %v", commitErr)
			}
			if !s.isEINVAL(setErr) {
				t.Errorf("SetFlags(WriteMap): %v, want EINVAL", setErr)
			}
			if roFlags&cgolmdb.WriteMap != 0 {
				t.Errorf("read-only open: flags %#x report MDB_WRITEMAP", roFlags)
			}
		})
	}
}
