package engine

// MDB_WRITEMAP (rlmdb tests/write_map.rs): the dirty pages of a write
// transaction are pages of a writable map, and the data file is extended
// to the map size and never shortened. What the flag changes through the
// API is C's (mdb_txn_begin, mdb_env_open, mdb_env_set_flags): nested
// transactions are refused with MDB_BAD_TXN (C 0.9's code), the flag
// cannot be changed on an open environment, and a read-only open drops it.
// The pages themselves are checked against C elsewhere: in lock step with
// C 0.9 and C 1.0 writing with the flag (tests/engine
// TestDifferential09WriteMap, TestDifferential10WriteMap), and with C and
// Go processes that write one environment through their maps
// (tests/lockfile TestInteropWriteMapWriters).

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// writeMapValue is value i of length n.
func writeMapValue(i, n int) []byte {
	b := fmt.Appendf(make([]byte, 0, n), "v%05d-", i)
	for len(b) < n {
		b = append(b, byte('a'+i%26))
	}
	return b[:n]
}

// writeMapFileLen is the length of the data file in dir.
func writeMapFileLen(t *testing.T, dir string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "data.mdb"))
	must(t, err)
	return fi.Size()
}

// extendedToMap reports whether opening with MDB_WRITEMAP sets the data
// file to the map size, as C does: on Unix (ftruncate), and for 0.9 files
// on Windows (C 0.9's SetEndOfFile, also without the flag). A 1.0 file on
// Windows grows with the pages written, as with C 1.0's reserved section.
func extendedToMap(f format.Format) bool { return runtime.GOOS != "windows" || f == format.V09 }

// plainShorterThanMap reports whether opening without MDB_WRITEMAP leaves
// the data file shorter than the map: everywhere but for 0.9 files on
// Windows.
func plainShorterThanMap(f format.Format) bool { return runtime.GOOS != "windows" || f == format.V10 }

// openWriteMapTest opens the environment in dir with flags (no MDB_NOSYNC
// added), 16 MiB of map unless mapSize.
func openWriteMapTest(t *testing.T, dir string, f format.Format, ps int, mapSize int64, flags uint32) *Env {
	t.Helper()
	if mapSize == 0 {
		mapSize = 16 << 20
	}
	env, err := Open(dir, Options{Format: f, PageSize: ps, MapSize: mapSize, MaxDBs: 4, Flags: flags, OpenLock: OpenMemLock})
	must(t, err)
	return env
}

// writeMapWorkload is rlmdb's workload: puts (overflow values and an
// MDB_RESERVE put among them), deletes, a database dropped, a map resize,
// a transaction that spills (a low dirty limit; with the flag only 0.9
// spills, taking the pages that became dirty last, as C 0.9 does), an
// aborted one. With writeMap, every write transaction also tries a nested
// one, which must be refused without changing anything.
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
	b, err := txn.PutReserve(plain, []byte("reserved"), 5000, 0)
	must(t, err)
	copy(b, writeMapValue(7, 5000))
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

	// Deep trees of small pages need more room per operation.
	if env.PageSize() < 4096 {
		env.SetDirtyLimit(256)
	} else {
		env.SetDirtyLimit(16)
	}
	txn = beginW(t, env)
	for i := 1500; i < 4000; i++ {
		must(t, txn.Put(plain, fmt.Appendf(nil, "k%05d", i), writeMapValue(i, 30+i%200), 0))
	}
	for i := 1600; i < 3900; i += 7 {
		must(t, txn.Del(plain, fmt.Appendf(nil, "k%05d", i), nil))
	}
	tryChild(txn)
	must(t, txn.Drop(dups, true))
	must(t, txn.Commit())

	txn = beginW(t, env)
	must(t, txn.Put(plain, []byte("aborted"), []byte("x"), 0))
	tryChild(txn)
	txn.Abort()
}

// writeMapContents is the contents of the workload's database "plain";
// "dups" must be gone.
func writeMapContents(t *testing.T, env *Env) [][2]string {
	t.Helper()
	txn := beginR(t, env)
	plain, err := txn.OpenDBI([]byte("plain"), 0)
	must(t, err)
	if _, err := txn.OpenDBI([]byte("dups"), 0); err == nil {
		t.Error("dups was dropped, but opens")
	}
	txn.Abort()
	return scan(t, env, plain)
}

