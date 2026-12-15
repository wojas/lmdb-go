package engine

// Micro-benchmarks of the page accessors on the hot paths, on in-cache
// pages: the step of a cursor scan (itemInLeaf), the read of a leaf's
// data after a search (nodeRead's InlineData) and a branch node's child
// (pageSearchRoot, descend). Each iteration reads every item of the page
// once, so ns/op divided by the page's item count is the cost of one.

import (
	"encoding/binary"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// benchPage builds a 4 KiB leaf (or branch) page of l full of 16-byte keys
// and 16-byte values, as the scans of lmdb-bench see them.
func benchPage(tb testing.TB, l *format.Layout, branch bool) (format.Page, int) {
	p := make([]byte, 4096)
	flags := format.PLeaf
	if branch {
		flags = format.PBranch
	}
	format.PageBuilder{B: p, L: l}.Init(3, flags)
	val := make([]byte, 16)
	n := 0
	for ; ; n++ {
		k := binary.BigEndian.AppendUint64(make([]byte, 8, 16), uint64(n))
		body := nodeBody{kind: bodyInline, inline: val}
		size := format.Even(format.NodeSize + l.NodeKeyLen(len(k)) + l.NodeDataLen(len(val)))
		if branch {
			body = nodeBody{kind: bodyBranch, pgno: uint64(100 + n)}
			size = format.Even(format.NodeSize + l.NodeKeyLen(len(k)))
		}
		if size > sizeLeft(l, p)-2 {
			break
		}
		if _, ok := insertNode(l, p, n, size, k, 0, body); !ok {
			tb.Fatal("insertNode")
		}
	}
	return format.MakePage(p, l), n
}

var benchSink int

func BenchmarkItemInLeaf(b *testing.B) {
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		b.Run(l.Format.String(), func(b *testing.B) {
			mp, n := benchPage(b, l, false)
			b.ReportMetric(float64(n), "items")
			s := 0
			b.ResetTimer()
			for range b.N {
				for i := 0; i < n; i++ {
					k, d, ok := itemInLeaf(mp, i, 0, 0)
					if !ok {
						b.Fatal(i)
					}
					s += len(k) + len(d)
				}
			}
			benchSink = s
		})
	}
}

func BenchmarkNodeInlineData(b *testing.B) {
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		b.Run(l.Format.String(), func(b *testing.B) {
			mp, n := benchPage(b, l, false)
			s := 0
			b.ResetTimer()
			for range b.N {
				for i := 0; i < n; i++ {
					leaf, ok := mp.Node(i)
					if !ok {
						b.Fatal(i)
					}
					d, ok := leaf.InlineData()
					if !ok {
						b.Fatal(i)
					}
					s += len(d)
				}
			}
			benchSink = s
		})
	}
}

func BenchmarkNodeChild(b *testing.B) {
	for _, l := range []*format.Layout{format.LayoutV09, format.LayoutV10} {
		b.Run(l.Format.String(), func(b *testing.B) {
			mp, n := benchPage(b, l, true)
			s := 0
			b.ResetTimer()
			for range b.N {
				for i := 0; i < n; i++ {
					node, ok := mp.Node(i)
					if !ok {
						b.Fatal(i)
					}
					s += int(node.ChildPgno())
				}
			}
			benchSink = s
		})
	}
}
