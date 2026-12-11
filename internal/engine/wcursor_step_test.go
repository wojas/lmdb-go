package engine

// Write cursors stepping in place (port of the test of rlmdb 9c6e2d30,
// c5f96b69 and 84bcf7cd in core/wcursor.rs): writeCursorGet's step in
// place (stepInPlace) gives the results and leaves the cursor state of
// the general path (writeCursorGetGeneral), in mixed sequences of steps,
// searches, puts and deletes through the transaction, another cursor and
// the cursor itself, with nested transactions and spilled pages, in trees
// without duplicates, with duplicates (single items, sub-pages, sub-DBs)
// and with fixed-size duplicates, in both formats.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"syscall"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// stepRng is xorshift64*, rlmdb's generator of these sequences.
type stepRng uint64

func (r *stepRng) below(n uint64) uint64 {
	x := uint64(*r)
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	*r = stepRng(x)
	return x * 0x2545_f491_4f6c_dd1d % n
}

// stepKind is the kind of tree a sequence runs on.
type stepKind int

const (
	// stepPlain: no duplicates; some values on overflow pages.
	stepPlain stepKind = iota
	// stepDups: MDB_DUPSORT; keys with one item, a sub-page, a sub-DB.
	stepDups
	// stepDupFixed: MDB_DUPSORT | MDB_DUPFIXED with 8-byte items.
	stepDupFixed
	// stepIntDupFixed: MDB_DUPSORT | MDB_DUPFIXED | MDB_INTEGERDUP with
	// 8-byte items; the sub-cursor's order becomes Clong.
	stepIntDupFixed
)

func (k stepKind) String() string {
	return [...]string{"plain", "dups", "dupfixed", "intdupfixed"}[k]
}

// stepKey is key i: 6 to 60 bytes, ordered by i.
func stepKey(i uint64) []byte {
	k := []byte(fmt.Sprintf("k%05d", i))
	n := 6 + int(i%19)*3
	return append(k, bytes.Repeat([]byte{'.'}, n-len(k))...)
}

// stepValue is a value for kind: mostly small, for stepPlain sometimes as
// large as a page (on overflow pages).
func stepValue(kind stepKind, r *stepRng, pageSize int) []byte {
	switch kind {
	case stepPlain:
		if r.below(40) == 0 {
			return bytes.Repeat([]byte{'o'}, pageSize)
		}
		return bytes.Repeat([]byte{'v'}, int(r.below(200)))
	case stepDups:
		v := binary.BigEndian.AppendUint64(nil, r.below(1<<20))
		return append(v, bytes.Repeat([]byte{'d'}, int(r.below(50)))...)
	}
	return binary.BigEndian.AppendUint64(nil, r.below(1<<20))
}

// getGeneral is writeCursorGet without its step in place: the same checks,
// then always the general path (rlmdb's cursor_get_reference).
func getGeneral(c *Cursor, key []byte, op format.CursorOp) ([]byte, []byte, error) {
	t := c.txn.active()
	if t.w.flags&txnFinished != 0 {
		return nil, nil, syscall.EINVAL
	}
	slot, err := t.cursorSlot(c.id)
	if err != nil {
		return nil, nil, err
	}
	if err := t.checkUsable(); err != nil {
		return nil, nil, err
	}
	switch op {
	case format.GetCurrent, format.FirstDup, format.LastDup, format.GetMultiple:
	default:
		if err := t.checkCursorDB(slot); err != nil {
			return nil, nil, err
		}
	}
	return t.writeCursorGetGeneral(c, slot, key, nil, op)
}

// stepGot is a cursor operation's result, copied.
func stepGot(k, v []byte, err error) string {
	if err != nil {
		return "err " + err.Error()
	}
	return fmt.Sprintf("%q %q", k, v)
}

// sameCursorSlots fails unless the cursors of a and b are in the same
// state (sameSlots; the walks are part of it).
func sameCursorSlots(t *testing.T, txn *Txn, what string, a, b *Cursor) {
	t.Helper()
	ta := txn.active()
	sa, err := ta.cursorSlot(a.id)
	must(t, err)
	sb, err := ta.cursorSlot(b.id)
	must(t, err)
	sameSlots(t, ta, what, sa, sb)
}

// copyCursorSlot gives cursor to the state of cursor from, after an
// operation that changed the tree through from.
func copyCursorSlot(t *testing.T, txn *Txn, from, to *Cursor) {
	t.Helper()
	ta := txn.active()
	sf, err := ta.cursorSlot(from.id)
	must(t, err)
	st, err := ta.cursorSlot(to.id)
	must(t, err)
	src, dst := &ta.w.cursors.slots[sf], &ta.w.cursors.slots[st]
	dst.main = src.main
	dst.x = src.x
	dst.x.c.db = dbRef{sub: true, i: st}
}

var stepOps = [...]format.CursorOp{format.Next, format.Prev, format.NextDup, format.PrevDup, format.NextNoDup, format.PrevNoDup}