// writeMapBoth runs the workload with and without MDB_WRITEMAP (extra
// flags on both) and checks: both hold the same data; the data file with
// the flag is as long as its map, 32 MiB after the resize (where C sets it
// to the map size, extendedToMap); a later read-only open of it reads the
// same. rlmdb's both.
func writeMapBoth(t *testing.T, f format.Format, ps int, extra uint32) {
	wm, plain := t.TempDir(), t.TempDir()
	env := openWriteMapTest(t, wm, f, ps, 0, format.WriteMap|extra)
	if env.Flags()&format.WriteMap == 0 {
		t.Fatalf("flags %#x without MDB_WRITEMAP", env.Flags())
	}
	writeMapWorkload(t, env, true)
	with := writeMapContents(t, env)
	env.Close()
	env = openWriteMapTest(t, plain, f, ps, 0, extra)
	writeMapWorkload(t, env, false)
	without := writeMapContents(t, env)
	env.Close()
	if fmt.Sprint(with) != fmt.Sprint(without) {
		t.Fatalf("the contents differ: %d items with the flag, %d without", len(with), len(without))
	}
	if n := writeMapFileLen(t, wm); extendedToMap(f) && n != 32<<20 {
		t.Errorf("data file of %d bytes, want the map size %d", n, 32<<20)
	}
	env = openWriteMapTest(t, wm, f, 0, 0, format.ReadOnly)
	defer env.Close()
	if again := writeMapContents(t, env); fmt.Sprint(again) != fmt.Sprint(without) {
		t.Error("a read-only open reads other contents")
	}
	mustAudit(t, env)
}

// TestWriteMapWorkload: the same work with and without the flag leaves
// the same data, LMDB 0.9 and 1.0, the latter also with pages smaller than
// the OS's and every commit synced (the msync of the meta page then
// starts on an OS page; C 1.0 fails there, rlmdb KNOWN_C_BUGS.md row 85),
// and with MDB_MAPASYNC (rlmdb write_map_v09, write_map_v10).
func TestWriteMapWorkload(t *testing.T) {
	for _, c := range []struct {
		f     format.Format
		ps    int
		flags uint32
	}{
		{format.V09, 0, format.NoSync},
		{format.V10, 0, format.NoSync},
		{format.V10, 1024, 0},
		{format.V10, 256, format.MapAsync},
	} {
		t.Run(fmt.Sprintf("%v/%d/%#x", c.f, c.ps, c.flags), func(t *testing.T) { writeMapBoth(t, c.f, c.ps, c.flags) })
	}
}

// TestWriteMapFileIsExtendedNeverShortened: with the flag the data file is
// extended to the map size when the environment is opened and when the
// map grows, and never shortened (C's ftruncate would shorten it, rlmdb
// KNOWN_C_BUGS.md row 57); without the flag it keeps its length. A 1.0
// file on Windows grows with the pages written instead (extendedToMap),
// never shortened either. rlmdb file_is_extended_never_shortened.
func TestWriteMapFileIsExtendedNeverShortened(t *testing.T) {
	forFormats(t, func(t *testing.T, f format.Format) {
		dir := t.TempDir()
		fill := func(env *Env, from int) {
			t.Helper()
			txn := beginW(t, env)
			for i := from; i < from+200; i++ {
				must(t, txn.Put(MainDBI, fmt.Appendf(nil, "k%05d", i), writeMapValue(i, 100), 0))
			}
			must(t, txn.Commit())
		}
		env := openWriteMapTest(t, dir, f, 0, 0, format.NoSync)
		fill(env, 0)
		env.Close()
		short := writeMapFileLen(t, dir)
		if plainShorterThanMap(f) {
			if short >= 16<<20 {
				t.Fatalf("without the flag: %d bytes", short)
			}
		} else if short != 16<<20 {
			t.Fatalf("without the flag: %d bytes, want %d", short, 16<<20)
		}
		last := short
		check := func(mapSize int64) {
			t.Helper()
			n := writeMapFileLen(t, dir)
			if extendedToMap(f) {
				if want := max(mapSize, last); n != want {
					t.Fatalf("data file of %d bytes, want %d", n, want)
				}
			} else if n < last {
				t.Fatalf("data file shortened from %d to %d bytes", last, n)
			}
			last = n
		}
		env = openWriteMapTest(t, dir, f, 0, 0, format.WriteMap)
		check(16 << 20)
		must(t, env.SetMapSize(24<<20))
		check(24 << 20)
		fill(env, 200)
		check(24 << 20)
		// A smaller map: the file keeps its length.
		must(t, env.SetMapSize(20<<20))
		check(20 << 20)
		fill(env, 400)
		env.Close()
		env = openWriteMapTest(t, dir, f, 0, 8<<20, format.WriteMap)
		if env.MapSize() != 8<<20 {
			t.Fatalf("map size %d, want %d", env.MapSize(), 8<<20)
		}
		check(8 << 20)
		fill(env, 600)
		env.Close()

		env = openWriteMapTest(t, dir, f, 0, 0, format.ReadOnly)
		defer env.Close()
		if n := len(scan(t, env, MainDBI)); n != 800 {
			t.Errorf("%d entries, want 800", n)
		}
	})
}

