package engine

// rlmdb's environment variables at Open (variables.go): the format of new
// environments (rlmdb tests/default_format.rs) and the features
// (tests/features.rs), each read only by an open that reads the
// variables, blocked by RLMDB_IGNORE_ENV, and below what the program
// asks for. The variables and the process default are process-wide: these
// tests are not parallel (t.Setenv refuses that) and reset both.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// clearVariables unsets rlmdb's variables and the process default for the
// test, and restores them after it.
func clearVariables(t *testing.T) {
	t.Helper()
	for _, name := range []string{FeaturesEnv, IgnoreEnv, DefaultFormatEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	SetDefaultFormat(0)
	t.Cleanup(func() { SetDefaultFormat(0) })
}

// openNew opens a new NoLock environment in a new directory with opts.
func openNew(t *testing.T, opts Options) (*Env, error) {
	t.Helper()
	return openAt(t, t.TempDir(), opts)
}

// openAt opens a NoLock environment at dir with opts, closed with the test.
func openAt(t *testing.T, dir string, opts Options) (*Env, error) {
	t.Helper()
	opts.Flags |= format.NoLock
	env, err := Open(dir, opts)
	if err == nil {
		t.Cleanup(func() { env.Close() })
	}
	return env, err
}

// createdFormat is the format of a new environment opened with read.
func createdFormat(t *testing.T, read bool) format.Format {
	t.Helper()
	env, err := openNew(t, Options{ReadEnvironment: read})
	must(t, err)
	defer env.Close()
	return env.Format()
}

// wantFormat checks NewEnvFormat and the format of a new environment,
// both with read.
func wantFormat(t *testing.T, read bool, want format.Format, what string) {
	t.Helper()
	if got := NewEnvFormat(0, read); got != want {
		t.Errorf("%s: NewEnvFormat %v, want %v", what, got, want)
	}
	if got := createdFormat(t, read); got != want {
		t.Errorf("%s: created %v, want %v", what, got, want)
	}
}

func TestDefaultFormatWithoutDefaults(t *testing.T) {
	clearVariables(t)
	if ProcessDefaultFormat() != 0 {
		t.Fatal(ProcessDefaultFormat())
	}
	wantFormat(t, true, format.V09, "nothing set")
}

func TestDefaultFormatProcessDefault(t *testing.T) {
	clearVariables(t)
	SetDefaultFormat(format.V10)
	wantFormat(t, true, format.V10, "process default")
	// It does not depend on reading the variables.
	wantFormat(t, false, format.V10, "process default, no variables")
	// A request wins.
	if NewEnvFormat(format.V09, true) != format.V09 {
		t.Fatal("request")
	}
	env, err := openNew(t, Options{Format: format.V09, ReadEnvironment: true})
	must(t, err)
	if env.Format() != format.V09 {
		t.Fatal(env.Format())
	}
	SetDefaultFormat(0)
	wantFormat(t, true, format.V09, "process default removed")
}

func TestDefaultFormatVariable(t *testing.T) {
	clearVariables(t)
	t.Setenv(DefaultFormatEnv, "1.0")
	wantFormat(t, true, format.V10, "1.0")
	// Only read on request.
	wantFormat(t, false, format.V09, "1.0, not read")
	t.Setenv(DefaultFormatEnv, "0.9")
	wantFormat(t, true, format.V09, "0.9")
	// Read at every open.
	t.Setenv(DefaultFormatEnv, "1.0")
	wantFormat(t, true, format.V10, "1.0 again")
	os.Unsetenv(DefaultFormatEnv)
	wantFormat(t, true, format.V09, "unset")
}

func TestDefaultFormatIgnoreEnv(t *testing.T) {
	clearVariables(t)
	t.Setenv(DefaultFormatEnv, "1.0")
	for _, v := range []string{"1", "0", "no", " "} {
		t.Setenv(IgnoreEnv, v)
		wantFormat(t, true, format.V09, "RLMDB_IGNORE_ENV="+v)
	}
	// Empty means unset.
	t.Setenv(IgnoreEnv, "")
	wantFormat(t, true, format.V10, "RLMDB_IGNORE_ENV empty")
	os.Unsetenv(IgnoreEnv)
	wantFormat(t, true, format.V10, "RLMDB_IGNORE_ENV unset")
}

func TestDefaultFormatUnparseableValuesAreIgnored(t *testing.T) {
	clearVariables(t)
	// v2's LMDBGO_DEFAULT_FORMAT took "10", "09" and "9" as well; rlmdb's
	// variable does not.
	for _, v := range []string{"", "1", "10", "09", "9", "1.0 ", " 1.0", "v1.0", "1.0.2", "0.9.36", "LMDB 1.0", "1.0\xff"} {
		t.Setenv(DefaultFormatEnv, v)
		wantFormat(t, true, format.V09, v)
	}
}

func TestDefaultFormatOrder(t *testing.T) {
	clearVariables(t)
	t.Setenv(DefaultFormatEnv, "1.0")
	SetDefaultFormat(format.V09)
	wantFormat(t, true, format.V09, "process default over the variable")
	env, err := openNew(t, Options{Format: format.V10, ReadEnvironment: true})
	must(t, err)
	if env.Format() != format.V10 {
		t.Fatal(env.Format())
	}
	SetDefaultFormat(0)
	wantFormat(t, true, format.V10, "the variable")
}

func TestDefaultFormatNeverAppliesToExistingFiles(t *testing.T) {
	clearVariables(t)
	old09, old10 := t.TempDir(), t.TempDir()
	env, err := openAt(t, old09, Options{ReadEnvironment: true})
	must(t, err)
	env.Close()
	t.Setenv(DefaultFormatEnv, "1.0")
	env, err = openAt(t, old10, Options{ReadEnvironment: true})
	must(t, err)
	env.Close()
	for _, c := range []struct {
		process format.Format
		v       string
	}{{0, "1.0"}, {0, "0.9"}, {format.V10, "0.9"}} {
		SetDefaultFormat(c.process)
		t.Setenv(DefaultFormatEnv, c.v)
		for dir, want := range map[string]format.Format{old09: format.V09, old10: format.V10} {
			for _, ro := range []uint32{0, format.ReadOnly} {
				env, err := openAt(t, dir, Options{ReadEnvironment: true, Flags: ro})
				must(t, err)
				if env.Format() != want {
					t.Errorf("%+v ro=%x: %v, want %v", c, ro, env.Format(), want)
				}
				env.Close()
			}
		}
	}
	// A request for the other format is still refused.
	SetDefaultFormat(format.V10)
	_, err = openAt(t, old09, Options{ReadEnvironment: true, Format: format.V10})
	expectErr(t, err, format.VersionMismatch, "request for the other format")
}

// featureOn opens a new environment with opts and returns whether
// split-freelist is on in it.
func featureOn(t *testing.T, opts Options) (bool, error) {
	t.Helper()
	env, err := openNew(t, opts)
	if err != nil {
		return false, err
	}
	defer env.Close()
	return env.HasFeature(SplitFreelist), nil
}

// wantFeature checks that split-freelist is on (want) with opts.
func wantFeature(t *testing.T, opts Options, want bool, what string) {
	t.Helper()
	on, err := featureOn(t, opts)
	if err != nil || on != want {
		t.Errorf("%s: %v, %v; want %v", what, on, err, want)
	}
}

// enabled and disabled are requests for split-freelist.
var enabled, disabled = func() (FeatureRequests, FeatureRequests) {
	var on, off FeatureRequests
	on.Enable(SplitFreelist)
	_ = off.Disable(SplitFreelist)
	return on, off
}()

func TestFeatureRequestsAtOpen(t *testing.T) {
	clearVariables(t)
	wantFeature(t, Options{}, false, "default")
	wantFeature(t, Options{Features: enabled}, true, "enabled")
	wantFeature(t, Options{Features: disabled}, false, "disabled")
}

func TestFeatureVariableIsReadOnlyOnRequest(t *testing.T) {
	clearVariables(t)
	read := Options{ReadEnvironment: true}
	t.Setenv(FeaturesEnv, "split-freelist")
	wantFeature(t, Options{}, false, "not read")
	wantFeature(t, read, true, "read")
	// Read at every open; the last entry wins.
	t.Setenv(FeaturesEnv, "split-freelist, -split-freelist")
	wantFeature(t, read, false, "on, off")
	t.Setenv(FeaturesEnv, "-split-freelist\tsplit-freelist")
	wantFeature(t, read, true, "off, on")
	t.Setenv(FeaturesEnv, "")
	wantFeature(t, read, false, "empty")
	os.Unsetenv(FeaturesEnv)
	wantFeature(t, read, false, "unset")
}

func TestFeatureProgramWinsAtOpen(t *testing.T) {
	clearVariables(t)
	t.Setenv(FeaturesEnv, "split-freelist")
	wantFeature(t, Options{ReadEnvironment: true, Features: disabled}, false, "disabled over the variable")
	t.Setenv(FeaturesEnv, "-split-freelist")
	wantFeature(t, Options{ReadEnvironment: true, Features: enabled}, true, "enabled over the variable")
}

func TestFeatureBadVariableFailsTheOpenBeforeAnyFile(t *testing.T) {
	clearVariables(t)
	t.Setenv(FeaturesEnv, "split-freelist,splt-freelist")
	for _, req := range []FeatureRequests{{}, enabled} {
		dir := t.TempDir()
		_, err := openAt(t, dir, Options{ReadEnvironment: true, Features: req})
		expectErr(t, err, format.UnknownFeature, "typo")
		if names, _ := os.ReadDir(dir); len(names) != 0 {
			t.Fatal("the open made files:", names)
		}
		// Also with a lock file: nothing is touched.
		_, err = Open(filepath.Join(dir, "x"), Options{ReadEnvironment: true, Flags: format.NoSubdir})
		expectErr(t, err, format.UnknownFeature, "typo, lock file")
		if names, _ := os.ReadDir(dir); len(names) != 0 {
			t.Fatal("the open made files:", names)
		}
	}
	// An open that does not read it is not affected.
	wantFeature(t, Options{}, false, "not read")
	t.Setenv(FeaturesEnv, "-split-freelist,split-freelist\xff")
	_, err := openNew(t, Options{ReadEnvironment: true})
	expectErr(t, err, format.UnknownFeature, "not UTF-8")
}

func TestFeatureIgnoreEnvBlocksTheVariable(t *testing.T) {
	clearVariables(t)
	read := Options{ReadEnvironment: true}
	t.Setenv(FeaturesEnv, "split-freelist")
	t.Setenv(IgnoreEnv, "1")
	wantFeature(t, read, false, "ignored")
	// A bad variable is not even looked at.
	t.Setenv(FeaturesEnv, "no-such-feature")
	wantFeature(t, read, false, "bad, ignored")
	// The program's requests still count.
	wantFeature(t, Options{ReadEnvironment: true, Features: enabled}, true, "requested")
	// Empty means unset.
	t.Setenv(FeaturesEnv, "split-freelist")
	t.Setenv(IgnoreEnv, "")
	wantFeature(t, read, true, "RLMDB_IGNORE_ENV empty")
}
