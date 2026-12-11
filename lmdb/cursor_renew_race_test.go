package lmdb

// Cursors of a reset read transaction renewed onto another transaction
// while another goroutine goes on using the reset one (rlmdb 9f032fc1's
// cursor_renew_race): Cursor.Renew must not touch the old transaction's
// list of cursors, which DetachAll emptied at the reset. Run with -race.

import (
	"sync"
	"testing"
)

func TestCursor_Renew_detachedFromResetTxn(t *testing.T) {
	env := setup(t)
	defer clean(env, t)
	db, err := openRoot(env, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Update(func(txn *Txn) error { return txn.Put(db, []byte("k"), []byte("v"), 0) }); err != nil {
		t.Fatal(err)
	}
	old, err := env.BeginTxn(nil, Readonly)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Abort()
	const n = 50
	cursors := make([]*Cursor, n)
	for i := range cursors {
		if cursors[i], err = old.OpenCursor(db); err != nil {
			t.Fatal(err)
		}
	}
	old.Reset()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		// The cursors move to a transaction of this goroutine.
		defer wg.Done()
		mine, err := env.BeginTxn(nil, Readonly)
		if err != nil {
			t.Error(err)
			return
		}
		defer mine.Abort()
		for _, c := range cursors {
			if err := c.Renew(mine); err != nil {
				t.Error(err)
				return
			}
			if _, _, err := c.Get(nil, nil, First); err != nil {
				t.Error(err)
			}
			c.Close()
		}
	}()
	go func() {
		// The old transaction goes on in this one.
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := old.Renew(); err != nil {
				t.Error(err)
				return
			}
			c, err := old.OpenCursor(db)
			if err != nil {
				t.Error(err)
				return
			}
			c.Close()
			old.Reset()
		}
	}()
	wg.Wait()
}
