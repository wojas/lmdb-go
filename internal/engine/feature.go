// Opt-in features, enabled by name: behaviour a caller chooses that C
// LMDB does not have. Not in mdb.c; rlmdb feature.rs (the core) and
// rlmdb-capi feature.rs (rlmdb_features, rlmdb_env_enable_feature, ...)
// are what this follows.
//
// A feature keeps the environment compatible with C LMDB: a C peer still
// opens, reads and writes it correctly. It may change runtime behaviour,
// and what it writes may then differ from what C writes byte for byte (a
// free list laid out otherwise, which C reads correctly). A feature is a
// setting of one environment handle and is never recorded in the files:
// it must be correct while other processes on the same environment have
// it off.
//
// Features are named by kebab-case strings that are never renamed, so
// that a program written for a later build still runs against an earlier
// one: it gets UnknownFeature for a name the build does not know. Each
// feature has a default that is also where it is in its life: off (off
// unless enabled), on (on unless disabled) and fixed (on, cannot be
// disabled). A feature that graduates to "always on" stays listed as
// fixed, so a program that asks for it keeps getting a true answer.
//
// At Open each feature starts at its default; then, if the open reads the
// environment variables (Options.ReadEnvironment), FeaturesEnv
// (RLMDB_FEATURES) applies; then what the program asked for
// (Options.Features), which wins over the variable. The variable holds
// names separated by commas or whitespace (any mix); a leading "-"
// disables a feature; for a name given more than once the last entry
// wins. An unknown name, or "-" on a fixed feature, fails the open
// (UnknownFeature, FeatureIsFixed) before any file is touched, so that a
// typo in a deployment is noticed.

package engine

import (
	"strings"

	"github.com/PowerDNS/lmdb-go/internal/format"
)

// FeaturesEnv is the environment variable with the features to enable or
// disable at an open that reads the environment variables
// (Options.ReadEnvironment): RLMDB_FEATURES=a,b -c (see the file
// comment). rlmdb's name: one variable serves C, Rust and Go programs on
// one host.
const FeaturesEnv = "RLMDB_FEATURES"

// FeatureDefault is the default state of a feature in this build, which
// is also where it is in its life. The values are rlmdb.h's.
type FeatureDefault uint8

const (
	// FeatureOff is RLMDB_FEATURE_OFF: known, off unless enabled.
	FeatureOff FeatureDefault = 0
	// FeatureOn is RLMDB_FEATURE_ON: known, on unless disabled.
	FeatureOn FeatureDefault = 1
	// FeatureFixed is RLMDB_FEATURE_FIXED: known and always on; disabling
	// it is FeatureIsFixed.
	FeatureFixed FeatureDefault = 2
)

// marker is what the version string puts after the name of a feature
// with this default: none for off, "*" for on, "!" for fixed.
func (d FeatureDefault) marker() string {
	switch d {
	case FeatureOn:
		return "*"
	case FeatureFixed:
		return "!"
	}
	return ""
}

// Feature is a feature of this build: its index in Features.
type Feature uint8

const (
	// SplitFreelist is "split-freelist" (off by default): a write
	// transaction that frees many pages saves them in several free-list
	// records of at most one page each, instead of one big record
	// (freelist.go, saveSplitFreePgs; rlmdb docs/split-freelist.md).
	//
	// C LMDB saves the pages a transaction freed as one record, 8 bytes
	// per page, which needs a contiguous run of overflow pages: deleting
	// 4 GB of data with 4 KiB pages frees about a million pages, whose
	// record of 8 MB needs about 2,000 pages in a row. The free list
	// rarely has such a run, so the file grows for it, and a transaction
	// that only deletes data can fail with MDB_MAP_FULL.
	//
	// What changes for the program: a transaction that splits its record
	// commits under a higher txnid than it had while it was open (each
	// record takes one, and the commit writes its snapshot into both meta
	// pages under two consecutive ones; Txn.ID after Prepare reports the
	// one it publishes); such a commit cannot be rolled back
	// (Env.Rollback refuses it); and both of its meta page writes are
	// synchronous, also with MDB_NOMETASYNC (not with MDB_NOSYNC). The
	// files keep their format: C LMDB reads and writes them.
	SplitFreelist Feature = iota
)

// FeatureInfo is a feature of this build as Features lists it.
type FeatureInfo struct {
	// Name is the feature's name, as programs and FeaturesEnv give it.
	Name string
	// Default is its default state.
	Default FeatureDefault
}

// featureTable holds the features of this build, each at the index of its
// Feature value.
var featureTable = [...]FeatureInfo{
	SplitFreelist: {Name: "split-freelist", Default: FeatureOff},
}

// The states are bit sets over the features.
const _ = uint(64 - len(featureTable))