// stepMixedOps runs count random operations on txn and returns how many
// steps were taken in place. Cursor a steps through Cursor.Get (in place
// where it can), cursor b takes the same step from the same state through
// the general path; both must give the same result and end in the same
// state. Searches run on both; changes go through the transaction,
// through a third cursor c and through a itself (b then takes a's state);
// with nest, nested transactions are committed or aborted.
func stepMixedOps(t *testing.T, txn *Txn, db DBI, kind stepKind, r *stepRng, cs [3]*Cursor,
	nkeys uint64, count int, nest bool) uint64 {
	a, b, c := cs[0], cs[1], cs[2]
	ps := txn.env.PageSize()
	at := txn.active()
	var fast uint64
	for i := 0; i < count; i++ {
		var what string
		switch x := r.below(100); {
		case x < 70:
			op := stepOps[r.below(6)]
			what = fmt.Sprintf("%v %v step %d", kind, op, i)
			before := at.w.stepsInPlace
			got := stepGot(a.Get(nil, nil, op))
			fast += at.w.stepsInPlace - before
			if want := stepGot(getGeneral(b, nil, op)); got != want {
				t.Fatalf("%s: %s in place, %s through the general path", what, got, want)
			}
		case x < 76:
			k := stepKey(r.below(nkeys))
			var key []byte
			var op format.CursorOp
			switch r.below(5) {
			case 0:
				op = format.First
			case 1:
				op = format.Last
			case 2:
				op = format.GetCurrent
			case 3:
				key, op = k, format.Set
			default:
				key, op = k, format.SetRange
			}
			what = fmt.Sprintf("%v %v op %d", kind, op, i)
			got := stepGot(a.Get(key, nil, op))
			if want := stepGot(getGeneral(b, key, op)); got != want {
				t.Fatalf("%s: %s, %s through the general path", what, got, want)
			}
		case x < 86:
			what = "put"
			must(t, txn.Put(db, stepKey(r.below(nkeys)), stepValue(kind, r, ps), 0))
		case x < 92:
			what = "del"
			err := txn.Del(db, stepKey(r.below(nkeys)), nil)
			if err != nil && err != format.NotFound {
				t.Fatal(err)
			}
		case x < 96:
			what = "through c"
			k := stepKey(r.below(nkeys))
			if _, _, err := c.Get(k, nil, format.SetRange); err == nil {
				if r.below(2) == 0 {
					must(t, c.Del(0))
				} else {
					must(t, c.Put(k, stepValue(kind, r, ps), 0))
				}
			} else if err != format.NotFound {
				t.Fatal(err)
			}
		case x < 99 || !nest:
			what = "through a"
			_, _, err := getGeneral(a, nil, format.GetCurrent)
			if err == nil && r.below(2) == 0 {
				must(t, a.Del(0))
			} else {
				must(t, a.Put(stepKey(r.below(nkeys)), stepValue(kind, r, ps), 0))
			}
			copyCursorSlot(t, txn, a, b)
		default:
			what = "nested"
			commit := r.below(2) == 0
			child, err := txn.env.BeginTxn(txn, 0)
			must(t, err)
			fast += stepMixedOps(t, child, db, kind, r, cs, nkeys, 200, false)
			if commit {
				must(t, child.Commit())
			} else {
				child.Abort()
			}
		}
		sameCursorSlots(t, txn, what, a, b)
	}
	return fast
}

// TestStepsInPlaceMatchTheGeneralPath: rlmdb's
// steps_in_place_match_the_general_path.
func TestStepsInPlaceMatchTheGeneralPath(t *testing.T) {
	configs := []struct {
		fm format.Format
		ps int
	}{{format.V09, 0}, {format.V10, 4096}, {format.V10, 512}}
	for _, cf := range configs {
		for _, kind := range []stepKind{stepPlain, stepDups, stepDupFixed, stepIntDupFixed} {
			t.Run(fmt.Sprintf("%v-%d/%v", cf.fm, cf.ps, kind), func(t *testing.T) {
				stepMixedMatch(t, cf.fm, cf.ps, kind)
			})
		}
	}
}

func stepMixedMatch(t *testing.T, fm format.Format, ps int, kind stepKind) {
	env, _ := openTest(t, fm, Options{MaxDBs: 2, MapSize: 256 << 20, PageSize: ps})
	flags := map[stepKind]uint32{
		stepPlain:       0,
		stepDups:        format.DupSort,
		stepDupFixed:    format.DupSort | format.DupFixed,
		stepIntDupFixed: format.DupSort | format.DupFixed | format.IntegerDup,
	}[kind]
	r := stepRng(0x9e37_79b9_7f4a_7c15 ^ uint64(kind) ^ uint64(env.PageSize()))
	const nkeys = 3000
	txn := beginW(t, env)
	db, err := txn.OpenDBI([]byte("db"), flags|format.Create)
	must(t, err)
	for i := uint64(0); i < nkeys; i++ {
		// In a tree with duplicates every 50th key gets many duplicates
		// (a sub-DB), the others one or a few.
		dups := uint64(1)
		if kind != stepPlain {
			if i%50 == 7 {
				dups = 300
			} else {
				dups = 1 + r.below(4)
			}
		}
		for d := uint64(0); d < dups; d++ {
			must(t, txn.Put(db, stepKey(i), stepValue(kind, &r, env.PageSize()), 0))
		}
	}
	must(t, txn.Commit())

	var fast uint64
	for round := 0; round < 3; round++ {
		spill := round == 2
		if spill {
			// Spilled pages: a dirty list small enough for the trees to
			// outgrow it, also on 16 KiB pages. No nested transactions
			// here: they would have to fit in the list too, or fail with
			// MDB_TXN_FULL.
			env.SetDirtyLimit(32)
		}
		txn := beginW(t, env)
		var cs [3]*Cursor
		for i := range cs {
			cs[i], err = txn.OpenCursor(db)
			must(t, err)
			_, _, err = cs[i].Get(nil, nil, format.First)
			must(t, err)
		}
		fast += stepMixedOps(t, txn, db, kind, &r, cs, nkeys, 4000, !spill)
		if spill && len(txn.w.spilled) == 0 {
			t.Fatal("nothing spilled")
		}
		must(t, txn.Commit())
	}
	// The steps were really taken in place.
	if fast <= 1000 {
		t.Fatalf("%d steps in place", fast)
	}
}
