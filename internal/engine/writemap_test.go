package engine

// MDB_WRITEMAP (rlmdb tests/write_map.rs): the port does not use a
// writable map, but keeps what the flag changes through the API as C does
// (mdb_txn_begin, mdb_env_open, mdb_env_set_flags): nested transactions
// are refused with MDB_BAD_TXN (C 0.9's code), the flag cannot be changed
// on an open environment, and a read-only open drops it. The files a
// writer leaves with the flag are byte for byte those it leaves without
// it. On OpenBSD an open for writing with the flag is refused with ENOTSUP
// (sys.CheckWriteMap); the tests that write with it run elsewhere.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// writeMapValue is value i of length n.
func writeMapValue(i, n int) []byte {
	b := make([]byte, n)
	for j := range b {
		b[j] = byte(i*7 + j)
	}
	return b
}

// writeMapWorkload is rlmdb's workload: puts (overflow values among
// them), deletes, a database dropped, a map resize, a transaction that
// spills (a low dirty limit), an aborted one. With writeMap, every write
// transaction also tries a nested one, which must be refused without
// changing anything.
func writeMapWorkload(t *testing.T, env *Env, writeMap bool) {
	tryChild := func(txn *Txn) {
		t.Helper()
		if !writeMap {
			return
		}
		if _, err := env.BeginTxn(txn, 0); !errors.Is(err, format.BadTxn) {
			t.Fatalf("nested transaction with MDB_WRITEMAP: %v, want MDB_BAD_TXN", err)
		}
	}
	txn := beginW(t, env)
	tryChild(txn)
	plain, err := txn.OpenDBI([]byte("plain"), format.Create)
	must(t, err)
	dups, err := txn.OpenDBI([]byte("dups"), format.Create|format.DupSort)
	must(t, err)
	for i := range 1500 {
		n := 20 + i%90
		if i%40 == 0 {
			n = 3000 + i
		}
		must(t, txn.Put(plain, fmt.Appendf(nil, "k%05d", i), writeMapValue(i, n), 0))
	}
	tryChild(txn)
	for k := range 20 {
		for d := range 30 {
			must(t, txn.Put(dups, fmt.Appendf(nil, "d%02d", k), fmt.Appendf(nil, "x%03d", d), 0))
		}
	}
	must(t, txn.Commit())

	txn = beginW(t, env)
	for i := 0; i < 1500; i += 3 {
		must(t, txn.Del(plain, fmt.Appendf(nil, "k%05d", i), nil))
	}
	tryChild(txn)
	for i := 1; i < 1500; i += 40 {
		must(t, txn.Put(plain, fmt.Appendf(nil, "k%05d", i), writeMapValue(i, 5000), 0))
	}
	must(t, txn.Commit())

	must(t, env.SetMapSize(32<<20))

	// Spills (C 1.0 with MDB_WRITEMAP never spills; the port spills as
	// without the flag).
	env.SetDirtyLimit(16)
	txn = beginW(t, env)
	for i := 1500; i < 4000; i++ {
		must(t, txn.Put(plain, fmt.Appendf(nil, "k%05d", i), writeMapValue(i, 30+i%200), 0))
	}
	tryChild(txn)
	must(t, txn.Drop(dups, true))
	must(t, txn.Commit())

	txn = beginW(t, env)
	must(t, txn.Put(plain, []byte("aborted"), []byte("x"), 0))
	tryChild(txn)
	txn.Abort()
}

// TestWriteMapLeavesTheSameFiles: the data file written with MDB_WRITEMAP
// is the one written without it (both formats, 1 KiB pages for 1.0).
func TestWriteMapLeavesTheSameFiles(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("MDB_WRITEMAP is refused for writing on OpenBSD")
	}
	for _, c := range []struct {
		f  format.Format
		ps int
	}{{format.V09, 0}, {format.V10, 0}, {format.V10, 1024}} {
		t.Run(fmt.Sprintf("%v/%d", c.f, c.ps), func(t *testing.T) {
			var files [2][]byte
			for i, flags := range []uint32{format.WriteMap, 0} {
				env, dir := openTest(t, c.f, Options{Flags: flags, MaxDBs: 4, PageSize: c.ps, MapSize: 16 << 20})
				if env.Flags()&format.WriteMap != flags {
					t.Fatalf("flags %#x with %#x requested", env.Flags(), flags)
				}
				writeMapWorkload(t, env, flags != 0)
				env.Close()
				b, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
				must(t, err)
				files[i] = b
			}
			if !bytes.Equal(files[0], files[1]) {
				t.Errorf("the data file written with MDB_WRITEMAP differs from the one without (lengths %d and %d)", len(files[0]), len(files[1]))
			}
		})
	}
}