// Features returns the features this build knows, with their defaults,
// in the order of their Feature values. The slice is the caller's.
func Features() []FeatureInfo {
	return append([]FeatureInfo(nil), featureTable[:]...)
}

// LookupFeature is the feature named name, or UnknownFeature for a name
// this build does not know (names are case-sensitive).
func LookupFeature(name string) (Feature, error) {
	for i := range featureTable {
		if featureTable[i].Name == name {
			return Feature(i), nil
		}
	}
	return 0, format.UnknownFeature
}

// Name is the feature's name.
func (f Feature) Name() string { return featureTable[f].Name }

// Default is the feature's default state in this build.
func (f Feature) Default() FeatureDefault { return featureTable[f].Default }

func (f Feature) bit() uint64 { return 1 << f }

// FeatureRequests is what a program asked for, feature by feature:
// enabled, disabled, or nothing (the default, or FeaturesEnv, decides).
// The zero value asks for nothing. It is Options.Features; the public API
// keeps one in each unopened Env.
type FeatureRequests struct {
	enabled, disabled uint64
}

// Enable asks for f on, replacing an earlier request to disable it. A
// fixed feature is on anyway.
func (r *FeatureRequests) Enable(f Feature) {
	r.enabled |= f.bit()
	r.disabled &^= f.bit()
}

// Disable asks for f off, replacing an earlier request to enable it;
// FeatureIsFixed (and nothing changes) for a fixed feature.
func (r *FeatureRequests) Disable(f Feature) error {
	if f.Default() == FeatureFixed {
		return format.FeatureIsFixed
	}
	r.disabled |= f.bit()
	r.enabled &^= f.bit()
	return nil
}

// Requested is what was asked for f: asked is false if nothing was, else
// on says whether it was enabled.
func (r FeatureRequests) Requested(f Feature) (on, asked bool) {
	switch {
	case r.enabled&f.bit() != 0:
		return true, true
	case r.disabled&f.bit() != 0:
		return false, true
	}
	return false, false
}

// Enabled reports whether f is on with these requests and its default,
// before FeaturesEnv applies (which it may at the open):
// rlmdb_env_feature_enabled before mdb_env_open.
func (r FeatureRequests) Enabled(f Feature) bool {
	if on, asked := r.Requested(f); asked {
		return on
	}
	return f.Default() != FeatureOff
}

// featureSet is the features on in an open environment, a bit set over
// Feature.
type featureSet uint64

func (s featureSet) has(f Feature) bool { return uint64(s)&f.bit() != 0 }

// resolveFeatures is the features on at an open with the program's
// requests req and the value of FeaturesEnv, if it is read and set
// (has), see the file comment.
func resolveFeatures(req FeatureRequests, variable string, has bool) (featureSet, error) {
	set, err := resolveFeaturesIn(featureTable[:], req, variable, has)
	return featureSet(set), err
}

// resolveFeaturesIn is resolveFeatures over the features of table (each
// at the index of its bit), so that tests can use features this build
// does not have.
func resolveFeaturesIn(table []FeatureInfo, req FeatureRequests, variable string, has bool) (uint64, error) {
	var fixed, on uint64
	for i, f := range table {
		if f.Default == FeatureFixed {
			fixed |= 1 << i
		}
		if f.Default != FeatureOff {
			on |= 1 << i
		}
	}
	if has {
		for _, entry := range strings.FieldsFunc(variable, isFeatureSeparator) {
			name, disable := strings.CutPrefix(entry, "-")
			i := featureIndex(table, name)
			if i < 0 {
				return 0, format.UnknownFeature
			}
			bit := uint64(1) << i
			switch {
			case !disable:
				on |= bit
			case fixed&bit != 0:
				return 0, format.FeatureIsFixed
			default:
				on &^= bit
			}
		}
	}
	return (on|req.enabled)&^req.disabled | fixed, nil
}

// isFeatureSeparator reports whether c separates the entries of a
// FeaturesEnv value: a comma or ASCII whitespace (rlmdb's
// char::is_ascii_whitespace: space, tab, LF, FF, CR).
func isFeatureSeparator(c rune) bool {
	switch c {
	case ',', ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

// featureIndex is the index of the feature named name in table, -1 if
// there is none.
func featureIndex(table []FeatureInfo, name string) int {
	for i := range table {
		if table[i].Name == name {
			return i
		}
	}
	return -1
}

// FeatureVersionList is the features of this build as the version string
// lists them: each name with its default's marker, separated by spaces
// ("a b* c!"); empty without features.
func FeatureVersionList() string {
	names := make([]string, len(featureTable))
	for i, f := range featureTable {
		names[i] = f.Name + f.Default.marker()
	}
	return strings.Join(names, " ")
}

// HasFeature reports whether f is on in this environment (as Open
// resolved it).
func (e *Env) HasFeature(f Feature) bool { return e.features.has(f) }
