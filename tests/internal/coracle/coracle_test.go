// Tests of the oracle lookup: InteropBin in both layouts of cargo's build
// directory.

package coracle

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestInteropBinInBothLayouts: the oracles of rlmdb's interop build are
// found in cargo's build directory before 1.100
// (build/rlmdb-interop-<hash>/out/bin) and in 1.100's
// (build/rlmdb-interop/<hash>/out/bin), the newest copy of the program
// winning (rlmdb a39bd24's built_files_in_both_layouts).
func TestInteropBinInBothLayouts(t *testing.T) {
	root := t.TempDir()
	build := filepath.Join(root, "target", "release", "build")
	old := filepath.Join(build, "rlmdb-interop-0123", "out", "bin")
	cur := filepath.Join(build, "rlmdb-interop", "4567", "out", "bin")
	touch := func(dir, name string, mtime time.Time) {
		t.Helper()
		p := filepath.Join(dir, Exe(name))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	touch(old, "writeops", now.Add(-time.Hour))
	touch(cur, "writeops", now)
	touch(old, "cpeer10", now)
	touch(cur, "cpeer10", now.Add(-time.Hour))
	touch(cur, "mdb_dump10", now)

	for _, c := range []struct{ want, dir string }{
		{"writeops", cur},   // newer in 1.100's layout
		{"cpeer10", old},    // newer in the old layout
		{"mdb_dump10", cur}, // only in 1.100's layout
		{"missing", ""},
	} {
		if got := InteropBin(root, c.want); got != c.dir {
			t.Errorf("InteropBin(%s) = %q, want %q", c.want, got, c.dir)
		}
	}
	if got := InteropBin("", "writeops"); got != "" {
		t.Errorf("InteropBin without a checkout = %q", got)
	}
}