// TestNestedTransactionsAreRefusedWithWriteMap: MDB_BAD_TXN, the parent
// untouched; without the flag, the same environment allows them.
func TestNestedTransactionsAreRefusedWithWriteMap(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("MDB_WRITEMAP is refused for writing on OpenBSD")
	}
	forFormats(t, func(t *testing.T, fm format.Format) {
		dir := t.TempDir()
		open := func(flags uint32) *Env {
			env, err := Open(dir, Options{Format: fm, Flags: flags | format.NoSync, OpenLock: OpenMemLock})
			must(t, err)
			return env
		}
		env := open(format.WriteMap)
		txn := beginW(t, env)
		must(t, txn.Put(MainDBI, []byte("a"), []byte("1"), 0))
		if _, err := env.BeginTxn(txn, 0); !errors.Is(err, format.BadTxn) {
			t.Fatalf("nested: %v, want MDB_BAD_TXN", err)
		}
		must(t, txn.Put(MainDBI, []byte("b"), []byte("2"), 0))
		must(t, txn.Commit())
		r := beginR(t, env)
		for k, want := range map[string]string{"a": "1", "b": "2"} {
			if v, err := r.Get(MainDBI, []byte(k)); err != nil || string(v) != want {
				t.Errorf("%s: %q, %v", k, v, err)
			}
		}
		r.Abort()
		env.Close()

		env = open(0)
		defer env.Close()
		txn = beginW(t, env)
		child, err := env.BeginTxn(txn, 0)
		must(t, err)
		must(t, child.Put(MainDBI, []byte("c"), []byte("3"), 0))
		must(t, child.Commit())
		must(t, txn.Commit())
	})
}

// TestWriteMapFlagAsC: the flag is reported, cannot be changed
// (mdb_env_set_flags: not CHANGEABLE), and a read-only open drops it;
// MDB_MAPASYNC can be changed and changes nothing.
func TestWriteMapFlagAsC(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("MDB_WRITEMAP is refused for writing on OpenBSD")
	}
	dir := t.TempDir()
	env, err := Open(dir, Options{Format: format.V09, Flags: format.WriteMap, OpenLock: OpenMemLock})
	must(t, err)
	flags := env.Flags()
	if flags&format.WriteMap == 0 {
		t.Fatalf("flags %#x", flags)
	}
	for _, on := range []bool{false, true} {
		if err := env.SetFlags(format.WriteMap, on); !errors.Is(err, syscall.EINVAL) {
			t.Errorf("SetFlags(WriteMap, %v): %v, want EINVAL", on, err)
		}
	}
	if env.Flags() != flags {
		t.Errorf("flags %#x after the refused changes, want %#x", env.Flags(), flags)
	}
	must(t, env.SetFlags(format.MapAsync, true))
	if env.Flags()&format.MapAsync == 0 {
		t.Error("MDB_MAPASYNC not set")
	}
	must(t, env.Sync(false))
	must(t, env.Sync(true))
	putKV(t, env, "k", "v")
	env.Close()

	env, err = Open(dir, Options{Format: format.V09, Flags: format.WriteMap | format.ReadOnly, OpenLock: OpenMemLock})
	must(t, err)
	defer env.Close()
	if f := env.Flags(); f&format.WriteMap != 0 || f&format.ReadOnly == 0 {
		t.Errorf("read-only open: flags %#x", f)
	}
	beginR(t, env).Abort()
}

// TestWriteMapIsRefusedOnOpenBSD: an open for writing with the flag
// fails with ENOTSUP before any file is touched, with and without a lock
// file; without it, and read-only with it (dropped, as C does), the
// environment opens as anywhere else.
func TestWriteMapIsRefusedOnOpenBSD(t *testing.T) {
	if runtime.GOOS != "openbsd" {
		t.Skip("OpenBSD only")
	}
	forFormats(t, func(t *testing.T, fm format.Format) {
		dir := t.TempDir()
		for _, flags := range []uint32{format.WriteMap, format.WriteMap | format.NoLock} {
			if _, err := Open(dir, Options{Format: fm, Flags: flags, OpenLock: OpenMemLock}); !errors.Is(err, syscall.ENOTSUP) {
				t.Errorf("Open(%#x): %v, want ENOTSUP", flags, err)
			}
		}
		if names, _ := os.ReadDir(dir); len(names) != 0 {
			t.Errorf("the refused opens left %d files", len(names))
		}
		env, err := Open(dir, Options{Format: fm, OpenLock: OpenMemLock})
		must(t, err)
		txn := beginW(t, env)
		must(t, txn.Put(MainDBI, []byte("a"), []byte("1"), 0))
		child, err := env.BeginTxn(txn, 0)
		must(t, err)
		must(t, child.Put(MainDBI, []byte("b"), []byte("2"), 0))
		must(t, child.Commit())
		must(t, txn.Commit())
		env.Close()

		env, err = Open(dir, Options{Format: fm, Flags: format.WriteMap | format.ReadOnly, OpenLock: OpenMemLock})
		must(t, err)
		defer env.Close()
		if env.Flags()&format.WriteMap != 0 {
			t.Errorf("read-only open: flags %#x", env.Flags())
		}
		r := beginR(t, env)
		defer r.Abort()
		if v, err := r.Get(MainDBI, []byte("b")); err != nil || string(v) != "2" {
			t.Errorf("b: %q, %v", v, err)
		}
	})
}
