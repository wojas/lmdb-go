package engine

// The opt-in features (feature.go): rlmdb feature.rs's unit tests, over a
// made-up table with one feature in each state, and this build's table.

import (
	"errors"
	"strings"
	"testing"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// testTable has one feature in each state: "off", "on", "fixed".
var testTable = []FeatureInfo{
	{Name: "off", Default: FeatureOff},
	{Name: "on", Default: FeatureOn},
	{Name: "fixed", Default: FeatureFixed},
}

// The bits of testTable's features.
const (
	tOff   uint64 = 1
	tOn    uint64 = 2
	tFixed uint64 = 4
)

// asked is a program's requests over testTable's bits.
func asked(enabled, disabled uint64) FeatureRequests {
	return FeatureRequests{enabled: enabled, disabled: disabled}
}

// resolveVar resolves testTable without requests and with the variable
// set to value.
func resolveVar(value string) (uint64, error) {
	return resolveFeaturesIn(testTable, asked(0, 0), value, true)
}

func TestFeatureDefaultsWithoutRequests(t *testing.T) {
	if got, err := resolveFeaturesIn(testTable, asked(0, 0), "", false); err != nil || got != tOn|tFixed {
		t.Fatal(got, err)
	}
	for _, v := range []string{"", " ,, \t\n"} {
		if got, err := resolveVar(v); err != nil || got != tOn|tFixed {
			t.Fatalf("%q: %b, %v", v, got, err)
		}
	}
}

func TestFeatureVariableEnablesAndDisables(t *testing.T) {
	for _, c := range []struct {
		value string
		want  uint64
	}{
		{"off", tOff | tOn | tFixed},
		{"-on", tFixed},
		{"off,-on", tOff | tFixed},
		// Commas and whitespace in any mix.
		{" off ,\t-on,", tOff | tFixed},
		{"off -on", tOff | tFixed},
		{"off\r\f-on", tOff | tFixed},
		// Enabling a fixed feature, or one that is on, changes nothing.
		{"fixed,on", tOn | tFixed},
		// The last entry for a name wins.
		{"off,-off", tOn | tFixed},
		{"-off,off", tOff | tOn | tFixed},
		{"-on,on", tOn | tFixed},
	} {
		if got, err := resolveVar(c.value); err != nil || got != c.want {
			t.Errorf("%q: %b, %v; want %b", c.value, got, err, c.want)
		}
	}
}

func TestFeatureVariableRefusesUnknownNamesAndDisablingFixedOnes(t *testing.T) {
	for _, c := range []struct {
		value string
		want  error
	}{
		{"of", format.UnknownFeature},
		{"off,typo,-on", format.UnknownFeature},
		// Names are case-sensitive, and only "-" is a prefix.
		{"OFF", format.UnknownFeature},
		{"+off", format.UnknownFeature},
		{"--on", format.UnknownFeature},
		{"-", format.UnknownFeature},
		{"-typo", format.UnknownFeature},
		// Not ASCII whitespace: part of the name.
		{"off\von", format.UnknownFeature},
		{"off on", format.UnknownFeature},
		{"off\xff", format.UnknownFeature},
		{"off -fixed", format.FeatureIsFixed},
		// Also when a later entry would enable it again.
		{"-fixed,fixed", format.FeatureIsFixed},
	} {
		if got, err := resolveVar(c.value); err != c.want {
			t.Errorf("%q: %b, %v; want %v", c.value, got, err, c.want)
		}
	}
}

func TestFeatureProgramWinsOverTheVariable(t *testing.T) {
	with := func(enabled, disabled uint64, v string, has bool) uint64 {
		t.Helper()
		got, err := resolveFeaturesIn(testTable, asked(enabled, disabled), v, has)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for i, c := range []struct{ got, want uint64 }{
		{with(tOff, 0, "", false), tOff | tOn | tFixed},
		{with(0, tOn, "", false), tFixed},
		{with(tOff, 0, "-off", true), tOff | tOn | tFixed},
		{with(0, tOff, "off", true), tOn | tFixed},
		{with(tOn, 0, "-on", true), tOn | tFixed},
		{with(0, tOn, "on", true), tFixed},
		// What the program left alone, the variable decides.
		{with(0, tOff, "-on", true), tFixed},
	} {
		if c.got != c.want {
			t.Errorf("case %d: %b, want %b", i, c.got, c.want)
		}
	}
	// A request does not excuse a bad variable.
	if _, err := resolveFeaturesIn(testTable, asked(tOff, 0), "off,x", true); err != format.UnknownFeature {
		t.Fatal(err)
	}
}

func TestFeatureRequests(t *testing.T) {
	f := SplitFreelist
	var r FeatureRequests
	if on, asked := r.Requested(f); on || asked || r.Enabled(f) {
		t.Fatal("asked for nothing")
	}
	r.Enable(f)
	if on, asked := r.Requested(f); !on || !asked || !r.Enabled(f) {
		t.Fatal("enabled")
	}
	must(t, r.Disable(f))
	if on, asked := r.Requested(f); on || !asked || r.Enabled(f) {
		t.Fatal("disabled")
	}
	r.Enable(f)
	var e FeatureRequests
	e.Enable(f)
	if r != e {
		t.Fatal(r, e)
	}
}

func TestFeaturesOfThisBuild(t *testing.T) {
	list := Features()
	for i, info := range list {
		f, err := LookupFeature(info.Name)
		if err != nil || f != Feature(i) || f.Name() != info.Name || f.Default() != info.Default {
			t.Errorf("%d %+v: %v %v", i, info, f, err)
		}
		// Kebab-case: lower-case words separated by single hyphens.
		for _, w := range strings.Split(info.Name, "-") {
			if w == "" || strings.Trim(w, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
				t.Errorf("%q is not kebab-case", info.Name)
			}
		}
	}
	// The caller's copy.
	list[0].Name = "changed"
	if Features()[0].Name == "changed" {
		t.Fatal("Features returned the table")
	}
	if _, err := LookupFeature("no-such-feature"); !errors.Is(err, format.UnknownFeature) {
		t.Fatal(err)
	}
	if SplitFreelist.Default() != FeatureOff {
		t.Fatal(SplitFreelist.Default())
	}
	if got := FeatureVersionList(); got != "split-freelist" {
		t.Fatal(got)
	}
	set, err := resolveFeatures(FeatureRequests{}, "split-freelist", true)
	if err != nil || !set.has(SplitFreelist) {
		t.Fatal(set, err)
	}
	set, err = resolveFeatures(FeatureRequests{}, "", false)
	if err != nil || set.has(SplitFreelist) {
		t.Fatal(set, err)
	}
}

func TestFeatureVersionMarkers(t *testing.T) {
	for d, want := range map[FeatureDefault]string{FeatureOff: "", FeatureOn: "*", FeatureFixed: "!"} {
		if got := d.marker(); got != want {
			t.Errorf("%d: %q, want %q", d, got, want)
		}
	}
}

func TestFeatureErrorTexts(t *testing.T) {
	if got := format.UnknownFeature.Error(); got != "RLMDB_UNKNOWN_FEATURE: Unknown feature" {
		t.Error(got)
	}
	if got := format.FeatureIsFixed.Error(); got != "RLMDB_FEATURE_IS_FIXED: Feature cannot be disabled" {
		t.Error(got)
	}
	for _, code := range []int{int(format.UnknownFeature), int(format.FeatureIsFixed), int(format.KeyExist), int(format.AddrBusy)} {
		if !format.IsCode(code) || format.FromCode(code) != format.Errno(code) {
			t.Error(code)
		}
	}
	for _, code := range []int{-30602, -30599, -30800, -30768, 0, 22} {
		if format.IsCode(code) {
			t.Error(code)
		}
	}
}
