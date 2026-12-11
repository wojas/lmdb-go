//go:build cgo

package engine

// MDB_WRITEMAP against C 0.9 (tests/cgolmdb, lmdb-go v1 on the C of the
// oracles), both writing through their maps: a nested transaction is
// refused with MDB_BAD_TXN and the parent stays usable, the flag cannot be
// changed on the open environment (EINVAL), a read-only open drops it, and
// the data file is as long as C's, the map size (rlmdb
// rlmdb-capi/tests/capi_writemap.rs; internal/engine TestWriteMap*; the
// pages themselves: TestDifferential09WriteMap).

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/lmdb"
	cgolmdb "github.com/PowerDNS/lmdb-go/tests/cgolmdb"
)

func TestCgoWriteMapLimits(t *testing.T) {
	type side struct {
		name     string
		nested   func(dir string, flags uint) (nestedErr, setErr, commitErr error, roFlags uint, size int64)
		badTxn   func(error) bool
		isEINVAL func(error) bool
	}
	cside := side{
		name: "C 0.9",
		nested: func(dir string, flags uint) (error, error, error, uint, int64) {
			env, err := cgolmdb.NewEnv()
			must(t, err)
			must(t, env.SetMapSize(8<<20))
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
			size := dataFileSize(t, dir)
			ro, err := cgolmdb.NewEnv()
			must(t, err)
			defer ro.Close()
			must(t, ro.Open(dir, flags|cgolmdb.Readonly, 0o644))
			roFlags, err := ro.Flags()
			must(t, err)
			return nestedErr, setErr, commitErr, roFlags, size
		},
		badTxn:   func(err error) bool { return cgolmdb.IsErrno(err, cgolmdb.BadTxn) },
		isEINVAL: func(err error) bool { return cgolmdb.IsErrnoSys(err, syscall.EINVAL) },
	}
	port := side{
		name: "port",
		nested: func(dir string, flags uint) (error, error, error, uint, int64) {
			env, err := lmdb.NewEnv()
			must(t, err)
			must(t, env.SetMapSize(8<<20))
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
			size := dataFileSize(t, dir)
			ro, err := lmdb.NewEnv()
			must(t, err)
			defer ro.Close()
			must(t, ro.Open(dir, flags|lmdb.Readonly, 0o644))
			roFlags, err := ro.Flags()
			must(t, err)
			return nestedErr, setErr, commitErr, roFlags, size
		},
		badTxn:   func(err error) bool { return lmdb.IsErrno(err, lmdb.BadTxn) },
		isEINVAL: func(err error) bool { return lmdb.IsErrnoSys(err, syscall.EINVAL) },
	}
	var sizes []int64
	for _, s := range []side{cside, port} {
		t.Run(s.name, func(t *testing.T) {
			nestedErr, setErr, commitErr, roFlags, size := s.nested(t.TempDir(), cgolmdb.WriteMap|cgolmdb.NoLock)
			sizes = append(sizes, size)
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
	if len(sizes) == 2 && (sizes[0] != sizes[1] || sizes[0] != 8<<20) {
		t.Errorf("data file lengths: C %d, port %d, want the map size %d", sizes[0], sizes[1], 8<<20)
	}
}

// dataFileSize is the length of the data file of the environment in dir.
func dataFileSize(t *testing.T, dir string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "data.mdb"))
	must(t, err)
	return fi.Size()
}
