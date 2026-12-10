package lmdb

// The opt-in features and rlmdb's environment variables through the API
// (feature.go): rlmdb's C API tests of them (rlmdb-capi
// tests/c/capi_features.c: test_list, test_requests, test_variables),
// whose behaviour Env follows: a new Env reads the variables unless the
// program turns that off. The variables and the process default are
// process-wide: these tests are not parallel (t.Setenv refuses that) and
// reset both.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// testFeature is the feature of this build the tests use.
const testFeature = "split-freelist"

// clearFeatureVariables unsets rlmdb's variables and the process default
// for the test, and restores them after it.
func clearFeatureVariables(t *testing.T) {
	t.Helper()
	for _, name := range []string{FeaturesEnvVar, IgnoreEnvVar, DefaultFormatEnvVar} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	if err := SetDefaultFormat(FormatUnknown); err != nil {
		t.Fatal(err)
	}
}

// How a test Env is set up before Open.
const (
	plain = iota
	noVars
	enable
	disable
)

// openWith opens a new environment set up as setup says, and returns the
// error of Open and, if it succeeded, whether testFeature is on.
func openWith(t *testing.T, setup int) (bool, error) {
	t.Helper()
	env := newFeatureEnv(t, setup)
	defer env.Close()
	if err := env.Open(t.TempDir(), testFlags(0), 0o644); err != nil {
		return false, err
	}
	return featureEnabled(t, env), nil
}

