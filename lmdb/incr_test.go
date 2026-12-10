package lmdb

// Incremental backups (incr.go): Env.IncrDump, IncrDumpFD and IncrLoadFD
// through files, pipes and descriptors, with and without a lock file, and
// their errors. Not in lmdb-go v1, which has no such API. The engine's
// tests (internal/engine/incr_test.go, after rlmdb's tests/incr_dump.rs)
// cover the dump and the load in depth; tests/engine and tests/lockfile
// compare them with C LMDB 1.0.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// incrCases are the environment shapes of the incremental-backup tests.
func incrCases() []uint {
	if testFlags(0)&NoLock != 0 {
		return []uint{NoLock}
	}
	return []uint{0, NoLock}
}

// openIncr opens a new LMDB 1.0 environment in dir with flags.
func openIncr(t *testing.T, dir string, flags uint) *Env {
	t.Helper()
	env, err := NewEnv()
	must(t, err)
	must(t, env.SetFormat(V10))
	must(t, env.SetMaxDBs(4))
	must(t, env.SetMapSize(64<<20))
	must(t, env.Open(dir, flags|NoSync, 0o644))
	t.Cleanup(func() { env.Close() })
	return env
}

// incrPuts commits n transactions of a few puts each, with a value on
// overflow pages now and then, starting at key number from.
func incrPuts(t *testing.T, env *Env, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		must(t, env.Update(func(txn *Txn) error {
			db, err := txn.OpenDBI("db", Create)
			if err != nil {
				return err
			}
			for j := 0; j < 5; j++ {
				v := bytes.Repeat([]byte{byte(i)}, 10+j)
				if j == 4 && i%3 == 0 {
					v = bytes.Repeat([]byte{byte(i)}, 9000)
				}
				if err := txn.Put(db, []byte(fmt.Sprintf("k%04d-%d", i, j)), v, 0); err != nil {
					return err
				}
			}
			return nil
		}))
	}
}

func incrLastTxnID(t *testing.T, env *Env) uintptr {
	t.Helper()
	info, err := env.Info()
	must(t, err)
	return uintptr(info.LastTxnID)
}

func incrData(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "data.mdb"))
	must(t, err)
	return b
}

// incrLoadFile loads the dump file path into env.
func incrLoadFile(t *testing.T, env *Env, path string) error {
	t.Helper()
	f, err := os.Open(path)
	must(t, err)
	defer f.Close()
	return env.IncrLoadFD(f.Fd())
}

func wantOpErr(t *testing.T, err error, op string, errno error) {
	t.Helper()
	var e *OpError
	if !errors.As(err, &e) || e.Op != op || !errors.Is(err, errno) {
		t.Fatalf("got %v, want %s: %v", err, op, errno)
	}
}

// TestEnv_IncrDump: a copy, a dump to a file and a dump to a descriptor
// since it, loaded from a file and from a pipe, restore the source byte
// for byte, which reads as the source.
func TestEnv_IncrDump(t *testing.T) {
	for _, flags := range incrCases() {
		t.Run(fmt.Sprintf("flags=%#x", flags), func(t *testing.T) {
			dir := t.TempDir()
			srcDir := filepath.Join(dir, "src")
			baseDir := filepath.Join(dir, "base")
			must(t, os.Mkdir(srcDir, 0o755))
			must(t, os.Mkdir(baseDir, 0o755))
			src := openIncr(t, srcDir, flags)
			incrPuts(t, src, 0, 10)
			must(t, src.Copy(baseDir))
			t0 := incrLastTxnID(t, src)
			incrPuts(t, src, 10, 10)
			d1 := filepath.Join(dir, "d1")
			must(t, src.IncrDump(d1, t0))
			t1 := incrLastTxnID(t, src)
			incrPuts(t, src, 20, 10)
			d2 := filepath.Join(dir, "d2")
			f, err := os.Create(d2)
			must(t, err)
			must(t, src.IncrDumpFD(f.Fd(), t1))
			must(t, f.Close())
			t2 := incrLastTxnID(t, src)
			// Nothing since t2.
			var buf bytes.Buffer
			r, w, err := os.Pipe()
			must(t, err)
			must(t, src.IncrDumpFD(w.Fd(), t2))
			w.Close()
			buf.ReadFrom(r)
			r.Close()
			if buf.Len() != 0 {
				t.Fatalf("a dump since the last transaction holds %d bytes", buf.Len())
			}
			must(t, src.Close())

			base := openIncr(t, baseDir, flags)
			must(t, incrLoadFile(t, base, d1))
			// The second dump through a pipe.
			data, err := os.ReadFile(d2)
			must(t, err)
			r, w, err = os.Pipe()
			must(t, err)
			go func() {
				w.Write(data)
				w.Close()
			}()
			must(t, base.IncrLoadFD(r.Fd()))
			r.Close()
			if got := incrLastTxnID(t, base); got != t2 {
				t.Fatalf("last txnid %d, want %d", got, t2)
			}
			must(t, base.View(func(txn *Txn) error {
				if txn.ID() != t2 {
					t.Errorf("read at %d, want %d", txn.ID(), t2)
				}
				db, err := txn.OpenDBI("db", 0)
				if err != nil {
					return err
				}
				st, err := txn.Stat(db)
				if err == nil && st.Entries != 150 {
					t.Errorf("%d entries, want 150", st.Entries)
				}
				return err
			}))
			must(t, base.Close())
			a, b := incrData(t, baseDir), incrData(t, srcDir)
			n := min(len(a), len(b))
			if !bytes.Equal(a[:n], b[:n]) || bytes.ContainsFunc(a[n:], func(r rune) bool { return r != 0 }) || bytes.ContainsFunc(b[n:], func(r rune) bool { return r != 0 }) {
				t.Fatal("the restored file differs from the source")
			}
		})
	}
}

