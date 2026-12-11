package lmdb

// A lock-file path that names another file (rlmdb
// tests/robust_lockfile.rs, robust_lockfile_not_a_lock_file; rlmdb
// KNOWN_C_BUGS.md row 80). Not in lmdb-go v1's tests.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// openBothAlone opens the environment in dir read-write and then read-only,
// each alone (so exclusively), and returns both results.
func openBothAlone(dir string, f Format) [2]error {
	var errs [2]error
	errs[0] = withEnv(dir, f, 0, func(env *Env) error {
		if err := env.Update(func(txn *Txn) error {
			return txn.Put(txn.mainDBI(), []byte("after"), []byte("after"), 0)
		}); err != nil {
			return err
		}
		return env.View(func(txn *Txn) error {
			v, err := txn.Get(txn.mainDBI(), []byte("after"))
			if err == nil && string(v) != "after" {
				err = fmt.Errorf("read %q back", v)
			}
			return err
		})
	})
	errs[1] = withEnv(dir, f, Readonly, func(env *Env) error {
		return env.View(func(txn *Txn) error {
			_, err := txn.Get(txn.mainDBI(), []byte("key0"))
			return err
		})
	})
	return errs
}

// withEnv opens the environment in dir with flags, runs fn and closes it.
func withEnv(dir string, f Format, flags uint, fn func(*Env) error) error {
	env, err := NewEnv()
	if err != nil {
		return err
	}
	defer env.Close()
	if err := env.SetFormat(f); err != nil {
		return err
	}
	if err := env.Open(dir, testFlags(flags), 0o644); err != nil {
		return err
	}
	return fn(env)
}

// mainDBI is the main database's handle (OpenRoot without the error).
func (txn *Txn) mainDBI() DBI {
	dbi, _ := txn.OpenRoot(0)
	return dbi
}

// The exclusive opener sets up the lock file only if the file is empty,
// starts with the lock file's magic (of either version) or has a header of
// zeros. Any other file is refused with MDB_INVALID and is not changed,
// also when lock.mdb is a symlink to it (C overwrites it, rlmdb
// KNOWN_C_BUGS.md row 80).
func TestLockFileThatIsNotOne(t *testing.T) {
	requireLockFile(t)
	for _, f := range []Format{V09, V10} {
		t.Run(f.String(), func(t *testing.T) {
			tmp := t.TempDir()
			dir := filepath.Join(tmp, "env")
			create := func(dir string, f Format) {
				t.Helper()
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := withEnv(dir, f, 0, func(env *Env) error {
					return env.Update(func(txn *Txn) error {
						return txn.Put(txn.mainDBI(), []byte("key0"), []byte("v"), 0)
					})
				}); err != nil {
					t.Fatal(err)
				}
			}
			create(dir, f)
			lock := filepath.Join(dir, "lock.mdb")
			other := bytes.Repeat([]byte("precious, not a lock file\n"), 400)
			write := func(path string, b []byte) {
				t.Helper()
				if err := os.WriteFile(path, b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			refused := func(what, target string, content []byte) {
				t.Helper()
				for i, err := range openBothAlone(dir, f) {
					mode := [...]string{"read-write", "read-only"}[i]
					if !IsErrno(err, Invalid) {
						t.Fatalf("%s (%s): %v, want MDB_INVALID", what, mode, err)
					}
					now, err := os.ReadFile(target)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(now, content) {
						t.Fatalf("%s (%s): the file changed", what, mode)
					}
				}
			}
			works := func(what string) {
				t.Helper()
				for i, err := range openBothAlone(dir, f) {
					if err != nil {
						t.Fatalf("%s (%s): %v", what, [...]string{"read-write", "read-only"}[i], err)
					}
				}
			}

			// A plain file with other content, also a short one.
			for _, content := range [][]byte{other, {1}, []byte("\x00\x00\x00\x00\x00x")} {
				write(lock, content)
				refused("other file", lock, content)
			}
			// Empty, all zeros of a table's size, all zeros shorter than
			// the header (the magic was never written).
			for _, n := range []int{0, 8192 * 4, 40, 3} {
				write(lock, make([]byte, n))
				works(fmt.Sprintf("%d zero bytes", n))
			}
			// A lock file of the other format that nobody uses.
			otherFormat := V10
			if f == V10 {
				otherFormat = V09
			}
			otherEnv := filepath.Join(tmp, "other")
			create(otherEnv, otherFormat)
			b, err := os.ReadFile(filepath.Join(otherEnv, "lock.mdb"))
			if err != nil {
				t.Fatal(err)
			}
			write(lock, b)
			works("lock file of the other format")

			if runtime.GOOS == "windows" {
				return
			}
			// A symlink to a file with other content.
			victim := filepath.Join(tmp, "victim")
			write(victim, other)
			symlink := func(target string) {
				t.Helper()
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, lock); err != nil {
					t.Fatal(err)
				}
			}
			symlink(victim)
			refused("symlink to another file", victim, other)
			// A symlink to a valid lock file of another environment, and
			// to an empty file.
			symlink(filepath.Join(otherEnv, "lock.mdb"))
			works("symlink to another environment's lock file")
			empty := filepath.Join(tmp, "empty")
			write(empty, nil)
			symlink(empty)
			works("symlink to an empty file")
		})
	}
}
