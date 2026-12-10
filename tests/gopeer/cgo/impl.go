// What differs between the implementations, the cgo side: the pinned
// reference, lmdb-go v1.9.4's Go code on C LMDB 0.9.36 plus ITS#10615,
// ITS#10642 and ITS#10643. Hand-written; tests/gen-port.sh does not copy
// this file to ../port, which has its own impl.go.

package peer

import lmdb "github.com/PowerDNS/lmdb-go/tests/cgolmdb"

// Impl names the implementation, as gopeer's --impl option does.
const Impl = "cgo"

// implName describes the implementation, for messages.
func implName() string { return "lmdb-go v1 (cgo, " + lmdb.VersionString() + ")" }

// supportsFormat10 tells whether this implementation opens LMDB 1.0
// environments: LMDB 0.9 does not (--format 1.0 is a usage error, as for
// cpeer).
const supportsFormat10 = false

// readerMetaRace tells whether a read transaction can copy the roots of a
// newer commit than the txnid it pins, so that the next snapshot looks
// older (rlmdb KNOWN_C_BUGS.md row 31): C LMDB's can.
const readerMetaRace = true

// setFormat asks for the LMDB 0.9 (v10 false) or 1.0 format before Open.
// Only 0.9 gets here (parseFormat refuses 1.0), which lmdb-go v1 always
// opens.
func setFormat(env *lmdb.Env, v10 bool) error { return nil }

// isFormat10 tells whether an open env is an LMDB 1.0 environment.
func isFormat10(env *lmdb.Env) bool { return false }

// delNullData tells whether Txn.Del(dbi, key, nil) is mdb_del with NULL
// data. lmdb-go v1 passes an empty value instead.
const delNullData = false

// setPageSize sets the page size of a new LMDB 1.0 environment; never
// called here (parseArgs refuses --pagesize without LMDB 1.0).
func setPageSize(env *lmdb.Env, size int) error { return nil }

// hasTwoPhase tells whether this implementation has LMDB 1.0's two-phase
// commit (mdb_txn_prepare, mdb_env_rollback): LMDB 0.9 has not, so prepare
// and rollback are not implemented here, as in cpeer.
const hasTwoPhase = false

// prepareTxn is mdb_txn_prepare; never called here (hasTwoPhase).
func prepareTxn(txn *lmdb.Txn) error { return nil }

// rollbackEnv is mdb_env_rollback; never called here (hasTwoPhase).
func rollbackEnv(env *lmdb.Env, id uint64) error { return nil }

// prevSnapshotFlag is the Env.Open flag of --prevsnapshot (LMDB 1.0's
// MDB_PREVSNAPSHOT); 0: LMDB 0.9 has none, and --prevsnapshot is a usage
// error, as for cpeer.
const prevSnapshotFlag = 0