// TestEnv_IncrDump_errors: what the three calls return where they cannot
// work.
func TestEnv_IncrDump_errors(t *testing.T) {
	bad := ^uintptr(0)
	badErr := syscall.Errno(syscall.EBADF)
	if runtime.GOOS == "windows" {
		badErr = 6 // ERROR_INVALID_HANDLE
	}
	exists := syscall.Errno(syscall.EEXIST)
	if runtime.GOOS == "windows" {
		exists = 80 // ERROR_FILE_EXISTS
	}
	dir := t.TempDir()
	env := openIncr(t, dir, testFlags(0))
	incrPuts(t, env, 0, 3)
	last := incrLastTxnID(t, env)

	// An unusable descriptor: the error of the first write or read; a dump
	// with nothing to write writes nothing.
	must(t, env.IncrDumpFD(bad, last))
	wantOpErr(t, env.IncrDumpFD(bad, 0), "mdb_env_incr_dumpfd", badErr)
	wantOpErr(t, env.IncrLoadFD(bad), "mdb_env_incr_loadfd", badErr)
	// The dump file must not exist.
	out := filepath.Join(t.TempDir(), "dump")
	must(t, env.IncrDump(out, 0))
	wantOpErr(t, env.IncrDump(out, 0), "mdb_env_incr_dump", exists)
	// A read transaction pins a snapshot.
	txn, err := env.BeginTxn(nil, Readonly)
	must(t, err)
	wantOpErr(t, incrLoadFile(t, env, out), "mdb_env_incr_loadfd", syscall.EBUSY)
	// A reset one may stay.
	txn.Reset()
	must(t, incrLoadFile(t, env, out))
	must(t, txn.Renew())
	if txn.ID() != last {
		t.Fatalf("renewed at %d, want %d", txn.ID(), last)
	}
	txn.Abort()
	// A malformed dump.
	cut := filepath.Join(t.TempDir(), "cut")
	data, err := os.ReadFile(out)
	must(t, err)
	must(t, os.WriteFile(cut, data[:len(data)-100], 0o644))
	wantOpErr(t, incrLoadFile(t, env, cut), "mdb_env_incr_loadfd", syscall.EIO)

	// LMDB 0.9 environments have no per-page txnid.
	env09, err := NewEnv()
	must(t, err)
	defer env09.Close()
	must(t, env09.SetFormat(V09))
	dir09 := t.TempDir()
	must(t, env09.Open(dir09, testFlags(0), 0o644))
	out09 := filepath.Join(t.TempDir(), "dump09")
	wantOpErr(t, env09.IncrDump(out09, 0), "mdb_env_incr_dump", syscall.ENOTSUP)
	if _, err := os.Stat(out09); !os.IsNotExist(err) {
		t.Fatalf("the dump file of a 0.9 environment: %v", err)
	}
	wantOpErr(t, env09.IncrDumpFD(bad, 0), "mdb_env_incr_dumpfd", syscall.ENOTSUP)
	wantOpErr(t, env09.IncrLoadFD(bad), "mdb_env_incr_loadfd", syscall.ENOTSUP)

	// Not open, closed.
	fresh, err := NewEnv()
	must(t, err)
	if err := fresh.IncrDump(out09, 0); err != errNotOpen {
		t.Fatalf("not open: %v", err)
	}
	if err := fresh.IncrLoadFD(bad); err != errNotOpen {
		t.Fatalf("not open: %v", err)
	}
	fresh.Close()
	if err := fresh.IncrDumpFD(bad, 0); err != errClosed {
		t.Fatalf("closed: %v", err)
	}
}

// TestEnv_IncrLoadFD_writeTxn: a write transaction of the environment
// makes the load fail with EBUSY (it would wait for itself otherwise).
func TestEnv_IncrLoadFD_writeTxn(t *testing.T) {
	dir := t.TempDir()
	env := openIncr(t, dir, testFlags(0))
	incrPuts(t, env, 0, 3)
	out := filepath.Join(t.TempDir(), "dump")
	must(t, env.IncrDump(out, 0))
	must(t, env.UpdateLocked(func(txn *Txn) error {
		wantOpErr(t, incrLoadFile(t, env, out), "mdb_env_incr_loadfd", syscall.EBUSY)
		return nil
	}))
	must(t, incrLoadFile(t, env, out))
}
