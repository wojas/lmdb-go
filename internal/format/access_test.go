package format

// The page and node accessors are written so that the compiler can prove
// their reads in range. Each must give exactly what the plain version
// (a sub-slice of the page or node per read) gave, on valid, damaged and
// truncated pages: the reference versions below are those, as they were.

import (
	"bytes"
	"math/rand"
	"testing"
)

// refHdr16 is Page.hdr16 as it was.
func refHdr16(p Page, field int) uint16 {
	off := p.L.PageHdr - 8 + field
	if off+2 > len(p.B) {
		return 0
	}
	return ne.Uint16(p.B[off:])
}

// refNode is Page.Node as it was, with NodeOffset and NumKeys on refHdr16.
func refNode(p Page, i int) (Node, bool) {
	if i < 0 || i >= p.L.NumKeys(refHdr16(p, fieldLower)) {
		return Node{}, false
	}
	v, ok := Get16(p.B, p.L.PageHdr+2*i)
	if !ok {
		return Node{}, false
	}
	off := int(v) + p.L.PtrBase
	if off > len(p.B)-NodeSize {
		return Node{}, false
	}
	return Node{p.B[off:], p.L}, true
}

func refField(n Node, off int) uint16 {
	if len(n.B) < NodeSize {
		return 0
	}
	return ne.Uint16(n.B[off:])
}

// refDataSize is Node.DataSize as it was: mn_lo and mn_hi read apart.
func refDataSize(n Node) int {
	return int(uint32(refField(n, nodeLo)) | uint32(refField(n, nodeHi))<<16)
}

// refChildPgno is Node.ChildPgno as it was.
func refChildPgno(n Node) uint64 {
	return uint64(refField(n, nodeLo)) | uint64(refField(n, nodeHi))<<16 | uint64(refField(n, nodeFlags))<<32
}

// refKeyAndData is Node.KeyAndData as it was.
func refKeyAndData(n Node) (key, data []byte, ok bool) {
	k := int(refField(n, nodeKSize))
	off := n.L.NodeDataOffset(k)
	sz := refDataSize(n)
	if off > len(n.B) || sz > len(n.B)-off {
		return nil, nil, false
	}
	return n.B[NodeSize : NodeSize+k : NodeSize+k], n.B[off : off+sz : off+sz], true
}

// refInlineData is Node.InlineData as it was.
func refInlineData(n Node) ([]byte, bool) {
	off := n.L.NodeDataOffset(int(refField(n, nodeKSize)))
	sz := refDataSize(n)
	if off > len(n.B) || sz > len(n.B)-off {
		return nil, false
	}
	return n.B[off : off+sz : off+sz], true
}

// sameSlice reports whether a and b are the same view of the same memory
// (both nil, or the same start, length and capacity).
func sameSlice(a, b []byte) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) || cap(a) != cap(b) {
		return false
	}
	if cap(a) == 0 {
		return true
	}
	return &a[:1][0] == &b[:1][0]
}

// damagedPage is a page of l of a random size (sometimes shorter than its
// header) with random pointers, key sizes and data sizes: some nodes are
// valid, most are not.
func damagedPage(rng *rand.Rand, l *Layout) []byte {
	size := rng.Intn(600)
	if rng.Intn(8) == 0 {
		size = rng.Intn(l.PageHdr + 4)
	}
	p := make([]byte, size)
	for i := range p {
		if rng.Intn(3) == 0 {
			p[i] = byte(rng.Intn(256))
		} else {
			p[i] = byte(rng.Intn(4))
		}
	}
	if size >= l.PageHdr {
		// mp_lower: up to the page's end and a little beyond; flags a
		// leaf or a branch most of the time.
		Put16(p, l.LowerOffset(), uint16(l.EmptyLower()+2*rng.Intn((size-l.PageHdr)/2+4)))
		if rng.Intn(4) != 0 {
			Put16(p, l.FlagsOffset(), []uint16{PLeaf, PBranch, PLeaf | PSubp}[rng.Intn(3)])
		}
		for o := l.PageHdr; o+2 <= size && o < l.PageHdr+40; o += 2 {
			v := rng.Intn(size + 16)
			Put16(p, o, uint16(v))
			// Most nodes get a header with small sizes, near the end of
			// the page or past it.
			if n := v + l.PtrBase; n+NodeSize <= size && rng.Intn(4) != 0 {
				Put16(p, n+nodeLo, uint16(rng.Intn(64)))
				Put16(p, n+nodeHi, uint16(rng.Intn(8)/7))
				Put16(p, n+nodeKSize, uint16(rng.Intn(40)))
			}
		}
	}
	return p
}

func TestAccessorsDamaged(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	var nodes, withData int
	for _, l := range []*Layout{LayoutV09, LayoutV10} {
		for iter := 0; iter < 30000; iter++ {
			p := MakePage(damagedPage(rng, l), l)
			for f := 0; f < 8; f += 2 {
				if got, want := p.hdr16(f), refHdr16(p, f); got != want {
					t.Fatalf("%v page %d: hdr16(%d) %d, reference %d", l.Format, iter, f, got, want)
				}
			}
			for i := -2; i < 24; i++ {
				n1, ok1 := p.Node(i)
				n2, ok2 := refNode(p, i)
				if ok1 != ok2 || !sameSlice(n1.B, n2.B) || n1.L != n2.L {
					t.Fatalf("%v page %d: Node(%d) %v, reference %v", l.Format, iter, i, ok1, ok2)
				}
				if !ok1 {
					continue
				}
				nodes++
				checkNodeRef(t, n1)
				if _, _, ok := n1.KeyAndData(); ok {
					withData++
				}
			}
		}
	}
	t.Logf("%d nodes, %d with data in the page", nodes, withData)
	if nodes < 50000 || withData < 5000 {
		t.Fatalf("%d nodes, %d with data in the page: too few to check much", nodes, withData)
	}
}

// TestNodeAccessorsShort runs the node accessors on node buffers of every
// length up to past a header, with random header fields.
func TestNodeAccessorsShort(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	for _, l := range []*Layout{LayoutV09, LayoutV10} {
		for iter := 0; iter < 20000; iter++ {
			b := make([]byte, rng.Intn(40))
			for i := range b {
				b[i] = byte(rng.Intn(256))
				if rng.Intn(2) == 0 {
					b[i] &= 0x1f
				}
			}
			checkNodeRef(t, Node{b, l})
		}
	}
}

// checkNodeRef compares node n's accessors with the reference versions.
func checkNodeRef(t *testing.T, n Node) {
	t.Helper()
	if got, want := n.DataSize(), refDataSize(n); got != want {
		t.Fatalf("DataSize %d, reference %d (node %x)", got, want, n.B[:min(len(n.B), 8)])
	}
	if got, want := n.ChildPgno(), refChildPgno(n); got != want {
		t.Fatalf("ChildPgno %d, reference %d", got, want)
	}
	k1, d1, ok1 := n.KeyAndData()
	k2, d2, ok2 := refKeyAndData(n)
	if ok1 != ok2 || !sameSlice(k1, k2) || !sameSlice(d1, d2) {
		t.Fatalf("KeyAndData (%x %x %v), reference (%x %x %v)", k1, d1, ok1, k2, d2, ok2)
	}
	i1, ok1 := n.InlineData()
	i2, ok2 := refInlineData(n)
	if ok1 != ok2 || !sameSlice(i1, i2) {
		t.Fatalf("InlineData (%x %v), reference (%x %v)", i1, ok1, i2, ok2)
	}
	if ok1 && !bytes.Equal(i1, d1) {
		t.Fatal("InlineData and KeyAndData disagree")
	}
}
