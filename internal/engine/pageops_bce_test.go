package engine

// deleteNode's pointer loop is written so that the compiler can prove its
// reads in range. It must leave exactly the bytes (and return exactly
// what) the plain loop did, on valid and damaged pages: refDeleteNode is
// that loop, as it was.

import (
	"bytes"
	"math/rand"
	"slices"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// refDeleteNode is deleteNode as it was before its loop was rewritten.
func refDeleteNode(l *format.Layout, p []byte, indx, ksize int) bool {
	numkeys := numKeys(l, p)
	if indx >= numkeys {
		return false
	}
	pflags := pFlags(l, p)
	if pflags&format.PLeaf2 != 0 {
		x := numkeys - 1 - indx
		base := l.PageHdr + indx*ksize
		end := base + ksize + x*ksize
		if end > len(p) || ksize < 1 {
			return false
		}
		copy(p[base:], p[base+ksize:end])
		leaf2Count(l, p, -1, ksize)
		return true
	}
	nodeOfs, ok := ptrAt(l, p, indx)
	if !ok {
		return false
	}
	sz, ok := nodeSizeAt(l, p, nodeOfs, pflags&format.PLeaf != 0)
	if !ok {
		return false
	}
	first := l.PageHdr
	if first+2*numkeys > len(p) {
		return false
	}
	below := nodeOfs - l.PtrBase
	j := 0
	for i := 0; i < numkeys; i++ {
		if i == indx {
			continue
		}
		v := int(hdr16(p, first+2*i))
		if v < below {
			v += sz
		}
		format.Put16(p, first+2*j, uint16(v))
		j++
	}
	base := pUpper(l, p)
	if base > nodeOfs || nodeOfs+sz > len(p) {
		return false
	}
	copy(p[base+sz:], p[base:nodeOfs])
	setLower(l, p, pLower(l, p)-2)
	setUpper(l, p, base+sz)
	return true
}

// randomLeaf builds a page of l and size ps, a leaf or a branch, with
// random keys and data.
func randomLeaf(rng *rand.Rand, l *format.Layout, ps int, branch bool) []byte {
	p := make([]byte, ps)
	flags := format.PLeaf
	if branch {
		flags = format.PBranch
	}
	format.PageBuilder{B: p, L: l}.Init(3, flags)
	for n := 0; ; n++ {
		k := make([]byte, rng.Intn(24))
		rng.Read(k)
		body := nodeBody{kind: bodyInline, inline: make([]byte, rng.Intn(40))}
		size := format.Even(format.NodeSize + l.NodeKeyLen(len(k)) + l.NodeDataLen(len(body.inline)))
		if branch {
			body = nodeBody{kind: bodyBranch, pgno: rng.Uint64() >> 16}
			size = format.Even(format.NodeSize + l.NodeKeyLen(len(k)))
		}
		if size > sizeLeft(l, p)-2 {
			return p
		}
		if _, ok := insertNode(l, p, rng.Intn(n+1), size, k, 0, body); !ok {
			panic("insertNode")
		}
	}
}

// TestDeleteNodeDamaged deletes nodes of valid pages, of valid pages with
// a few bytes changed (pointers, header fields, node headers) and of
// truncated pages, with deleteNode and refDeleteNode: the same result and
// the same bytes.
func TestDeleteNodeDamaged(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	var done, refused int
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		for iter := 0; iter < 6000; iter++ {
			page := randomLeaf(rng, l, 256+rng.Intn(1024), iter%4 == 0)
			switch iter % 3 {
			case 1: // a few random bytes anywhere
				for n := rng.Intn(4) + 1; n > 0; n-- {
					page[rng.Intn(len(page))] = byte(rng.Intn(256))
				}
			case 2: // a damaged pointer, mp_lower or mp_upper
				off := l.PageHdr + 2*rng.Intn(numKeys(l, page)+1)
				switch rng.Intn(3) {
				case 0:
					off = l.LowerOffset()
				case 1:
					off = l.UpperOffset()
				}
				if off+2 <= len(page) {
					format.Put16(page, off, uint16(rng.Intn(len(page)+64)))
				}
			}
			if rng.Intn(6) == 0 {
				page = page[:rng.Intn(len(page))]
			}
			n := numKeys(l, page)
			for q := 0; q < 4; q++ {
				indx := rng.Intn(n + 2)
				ksize := rng.Intn(16)
				a, b := slices.Clone(page), slices.Clone(page)
				ok1 := deleteNode(l, a, indx, ksize)
				ok2 := refDeleteNode(l, b, indx, ksize)
				if ok1 != ok2 || !bytes.Equal(a, b) {
					t.Fatalf("%v page %d, delete %d of %d: %v, reference %v; bytes equal %v",
						l.Format, iter, indx, n, ok1, ok2, bytes.Equal(a, b))
				}
				if ok1 {
					done++
				} else {
					refused++
				}
			}
		}
	}
	if done < 10000 || refused < 3000 {
		t.Fatalf("%d deletes, %d refused: too few of one to check much", done, refused)
	}
}

// BenchmarkDeleteNode deletes the middle node of a full 4 KiB leaf (16-byte
// keys and values, as in lmdb-bench) until half of the nodes are gone, from
// a fresh copy of the page each round; ns/op is per delete.
func BenchmarkDeleteNode(b *testing.B) {
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		b.Run(l.Format.String(), func(b *testing.B) {
			mp, n := benchPage(b, l, false)
			p := make([]byte, len(mp.B))
			left := 0
			b.ResetTimer()
			for range b.N {
				if left <= n/2 {
					copy(p, mp.B)
					left = n
				}
				if !deleteNode(l, p, left/2, 0) {
					b.Fatal("deleteNode")
				}
				left--
			}
		})
	}
}
