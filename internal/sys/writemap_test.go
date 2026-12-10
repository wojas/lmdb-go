package sys

import (
	"errors"
	"runtime"
	"syscall"
	"testing"
)

// TestCheckWriteMap: the MDB_WRITEMAP policy, refused on OpenBSD and
// accepted elsewhere (rlmdb os::tests::write_map_policy).
func TestCheckWriteMap(t *testing.T) {
	err := CheckWriteMap()
	if runtime.GOOS == "openbsd" {
		if !errors.Is(err, syscall.ENOTSUP) {
			t.Errorf("CheckWriteMap: %v, want ENOTSUP", err)
		}
	} else if err != nil {
		t.Errorf("CheckWriteMap: %v", err)
	}
}
