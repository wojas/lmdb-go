// rlmdb's environment variables, and the format of new environments.
// Not in mdb.c, which reads no environment variables; rlmdb core/env.rs
// (Variables, IGNORE_ENV, DEFAULT_FORMAT_ENV, set_default_format,
// EnvironmentBuilder::new_env_format) and rlmdb-capi feature.rs
// (rlmdb_env_read_environment).
//
// An open reads the variables only if it asks for that
// (Options.ReadEnvironment, off in the engine as in rlmdb's Rust API; the
// public API turns it on, as rlmdb's C API does), only if IgnoreEnv is
// unset or empty, and never in a process that runs privileged (setuid,
// setgid: sys.SecureGetenv). The names are rlmdb's, so that one setting
// serves C, Rust and Go programs on one host. What the program sets
// explicitly always wins; a variable only fills in what it did not set.

package engine

import (
	"sync/atomic"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/internal/sys"
)

// IgnoreEnv is the kill switch of the variables: if RLMDB_IGNORE_ENV is
// set to anything but the empty string, no other RLMDB_* variable is
// read, whatever the program asked for. It is the only one read before
// that decision.
const IgnoreEnv = "RLMDB_IGNORE_ENV"

// DefaultFormatEnv is the environment variable that sets the format of new
// environments that do not ask for one: RLMDB_DEFAULT_FORMAT=0.9 or =1.0.
//
// Experimental, as in rlmdb: it may be removed or restricted later. A
// stray variable in a service's environment silently creates LMDB 1.0
// files that C LMDB 0.9 cannot open, so programs should prefer a format
// request or SetDefaultFormat. It is read at every open of a new
// environment that reads the variables. A value other than "0.9" or
// "1.0" is ignored, never an error.
const DefaultFormatEnv = "RLMDB_DEFAULT_FORMAT"

// variables are rlmdb's environment variables as one open sees them: none
// unless the open reads them and IgnoreEnv is unset or empty, each read
// with secure_getenv semantics.
type variables struct {
	read bool
}

// newVariables is the variables of an open whose ReadEnvironment is read.
func newVariables(read bool) variables {
	if !read {
		return variables{}
	}
	v, ok := sys.SecureGetenv(IgnoreEnv)
	return variables{read: !ok || v == ""}
}

// get is the variable name, if it is read and set.
func (v variables) get(name string) (string, bool) {
	if !v.read {
		return "", false
	}
	return sys.SecureGetenv(name)
}

// processDefaultFormat is the format SetDefaultFormat set, 0 for none.
var processDefaultFormat atomic.Uint32

// SetDefaultFormat sets the format of new environments of this process
// that do not ask for one (0 removes it): rlmdb_set_default_format. It
// takes precedence over DefaultFormatEnv. An existing data file always
// keeps its format; the setting applies to every environment opened
// afterwards, by any goroutine.
func SetDefaultFormat(f format.Format) { processDefaultFormat.Store(uint32(f)) }

// ProcessDefaultFormat is the format SetDefaultFormat set, or 0.
func ProcessDefaultFormat() format.Format { return format.Format(processDefaultFormat.Load()) }

// NewEnvFormat is the format a new environment opened with the format
// request requested (0: none) and ReadEnvironment read gets, as things
// stand now: the request, else the process default, else, if the
// variables are read, the format DefaultFormatEnv names, else LMDB 0.9.
// An existing file keeps its format.
func NewEnvFormat(requested format.Format, read bool) format.Format {
	if requested != 0 {
		return requested
	}
	return newEnvFormat(newVariables(read))
}

// newEnvFormat is the format of a new environment that asks for none,
// with the variables vars.
func newEnvFormat(vars variables) format.Format {
	if f := ProcessDefaultFormat(); f != 0 {
		return f
	}
	if v, ok := vars.get(DefaultFormatEnv); ok {
		if f, ok := formatNamed(v); ok {
			return f
		}
	}
	return format.V09
}

// formatNamed is the format whose name is v: "0.9" or "1.0" exactly (rlmdb
// Format::from_name).
func formatNamed(v string) (format.Format, bool) {
	switch v {
	case "0.9":
		return format.V09, true
	case "1.0":
		return format.V10, true
	}
	return 0, false
}