// newFeatureEnv is a new Env set up as setup says.
func newFeatureEnv(t *testing.T, setup int) *Env {
	t.Helper()
	env, err := NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	switch setup {
	case noVars:
		err = env.ReadEnvironment(false)
	case enable:
		err = env.EnableFeature(testFeature)
	case disable:
		err = env.DisableFeature(testFeature)
	}
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// onWith is whether testFeature is on in a new environment set up as
// setup says.
func onWith(t *testing.T, setup int) bool {
	t.Helper()
	on, err := openWith(t, setup)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

// featureEnabled is env.FeatureEnabled(testFeature).
func featureEnabled(t *testing.T, env *Env) bool {
	t.Helper()
	on, err := env.FeatureEnabled(testFeature)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

// formatWith is the format of a new environment set up as setup says.
func formatWith(t *testing.T, setup int) Format {
	t.Helper()
	env := newFeatureEnv(t, setup)
	defer env.Close()
	if err := env.Open(t.TempDir(), testFlags(0), 0o644); err != nil {
		t.Fatal(err)
	}
	return env.Format()
}

// wantOpErr checks that err is an *OpError for op with the code want.
func wantOpErr(t *testing.T, err error, op string, want error) {
	t.Helper()
	var oe *OpError
	if !errors.As(err, &oe) || oe.Op != op || oe.Errno != want {
		t.Fatalf("%v, want %s: %v", err, op, want)
	}
}

func TestFeatures_list(t *testing.T) {
	list := Features()
	if len(list) != 1 || list[0] != (FeatureInfo{Name: testFeature, Default: FeatureOff}) {
		t.Fatalf("%+v", list)
	}
	state, err := FeatureDefault(testFeature)
	if err != nil || state != FeatureOff || state.String() != "off" {
		t.Fatal(state, err)
	}
	for _, name := range []string{"no-such-feature", "", "Split-Freelist", testFeature + "\xff", testFeature + " ", "-" + testFeature} {
		_, err := FeatureDefault(name)
		wantOpErr(t, err, "rlmdb_feature_default", UnknownFeature)
		if !IsErrno(err, UnknownFeature) {
			t.Fatal(err)
		}
	}
	if got := UnknownFeature.Error(); got != "RLMDB_UNKNOWN_FEATURE: Unknown feature" {
		t.Error(got)
	}
	if got := FeatureIsFixed.Error(); got != "RLMDB_FEATURE_IS_FIXED: Feature cannot be disabled" {
		t.Error(got)
	}
	// rlmdb's codes are Errnos also where a code becomes an error.
	for _, e := range []Errno{UnknownFeature, FeatureIsFixed} {
		var oe *OpError
		if err := _operrno("op", int(e)); !errors.As(err, &oe) || oe.Errno != e {
			t.Errorf("%d: %#v", e, err)
		}
	}
	for s, want := range map[FeatureState]string{FeatureOn: "on", FeatureFixed: "fixed", 7: "unknown"} {
		if s.String() != want {
			t.Error(s, want)
		}
	}
	if !strings.HasSuffix(VersionString(), "; features: "+testFeature+")") {
		t.Error(VersionString())
	}
}

func TestEnv_EnableFeature(t *testing.T) {
	clearFeatureVariables(t)
	env, err := NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	// Before Open: the default, then what the program asked for.
	if featureEnabled(t, env) {
		t.Fatal("on by default")
	}
	mustOK(t, env.EnableFeature(testFeature))
	if !featureEnabled(t, env) {
		t.Fatal("enabled")
	}
	mustOK(t, env.DisableFeature(testFeature))
	if featureEnabled(t, env) {
		t.Fatal("disabled")
	}
	mustOK(t, env.EnableFeature(testFeature))
	wantOpErr(t, env.EnableFeature("no-such-feature"), "rlmdb_env_enable_feature", UnknownFeature)
	wantOpErr(t, env.DisableFeature("no-such-feature"), "rlmdb_env_disable_feature", UnknownFeature)
	_, err = env.FeatureEnabled("no-such-feature")
	wantOpErr(t, err, "rlmdb_env_feature_enabled", UnknownFeature)
	// Nothing changed.
	if !featureEnabled(t, env) {
		t.Fatal("changed")
	}
	mustOK(t, env.ReadEnvironment(false))
	mustOK(t, env.ReadEnvironment(true))
	mustOK(t, env.Open(t.TempDir(), testFlags(0), 0o644))
	if !featureEnabled(t, env) {
		t.Fatal("open")
	}
	// After Open the settings are fixed.
	wantOpErr(t, env.EnableFeature(testFeature), "rlmdb_env_enable_feature", syscall.EINVAL)
	wantOpErr(t, env.DisableFeature(testFeature), "rlmdb_env_disable_feature", syscall.EINVAL)
	wantOpErr(t, env.ReadEnvironment(false), "rlmdb_env_read_environment", syscall.EINVAL)
	if !featureEnabled(t, env) {
		t.Fatal("changed after open")
	}
	env.Close()
	for _, err := range []error{env.EnableFeature(testFeature), env.DisableFeature(testFeature), env.ReadEnvironment(true)} {
		if err != errClosed {
			t.Fatal(err)
		}
	}
	if _, err := env.FeatureEnabled(testFeature); err != errClosed {
		t.Fatal(err)
	}

	if onWith(t, plain) || !onWith(t, enable) || onWith(t, disable) {
		t.Fatal("plain, enable, disable")
	}
}

func TestEnv_ReadEnvironment(t *testing.T) {
	clearFeatureVariables(t)
	// RLMDB_FEATURES, read at Open by default.
	t.Setenv(FeaturesEnvVar, testFeature)
	if !onWith(t, plain) || onWith(t, noVars) {
		t.Fatal("plain, noVars")
	}
	// Before Open the variable is not read yet.
	env := newFeatureEnv(t, plain)
	if featureEnabled(t, env) {
		t.Fatal("read before Open")
	}
	mustOK(t, env.Open(t.TempDir(), testFlags(0), 0o644))
	if !featureEnabled(t, env) {
		t.Fatal("not read at Open")
	}
	env.Close()
	// The program wins.
	if onWith(t, disable) {
		t.Fatal("disable")
	}
	t.Setenv(FeaturesEnvVar, "-"+testFeature)
	if onWith(t, plain) || !onWith(t, enable) {
		t.Fatal("-feature")
	}
	// Commas and whitespace; the last entry wins.
	t.Setenv(FeaturesEnvVar, " -"+testFeature+",\t"+testFeature+" ")
	if !onWith(t, plain) {
		t.Fatal("off, on")
	}
	t.Setenv(FeaturesEnvVar, testFeature+" -"+testFeature)
	if onWith(t, plain) {
		t.Fatal("on, off")
	}
	t.Setenv(FeaturesEnvVar, "")
	if onWith(t, plain) {
		t.Fatal("empty")
	}
	// A typo fails Open, before any file is made.
	t.Setenv(FeaturesEnvVar, testFeature+",splt-freelist")
	for _, setup := range []int{plain, enable} {
		_, err := openWith(t, setup)
		wantOpErr(t, err, "mdb_env_open", UnknownFeature)
	}
	if onWith(t, noVars) {
		t.Fatal("noVars")
	}
	dir := t.TempDir()
	env = newFeatureEnv(t, plain)
	wantOpErr(t, env.Open(dir, testFlags(0), 0o644), "mdb_env_open", UnknownFeature)
	env.Close()
	if _, err := os.Stat(filepath.Join(dir, "data.mdb")); !os.IsNotExist(err) {
		t.Fatal("a data file:", err)
	}

	// RLMDB_IGNORE_ENV: nothing is read, whatever the program asked.
	t.Setenv(FeaturesEnvVar, testFeature)
	t.Setenv(IgnoreEnvVar, "1")
	if onWith(t, plain) || !onWith(t, enable) {
		t.Fatal("ignored")
	}
	t.Setenv(FeaturesEnvVar, "no-such-feature")
	if onWith(t, plain) {
		t.Fatal("bad, ignored")
	}
	t.Setenv(FeaturesEnvVar, testFeature)
	// Empty means unset.
	t.Setenv(IgnoreEnvVar, "")
	if !onWith(t, plain) {
		t.Fatal("RLMDB_IGNORE_ENV empty")
	}
	os.Unsetenv(IgnoreEnvVar)
	os.Unsetenv(FeaturesEnvVar)

	// RLMDB_DEFAULT_FORMAT follows the same rules.
	t.Setenv(DefaultFormatEnvVar, "1.0")
	if formatWith(t, plain) != V10 || formatWith(t, noVars) != V09 {
		t.Fatal("RLMDB_DEFAULT_FORMAT")
	}
	env = newFeatureEnv(t, noVars)
	// 0.9's limit: the variable does not count before Open either.
	if env.MaxKeySize() != 511 {
		t.Fatal(env.MaxKeySize())
	}
	mustOK(t, env.ReadEnvironment(true))
	if env.MaxKeySize() <= 511 {
		t.Fatal(env.MaxKeySize())
	}
	env.Close()
	t.Setenv(IgnoreEnvVar, "yes")
	if formatWith(t, plain) != V09 {
		t.Fatal("RLMDB_DEFAULT_FORMAT, ignored")
	}
}

// mustOK fails the test on an error.
func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// splitIDs are the IDs of a write transaction that deletes 1000 values of
// 2000 bytes (two overflow pages each at 1 KiB pages) with split-freelist
// on or off: before is Txn.ID while it is open, prepared after Prepare,
// after the last txnid of Env.Info after the commit; and the error of
// Rollback of prepared then.
func splitIDs(t *testing.T, split bool) (before, prepared, after uintptr, rollback error) {
	t.Helper()
	env, err := NewEnv()
	mustOK(t, err)
	defer env.Close()
	mustOK(t, env.ReadEnvironment(false))
	mustOK(t, env.SetFormat(V10))
	mustOK(t, env.SetPageSize(1024))
	mustOK(t, env.SetMapSize(16<<20))
	if split {
		mustOK(t, env.EnableFeature(testFeature))
	}
	mustOK(t, env.Open(t.TempDir(), testFlags(NoSync), 0o644))
	key := func(k int) []byte { return []byte{byte(k >> 8), byte(k)} }
	value := make([]byte, 2000)
	mustOK(t, env.Update(func(txn *Txn) error {
		for k := range 1000 {
			if err := txn.Put(DBI(1), key(k), value, 0); err != nil {
				return err
			}
		}
		return nil
	}))
	mustOK(t, env.Update(func(txn *Txn) error {
		for k := range 1000 {
			if err := txn.Del(DBI(1), key(k), nil); err != nil {
				return err
			}
		}
		before = txn.ID()
		if err := txn.Prepare(); err != nil {
			return err
		}
		prepared = txn.ID()
		return nil
	}))
	info, err := env.Info()
	mustOK(t, err)
	after = uintptr(info.LastTxnID)
	for range 2 {
		// The next write transaction follows the ID published.
		mustOK(t, env.Update(func(txn *Txn) error {
			if txn.ID() != after+1 {
				t.Errorf("next writer %d, want %d", txn.ID(), after+1)
			}
			return nil
		}))
	}
	return before, prepared, after, env.Rollback(prepared)
}

// TestFeature_splitFreelist: a transaction that frees over 1000 pages
// saves them in records of about 120 page numbers (one 1 KiB page each)
// and commits under a higher ID (the second of the two meta pages it
// writes, of the other parity than the one it began with); Txn.ID reports
// that ID after Prepare, it is the one published, and the commit cannot
// be rolled back. Without the feature the ID does not change. (rlmdb's
// capi_features.c, test_split_freelist; internal/engine has the rest.)
func TestFeature_splitFreelist(t *testing.T) {
	clearFeatureVariables(t)
	before, prepared, after, rollback := splitIDs(t, false)
	if prepared != before || after != before || rollback != nil {
		t.Fatalf("without the feature: %d, %d, %d, %v", before, prepared, after, rollback)
	}
	before, prepared, after, rollback = splitIDs(t, true)
	if prepared <= before || (prepared-before)%2 != 1 || after != prepared {
		t.Fatalf("with the feature: %d, %d, %d", before, prepared, after)
	}
	if !IsErrno(rollback, CantRollback) {
		t.Fatalf("Rollback of a split commit: %v", rollback)
	}
}
