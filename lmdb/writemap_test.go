package lmdb

import (
	"runtime"
	"testing"
)

// TestWriteMapNested: with WriteMap, nested transactions are refused with
// BadTxn as C 0.9 refuses them (lmdb-go v1: "Incompatible with nested
// transactions"); the parent stays usable and commits. rlmdb a3e2d28.
func TestWriteMapNested(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("WriteMap is refused for writing on OpenBSD")
	}
	env := setupFlags(t, WriteMap)
	defer clean(env, t)
	err := env.Update(func(txn *Txn) error {
		if err := txn.Put(1, []byte("a"), []byte("1"), 0); err != nil {
			return err
		}
		if _, err := env.BeginTxn(txn, 0); !IsErrno(err, BadTxn) {
			t.Errorf("BeginTxn with a parent: %v, want MDB_BAD_TXN", err)
		}
		err := txn.Sub(func(*Txn) error {
			t.Error("Sub ran its function")
			return nil
		})
		if !IsErrno(err, BadTxn) {
			t.Errorf("Sub: %v, want MDB_BAD_TXN", err)
		}
		return txn.Put(1, []byte("b"), []byte("2"), 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"a": "1", "b": "2"} {
		err := env.View(func(txn *Txn) error {
			v, err := txn.Get(1, []byte(k))
			if err == nil && string(v) != want {
				t.Errorf("%s: %q, want %q", k, v, want)
			}
			return err
		})
		if err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
}