// TestWriteMapReadersKeepTheirSnapshots: read transactions of other
// goroutines keep their snapshots while a write transaction writes through
// the map, commits, aborts and spills: every read transaction sees the
// values of one generation only, and one held from the start sees the
// first generation to the end. rlmdb readers_keep_their_snapshots.
func TestWriteMapReadersKeepTheirSnapshots(t *testing.T) {
	const keys = 400
	key := func(i int) []byte { return fmt.Appendf(nil, "key%04d", i) }
	genValue := func(g, i int) []byte {
		n := 60
		if i%50 == 0 {
			n = 3000
		}
		b := fmt.Appendf(make([]byte, 0, n), "g%04d-", g)
		for len(b) < n {
			b = append(b, byte('a'+i%26))
		}
		return b
	}
	genOf := func(v []byte) int {
		var g int
		fmt.Sscanf(string(v[1:5]), "%d", &g)
		return g
	}
	forFormats(t, func(t *testing.T, f format.Format) {
		env := openWriteMapTest(t, t.TempDir(), f, 0, 0, format.WriteMap|format.NoSync)
		defer env.Close()
		env.SetDirtyLimit(32)
		txn := beginW(t, env)
		for i := range keys {
			must(t, txn.Put(MainDBI, key(i), genValue(0, i), 0))
		}
		must(t, txn.Commit())
		held := beginR(t, env)
		defer held.Abort()
		var stop atomic.Bool
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				seen := 0
				for !stop.Load() {
					r, err := env.BeginTxn(nil, format.ReadOnly)
					if err != nil {
						errs <- err
						return
					}
					c, err := r.OpenCursor(MainDBI)
					if err != nil {
						r.Abort()
						errs <- err
						return
					}
					g, i := -1, 0
					for {
						k, v, err := c.Get(nil, nil, format.Next)
						if err == format.NotFound {
							break
						}
						if err != nil {
							errs <- err
							break
						}
						if g < 0 {
							g = genOf(v)
						}
						if !bytes.Equal(k, key(i)) || !bytes.Equal(v, genValue(g, i)) {
							errs <- fmt.Errorf("item %d of generation %d: %q", i, g, k)
							break
						}
						i++
					}
					c.Close()
					r.Abort()
					if i != keys {
						errs <- fmt.Errorf("%d items, want %d", i, keys)
						return
					}
					seen++
				}
				if seen == 0 {
					errs <- errors.New("a reader saw no snapshot")
				}
			}()
		}
		for g := 1; g < 60; g++ {
			txn := beginW(t, env)
			for i := range keys {
				must(t, txn.Put(MainDBI, key(i), genValue(g, i), 0))
			}
			if g%5 == 0 {
				// Written through the map, then given up.
				for i := range keys {
					must(t, txn.Put(MainDBI, key(i), genValue(9999, i), 0))
				}
				txn.Abort()
			} else {
				must(t, txn.Commit())
			}
		}
		stop.Store(true)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		for i := range keys {
			v, err := held.Get(MainDBI, key(i))
			if err != nil || !bytes.Equal(v, genValue(0, i)) {
				t.Fatalf("the held reader's item %d: %q, %v", i, v, err)
			}
		}
		r := beginR(t, env)
		defer r.Abort()
		if v, err := r.Get(MainDBI, key(0)); err != nil || genOf(v) != 59 {
			t.Errorf("the last generation: %q, %v", v, err)
		}
	})
}

// TestWriteMapFailedMetaSyncIsFatal: a failed sync of the meta page that
// was written through the map fails the commit and makes the environment
// unusable in this process (MDB_PANIC); the page in the map is put back,
// so the next open finds the commit before it, as without the flag (rlmdb
// KNOWN_C_BUGS.md row 41). rlmdb failed_meta_sync_is_fatal.
func TestWriteMapFailedMetaSyncIsFatal(t *testing.T) {
	forFormats(t, func(t *testing.T, f format.Format) {
		dir := t.TempDir()
		env := openWriteMapTest(t, dir, f, 0, 0, format.WriteMap)
		putKV(t, env, "a", "1")
		txn := beginW(t, env)
		must(t, txn.Put(MainDBI, []byte("b"), []byte("2"), 0))
		env.FailNextMetaSync(syscall.EIO)
		if err := txn.Commit(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("commit: %v, want EIO", err)
		}
		if _, err := env.BeginTxn(nil, 0); err != format.Panic {
			t.Fatalf("a write transaction after the failure: %v, want MDB_PANIC", err)
		}
		env.Close()
		env = openWriteMapTest(t, dir, f, 0, 0, format.WriteMap)
		defer env.Close()
		r := beginR(t, env)
		defer r.Abort()
		if v, err := r.Get(MainDBI, []byte("a")); err != nil || string(v) != "1" {
			t.Errorf("a: %q, %v", v, err)
		}
		if v, err := r.Get(MainDBI, []byte("b")); err != format.NotFound {
			t.Errorf("b of the failed commit: %q, %v", v, err)
		}
	})
}

// TestNestedTransactionsAreRefusedWithWriteMap: MDB_BAD_TXN, the parent
// untouched; without the flag, the same environment allows them.
func TestNestedTransactionsAreRefusedWithWriteMap(t *testing.T) {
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
// MDB_MAPASYNC can be changed (commits then flush the map asynchronously),
// and Sync works with it either way.
func TestWriteMapFlagAsC(t *testing.T) {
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
