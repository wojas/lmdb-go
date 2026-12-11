package sys

// Tests of the writable map (MDB_WRITEMAP): rlmdb os/mod.rs
// tests::map_pages.

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// TestWritableMapPages: a writable map hands out pages only inside the
// map and the file, past the meta pages; what is written through them is
// in the file, the meta pages are written with WriteMeta only (the txnid
// last, at an aligned offset), and Sync takes any range. A read-only map
// hands out nothing for writing.
func TestWritableMapPages(t *testing.T) {
	const ps = 4096
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "data.mdb"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := WriteAt(f, bytes.Repeat([]byte{1}, 4*ps), 0); err != nil {
		t.Fatal(err)
	}
	ro, err := MapData(f, 1<<20, false, 2*ps, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ro.WritablePage(2*ps, ps); ok {
		t.Error("a read-only map handed out a page for writing")
	}
	if ro.WriteMeta(16, []byte{9}, 1) || ro.Writable() {
		t.Error("a read-only map took a meta page write")
	}
	ro.Release()

	m, err := MapData(f, 1<<20, false, 2*ps, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Release()
	for _, c := range []struct {
		off, n int
		why    string
	}{
		{ps, ps, "a meta page"},
		{2 * ps, 0, "empty"},
		{3 * ps, 2 * ps, "past the file"},
		{1<<20 - 8, 16, "past the map"},
		{int(^uint(0) >> 1), 16, "overflowing"},
		{-ps, ps, "negative"},
	} {
		if _, ok := m.WritablePage(c.off, c.n); ok {
			t.Errorf("WritablePage(%d, %d) (%s) handed out", c.off, c.n, c.why)
		}
	}
	src, ok := m.Slice(3*ps, ps)
	if !ok {
		t.Fatal("page 3 refused")
	}
	page, ok := m.WritablePage(2*ps, ps)
	if !ok {
		t.Fatal("page 2 refused")
	}
	if Overlap(page, src) || !Overlap(page, page[ps-1:]) || Overlap(page, nil) {
		t.Error("Overlap")
	}
	if wide, ok := m.WritablePage(2*ps, 2*ps); !ok || !Overlap(wide, src) {
		t.Error("a run over pages 2 and 3 refused or not overlapping page 3")
	}
	if page[0] != 1 {
		t.Fatalf("page 2 reads %d, want 1", page[0])
	}
	for i := range page {
		page[i] = 7
	}
	if !m.WriteMeta(8, []byte{9, 9, 9, 9, 9, 9, 9, 9}, 0x0102030405060708) {
		t.Fatal("WriteMeta at 8 refused")
	}
	if m.WriteMeta(2*ps-8, []byte{9}, 1) {
		t.Error("WriteMeta past the meta pages taken")
	}
	if m.WriteMeta(12, nil, 1) {
		t.Error("WriteMeta of an unaligned txnid taken")
	}
	if err := m.Sync(0, 1<<30, true); err != nil {
		t.Fatalf("Sync, async: %v", err)
	}
	if err := m.Sync(5, 4*ps, false); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := m.Sync(1<<20+ps, ps, false); err != nil {
		t.Fatalf("Sync past the map: %v", err)
	}
	back := make([]byte, ps)
	if _, err := ReadAt(f, back, 2*ps); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back, bytes.Repeat([]byte{7}, ps)) {
		t.Error("the page written through the map is not in the file")
	}
	if _, err := ReadAt(f, back[:24], 0); err != nil {
		t.Fatal(err)
	}
	want := []byte{1, 1, 1, 1, 1, 1, 1, 1, 9, 9, 9, 9, 9, 9, 9, 9}
	want = binary.NativeEndian.AppendUint64(want, 0x0102030405060708)
	if !bytes.Equal(back[:24], want) {
		t.Errorf("meta bytes %x, want %x", back[:24], want)
	}
}
