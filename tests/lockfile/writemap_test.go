// MDB_WRITEMAP across processes: rlmdb's interop scenario
// write_map_writers (interop/src/scenarios/mod.rs), with C peers and the
// Go peer (tests/gopeer on the port, run as this test binary) writing one
// environment through their maps at once.

package lockfiletest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PowerDNS/lmdb-go/internal/format"
	"github.com/PowerDNS/lmdb-go/tests/internal/coracle"
)

// goPeerEnv makes this test binary run as the Go peer (gopeer on the
// port, its arguments those of the process): see TestMain.
const goPeerEnv = "LOCKFILETEST_GOPEER"

// goPeer is the command line of the Go peer with args.
func goPeer(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), goPeerEnv+"=1")
	return cmd
}

// peerCmd is a command of one peer of the scenario: the C peer at bin, or
// the Go peer if bin is "".
func peerCmd(bin string, args ...string) *exec.Cmd {
	if bin == "" {
		return goPeer(args...)
	}
	return exec.Command(bin, args...)
}

// runPeer runs a peer command to completion; it must succeed.
func runPeer(t *testing.T, bin string, args ...string) string {
	t.Helper()
	if bin != "" {
		return mustRun(t, bin, args...)
	}
	out, err := goPeer(args...).CombinedOutput()
	if err != nil {
		t.Fatalf("Go peer %v: %v: %s", args, err, out)
	}
	return string(out)
}

// finish waits for p to exit and returns the lines it printed after READY;
// it must exit cleanly.
func (p *proc) finish(t *testing.T, name string) string {
	t.Helper()
	var b strings.Builder
	for line := range p.lines {
		b.WriteString(line + "\n")
	}
	<-p.done
	if p.err != nil {
		t.Fatalf("%s: %v\n%s", name, p.err, b.String())
	}
	return b.String()
}

// TestWriteMapWritersWithC is rlmdb's write_map_writers for the pairs of a
// C peer and the Go peer, both ways, in both formats: a fill with
// MDB_WRITEMAP extends the data file to the map size (but for 1.0 on
// Windows, whose file grows with the pages written); a reader of the other
// peer pins that snapshot while the writer deletes it all; then two writer
// loops with the flag (one per peer, one of them MDB_NOSYNC) and reader
// loops of both peers run at once. The pinned snapshot keeps the old data,
// no commit is lost (#commits counts every commit of both loops), and C's
// page audit and the Go peer's agree with the file. C 1.0 writes with its
// -DNDEBUG build, cpeer10_ndebug (rlmdb KNOWN_C_BUGS.md row 84); without
// it the 1.0 pairs are skipped.
func TestWriteMapWritersWithC(t *testing.T) {
	for _, c := range sides(t) {
		cwriter := c.peer
		if c.format == format.V10 {
			cwriter = filepath.Join(filepath.Dir(c.peer), coracle.Exe("cpeer10_ndebug"))
			if _, err := os.Stat(cwriter); err != nil {
				t.Logf("%s: SKIPPED: no %s (rlmdb interop/build.rs, scripts/build-c-oracles.sh)", c.format, filepath.Base(cwriter))
				continue
			}
		}
		for _, goWrites := range []bool{false, true} {
			name := fmt.Sprintf("%s/C-writes", c.format)
			if goWrites {
				name = fmt.Sprintf("%s/Go-writes", c.format)
			}
			t.Run(name, func(t *testing.T) { writeMapWriters(t, c, cwriter, goWrites) })
		}
	}
}

func writeMapWriters(t *testing.T, c cside, cwriter string, goWrites bool) {
	const mapSize = 1 << 30
	const secs = "1.5"
	formatArgs := []string{"--format", "0.9"}
	if c.format == format.V10 {
		formatArgs = []string{"--format", "1.0"}
	}
	// writer and reader of the pair, as peer binaries ("" is Go).
	writer, reader, readerC := cwriter, "", c.peer
	if goWrites {
		writer, reader = "", c.peer
	}
	args := func(bin string, a ...string) []string {
		if bin == "" {
			return append(a, formatArgs...)
		}
		return a
	}
	env := filepath.Join(t.TempDir(), "env")
	if err := os.Mkdir(env, 0o755); err != nil {
		t.Fatal(err)
	}
	wm := "--writemap"
	runPeer(t, writer, args(writer, "create", env, fmt.Sprint(mapSize), "64")...)
	runPeer(t, writer, args(writer, "fill", env, "data", "1500", "5", wm)...)
	fi, err := os.Stat(filepath.Join(env, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	if (runtime.GOOS != "windows" || c.format == format.V09) && fi.Size() < mapSize {
		t.Fatalf("data file of %d bytes after a write with MDB_WRITEMAP, the map %d", fi.Size(), mapSize)
	}
	holder := spawn(t, peerCmd(reader, args(reader, "hold-reader", env, holdSecs, "--until-stdin", "data", "1500", "5")...)).mustBeReady(t)
	runPeer(t, writer, args(writer, "delete", env, "data", "1500", "5", "--every", "1", wm)...)
	runPeer(t, writer, args(writer, "writer-loop", env, "loop", "0", "1", wm)...)

	var loops []*proc
	for _, bin := range []string{readerC, ""} {
		loops = append(loops, spawn(t, peerCmd(bin, args(bin, "reader-loop", env, "loop", "2.0")...)).mustBeReady(t))
	}
	w1 := spawn(t, peerCmd(cwriter, "writer-loop", env, "loop", secs, "21", "--nosync", wm, "--max-commits", "1000"))
	w2 := spawn(t, peerCmd("", args("", "writer-loop", env, "loop", secs, "22", wm, "--max-commits", "1000")...))
	report := func(p *proc, name string) (commits, last uint64) {
		t.Helper()
		if !p.waitReady(t, time.Minute) {
			t.Fatalf("%s writer loop not ready", name)
		}
		out := p.finish(t, name)
		return atoi(t, field(t, out, "commits")), atoi(t, field(t, out, "last_commit"))
	}
	c1, last1 := report(w1, "C")
	c2, last2 := report(w2, "Go")
	for i, p := range loops {
		out := p.finish(t, "reader loop")
		if n := atoi(t, field(t, out, "reads")); n < 2 {
			t.Errorf("reader loop %d checked %d snapshots", i, n)
		}
	}
	t.Logf("writers with MDB_WRITEMAP: C %d commits, Go %d", c1, c2)
	if c1 == 0 || c2 == 0 {
		t.Fatal("a writer did not commit")
	}
	if last := max(last1, last2); last != 1+c1+c2 {
		t.Fatalf("#commits is %d, but the writers committed 1 + %d + %d", last, c1, c2)
	}
	holder.stdin.Close()
	if out := holder.finish(t, "holder"); !strings.Contains(out, "verified db=data keys=1500 ") {
		t.Fatalf("the held snapshot did not verify the old data:\n%s", out)
	}
	for _, bin := range []string{readerC, ""} {
		runPeer(t, bin, args(bin, "reader-loop", env, "loop", "0")...)
	}
	cAudit := runPeer(t, readerC, "check-freelist", env)
	goAudit := runPeer(t, "", "check-freelist", env)
	for _, k := range []string{"txnid", "last_pgno", "pages_free"} {
		if a, b := field(t, cAudit, k), field(t, goAudit, k); a != b {
			t.Errorf("check-freelist %s: C %s, Go %s", k, a, b)
		}
	}
}
