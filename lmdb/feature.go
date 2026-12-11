// Opt-in features and rlmdb's environment variables: the API of rlmdb's C
// library for them (rlmdb.h: rlmdb_features, rlmdb_feature_default,
// rlmdb_env_enable_feature, rlmdb_env_disable_feature,
// rlmdb_env_feature_enabled, rlmdb_env_read_environment; rlmdb-capi
// feature.rs) in lmdb-go's style. C LMDB and lmdb-go have none of it.
// The decisions are the engine's (internal/engine/feature.go and
// variables.go); an Env collects the program's requests until Open.

package lmdb

import (
	"syscall"

	"github.com/PowerDNS/lmdb-go/internal/engine"
)

// FeaturesEnvVar is the environment variable with the opt-in features to
// enable or disable when an Env is opened: RLMDB_FEATURES, rlmdb's name,
// so that one setting serves C programs on rlmdb, rlmdb's tools and Go
// programs on one host.  It holds feature names separated by commas or
// whitespace; a "-" before a name disables that feature, and for a name
// given more than once the last entry wins:
//
//	RLMDB_FEATURES="a, -b" ./prog    # a on, b off
//
// What the program asks for (Env.EnableFeature, Env.DisableFeature) wins
// over the variable.  A name this build does not know, or "-" on a feature
// that cannot be disabled, makes Open fail (UnknownFeature,
// FeatureIsFixed) before any file is touched, so that a typo is noticed.
// The variable is read at every Open, unless the Env does not read the
// environment variables (Env.SetReadEnvironment).
const FeaturesEnvVar = engine.FeaturesEnv

// IgnoreEnvVar is the environment variable that turns off rlmdb's other
// variables (FeaturesEnvVar, DefaultFormatEnvVar): RLMDB_IGNORE_ENV.  If it
// is set to anything but the empty string, Open reads neither of them,
// whatever Env.SetReadEnvironment says.
const IgnoreEnvVar = engine.IgnoreEnv

// FeatureState is the default state of an opt-in feature in this build,
// which is also where the feature is in its life: off at first, on by
// default later, always on once it has become part of the library.  The
// values are rlmdb.h's (RLMDB_FEATURE_OFF, _ON, _FIXED).
type FeatureState int

const (
	// FeatureOff is a feature that is off unless enabled.
	FeatureOff FeatureState = 0
	// FeatureOn is a feature that is on unless disabled.
	FeatureOn FeatureState = 1
	// FeatureFixed is a feature that is always on: disabling it fails
	// with FeatureIsFixed.
	FeatureFixed FeatureState = 2
)

// String returns "off", "on" or "fixed".
func (s FeatureState) String() string {
	switch s {
	case FeatureOff:
		return "off"
	case FeatureOn:
		return "on"
	case FeatureFixed:
		return "fixed"
	}
	return "unknown"
}

// FeatureInfo describes an opt-in feature of this build.
type FeatureInfo struct {
	// Name is the feature's name, as Env.EnableFeature and FeaturesEnvVar
	// take it.  Names are never renamed or removed.
	Name string
	// Default is the feature's default state.
	Default FeatureState
}

// Features returns the opt-in features this build knows, with their
// defaults.  An opt-in feature is behaviour of this implementation that C
// LMDB does not have, chosen per Env: it never breaks compatibility (C
// LMDB still opens, reads and writes the environment), and it is not
// stored in the files, so one process can have it on while another one,
// on the same environment, has it off.  VersionString lists the features
// too.
//
// See rlmdb_features.
func Features() []FeatureInfo {
	list := engine.Features()
	infos := make([]FeatureInfo, len(list))
	for i, f := range list {
		infos[i] = FeatureInfo{Name: f.Name, Default: FeatureState(f.Default)}
	}
	return infos
}

