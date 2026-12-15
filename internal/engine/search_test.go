package engine

// searchPage's loop for the default order compares the first 8 bytes of
// both keys as integers before it calls bytes.Compare. Its results must be
// those of the generic loop with bytes.Compare (the same probes, the same
// signs), on sorted and unsorted pages (the probe sequence decides what an
// unsorted page yields), branch and leaf pages, and keys shorter than,
// equal to and sharing prefixes of 8 bytes.

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

func TestSearchPageMemnPrefix(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := []byte{0, 1, 'a', 'b', 0x7f, 0x80, 0xff}
	key := func() []byte {
		k := make([]byte, 1+rng.Intn(20))
		// Few symbols: many keys share their first 8 bytes.
		for i := range k {
			k[i] = alphabet[rng.Intn(len(alphabet))]
		}
		if rng.Intn(4) == 0 {
			copy(k, "prefix--")
		}
		return k
	}
	generic := format.Custom(bytes.Compare)
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		for iter := 0; iter < 2000; iter++ {
			flags := uint16(format.PLeaf)
			if iter%3 == 0 {
				flags = format.PBranch
			}
			p := make([]byte, 4096)
			format.PageBuilder{B: p, L: l}.Init(3, flags)
			keys := make([][]byte, rng.Intn(60))
			for i := range keys {
				keys[i] = key()
			}
			if iter%2 == 0 {
				// Sorted, as a valid page is (a branch page's first key is
				// not compared).
				for i := 1; i < len(keys); i++ {
					for j := i; j > 0 && bytes.Compare(keys[j-1], keys[j]) > 0; j-- {
						keys[j-1], keys[j] = keys[j], keys[j-1]
					}
				}
			}
			for i, k := range keys {
				body := nodeBody{kind: bodyInline, inline: []byte("v")}
				size := format.Even(format.NodeSize + l.NodeKeyLen(len(k)) + 1)
				if flags == format.PBranch {
					body = nodeBody{kind: bodyBranch, pgno: uint64(10 + i)}
					size = format.Even(format.NodeSize + l.NodeKeyLen(len(k)))
				}
				if _, ok := insertNode(l, p, i, size, k, 0, body); !ok {
					t.Fatalf("insertNode %d", i)
				}
			}
			mp := format.MakePage(p, l)
			for q := 0; q < 20; q++ {
				k := key()
				if q%4 == 0 && len(keys) > 0 {
					k = keys[rng.Intn(len(keys))]
				}
				i1, f1, e1, err1 := searchPage(mp, format.Memn, 0, k)
				i2, f2, e2, err2 := searchPage(mp, generic, 0, k)
				if i1 != i2 || f1 != f2 || e1 != e2 || err1 != err2 {
					t.Fatalf("%v page %d, key %q: Memn (%d %v %v %v), bytes.Compare (%d %v %v %v)",
						l.Format, iter, k, i1, f1, e1, err1, i2, f2, e2, err2)
				}
			}
		}
	}
}

// searchMemnSliced is searchPage's loop for the default order as it was
// before searchMemn8 (sub-slices of the page instead of loadAt): the
// reference searchMemn8 must match on every page, damaged ones included.
func searchMemnSliced(mp format.Page, key []byte) (int, bool, bool, error) {
	nkeys := mp.NumKeys()
	low, high := 1, nkeys-1
	if mp.IsLeaf() {
		low = 0
	}
	i, rc := 0, 0
	b, base, pb := mp.B, mp.L.PageHdr, mp.L.PtrBase
	var key8 uint64
	hasKey8 := len(key) >= 8
	if hasKey8 {
		key8 = binary.BigEndian.Uint64(key)
	}
	for low <= high {
		i = (low + high) >> 1
		p := base + 2*i
		if p+2 > len(b) {
			return 0, false, false, format.Corrupted
		}
		off := int(binary.NativeEndian.Uint16(b[p:])) + pb
		if off+format.NodeSize > len(b) {
			return 0, false, false, format.Corrupted
		}
		s := off + format.NodeSize
		ks := int(binary.NativeEndian.Uint16(b[off+6:]))
		if ks > len(b)-s {
			return 0, false, false, format.Corrupted
		}
		nk := b[s : s+ks]
		if hasKey8 && len(nk) >= 8 {
			if v := binary.BigEndian.Uint64(nk); v != key8 {
				if key8 > v {
					low, rc = i+1, 1
				} else {
					high, rc = i-1, -1
				}
				continue
			}
		}
		if rc = bytes.Compare(key, nk); rc == 0 {
			break
		}
		if rc > 0 {
			low = i + 1
		} else {
			high = i - 1
		}
	}
	if rc > 0 {
		i++
	}
	return i, i < nkeys, rc == 0 && nkeys > 0, nil
}

// TestSearchPageMemnDamaged runs searchPage's default-order loop on pages
// with random pointers, key sizes and bounds (some valid, most not) and on
// buffers shorter than a page, against searchMemnSliced: the same index,
// flags and errors, and no read outside the buffer (run it with -race,
// whose pointer checks cover searchMemn8's loads).
func TestSearchPageMemnDamaged(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	var damaged, exact, other int
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		for iter := 0; iter < 20000; iter++ {
			size := 64 + rng.Intn(512)
			p := make([]byte, size)
			flags := uint16(format.PLeaf)
			if iter%3 == 0 {
				flags = format.PBranch
			}
			format.PageBuilder{B: p, L: l}.Init(3, flags)
			// mp_lower: up to the page's end and a little beyond.
			lower := l.PageHdr + 2*rng.Intn((size-l.PageHdr)/2+4)
			format.Put16(p, l.LowerOffset(), uint16(lower-l.PtrBase))
			for o := l.PageHdr; o+2 <= size && o < lower; o += 2 {
				format.Put16(p, o, uint16(rng.Intn(size+16)))
			}
			// Random bytes elsewhere: key sizes, keys.
			for o := lower; o < size; o++ {
				if rng.Intn(4) == 0 {
					p[o] = byte(rng.Intn(256))
				} else {
					p[o] = byte(rng.Intn(3))
				}
			}
			mp := format.MakePage(p, l)
			for q := 0; q < 8; q++ {
				k := make([]byte, rng.Intn(20))
				for j := range k {
					k[j] = byte(rng.Intn(3))
				}
				i1, f1, e1, err1 := searchPage(mp, format.Memn, 0, k)
				i2, f2, e2, err2 := searchMemnSliced(mp, k)
				if i1 != i2 || f1 != f2 || e1 != e2 || err1 != err2 {
					t.Fatalf("%v page %d, key %x: (%d %v %v %v), reference (%d %v %v %v)",
						l.Format, iter, k, i1, f1, e1, err1, i2, f2, e2, err2)
				}
				switch {
				case err1 != nil:
					damaged++
				case e1:
					exact++
				default:
					other++
				}
			}
		}
	}
	// The pages must reach every outcome, or the test checks little.
	if damaged < 1000 || exact < 100 || other < 1000 {
		t.Fatalf("outcomes: %d damaged, %d exact, %d other", damaged, exact, other)
	}
}
