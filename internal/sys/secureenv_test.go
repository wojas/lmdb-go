package sys

import (
	"os"
	"testing"
)

// TestSecureGetenvUnprivileged: a test process runs without extra
// privileges, so SecureGetenv reads the environment as os.LookupEnv does.
// (That a setuid process reads nothing needs a setuid binary, which tests
// cannot make.) rlmdb's secure_var_in_an_unprivileged_process.
func TestSecureGetenvUnprivileged(t *testing.T) {
	if RunsPrivileged() {
		t.Fatal("the test process runs privileged")
	}
	t.Setenv("LMDB_TEST_SECURE_VAR", "x")
	if v, ok := SecureGetenv("LMDB_TEST_SECURE_VAR"); !ok || v != "x" {
		t.Errorf("SecureGetenv: %q, %v", v, ok)
	}
	if _, ok := SecureGetenv("RLMDB_NO_SUCH_VARIABLE_EVER"); ok {
		t.Error("SecureGetenv found an unset variable")
	}
	path, ok := os.LookupEnv("PATH")
	if v, ok2 := SecureGetenv("PATH"); v != path || ok2 != ok {
		t.Errorf("SecureGetenv(PATH) = %q, %v; os.LookupEnv: %q, %v", v, ok2, path, ok)
	}
}