// FeatureDefault returns the default state of the feature named name in
// this build; UnknownFeature for a name it does not know.
//
// See rlmdb_feature_default.
func FeatureDefault(name string) (FeatureState, error) {
	f, err := engine.LookupFeature(name)
	if err != nil {
		return 0, operr("rlmdb_feature_default", err)
	}
	return FeatureState(f.Default()), nil
}

// EnableFeature enables the feature named name when the environment is
// opened, whatever FeaturesEnvVar says; it replaces an earlier
// DisableFeature.  A feature that is always on (FeatureFixed) is on
// anyway.  It must be called before Open (EINVAL after);
// UnknownFeature for a name this build does not know, which a program
// written for a later version gets from an earlier one.
//
// See rlmdb_env_enable_feature.
func (env *Env) EnableFeature(name string) error {
	return env.requestFeature("rlmdb_env_enable_feature", name, true)
}

// DisableFeature disables the feature named name when the environment is
// opened, whatever FeaturesEnvVar says; it replaces an earlier
// EnableFeature.  It must be called before Open (EINVAL after);
// UnknownFeature for a name this build does not know, FeatureIsFixed for
// a feature that cannot be disabled.
//
// See rlmdb_env_disable_feature.
func (env *Env) DisableFeature(name string) error {
	return env.requestFeature("rlmdb_env_disable_feature", name, false)
}

// requestFeature is EnableFeature (on) and DisableFeature, for the C
// function op.
func (env *Env) requestFeature(op, name string, on bool) error {
	env.closeLock.Lock()
	defer env.closeLock.Unlock()
	if env.closed {
		return errClosed
	}
	if env.opened {
		return &OpError{Op: op, Errno: syscall.EINVAL}
	}
	f, err := engine.LookupFeature(name)
	if err != nil {
		return operr(op, err)
	}
	if !on {
		return operr(op, env.opts.Features.Disable(f))
	}
	env.opts.Features.Enable(f)
	return nil
}

// FeatureEnabled reports whether the feature named name is on.  After
// Open it is the state Open settled on; before Open it is what
// EnableFeature, DisableFeature and the defaults give (FeaturesEnvVar is
// only read by Open).  UnknownFeature for a name this build does not
// know.
//
// See rlmdb_env_feature_enabled.
func (env *Env) FeatureEnabled(name string) (bool, error) {
	f, err := engine.LookupFeature(name)
	if err != nil {
		return false, operr("rlmdb_env_feature_enabled", err)
	}
	env.closeLock.RLock()
	defer env.closeLock.RUnlock()
	if e := env.eng.Load(); e != nil {
		return e.HasFeature(f), nil
	}
	if env.closed {
		return false, errClosed
	}
	return env.opts.Features.Enabled(f), nil
}

// SetReadEnvironment sets whether Open reads rlmdb's environment variables,
// FeaturesEnvVar and the experimental DefaultFormatEnvVar: on unless
// turned off here, as in rlmdb's C library, so that a program that cannot
// be changed can still be configured.  What the program sets explicitly
// (EnableFeature, DisableFeature, SetFormat, SetDefaultFormat) always
// wins over a variable.  Whatever this says, Open reads no variable if
// IgnoreEnvVar is set to anything but the empty string, nor in a process
// that runs setuid or setgid.  It must be called before Open (EINVAL
// after).
//
// See rlmdb_env_read_environment.
func (env *Env) SetReadEnvironment(on bool) error {
	env.closeLock.Lock()
	defer env.closeLock.Unlock()
	if env.closed {
		return errClosed
	}
	if env.opened {
		return &OpError{Op: "rlmdb_env_read_environment", Errno: syscall.EINVAL}
	}
	env.ignoreEnv = !on
	return nil
}

// featuresVersion is the part of the version string that lists the
// features of this build, as rlmdb's version line has it: each name
// followed by "*" if it is on by default and "!" if it is always on; empty
// without features.
func featuresVersion() string {
	if list := engine.FeatureVersionList(); list != "" {
		return "; features: " + list
	}
	return ""
}
