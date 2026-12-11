// The id of the calling OS thread, for the engine's check that a thread
// does not begin a second write transaction while it has one open, and
// that a top-level write transaction ends on the thread that began it
// where the writer lock belongs to a thread (rlmdb-capi's "Thread rule",
// rlmdb de5cb947 and 485e1314; rlmdb keeps a counter in thread-local
// storage, which Go does not have). The engine pins a write transaction's
// goroutine to its thread (runtime.LockOSThread) while the transaction is
// open, so the id of that thread names the goroutine too until then. With
// a lock file the engine names threads as the lock's C library does
// (lockfile.Region.ThreadToken), which is cheaper; ThreadID is for
// environments without one.
// ThreadID is in thread_<os>.go; thread_other.go has none.

package sys
