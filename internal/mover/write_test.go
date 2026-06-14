package mover

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

func TestWritePair_BothSucceed(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	if err := newMoveCommit(
		fileSnapshot{path: s},
		[]byte("A"),
		fileSnapshot{path: k},
		[]byte("B"),
	).run(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Clean(s))
	if string(got) != "A" {
		t.Fatalf("src: %q", got)
	}
	got, _ = os.ReadFile(filepath.Clean(k))
	if string(got) != "B" {
		t.Fatalf("sink: %q", got)
	}
}

func TestWritePair_NewSink(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	_ = os.WriteFile(s, []byte("old"), 0o600)
	k := filepath.Join(dir, "new.go")
	if err := newMoveCommit(
		newFileSnapshot(s, []byte("old")),
		[]byte("A"),
		fileSnapshot{path: k},
		[]byte("B"),
	).run(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Clean(k))
	if string(got) != "B" {
		t.Fatalf("sink: %q", got)
	}
}

// Regresses an AB-BA deadlock: lockAll must canonicalize before sorting. The
// "z/.." alias makes a.go's raw string sort after b.go, so without
// canonicalization the two committers lock in opposite order and block forever
// in flock, which has no deadlock detection.
func TestLockAllCanonicalOrdering(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "b.go")
	aAlias := filepath.FromSlash(dir + "/z/../a.go")
	c1 := lockCommit(fileSnapshot{path: a}, fileSnapshot{path: b})
	c2 := lockCommit(fileSnapshot{path: b}, fileSnapshot{path: aAlias})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, c := range []commit{c1, c2} {
			wg.Go(func() {
				for range 200 {
					release, err := c.lockAll()
					if err != nil {
						t.Error(err)
						return
					}
					release()
				}
			})
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: lockAll lock order differs across path spellings")
	}
}

// Two processes spelling the same two files cwd-relative from different
// working directories — raw spellings sorting in opposite orders — must still
// compute the same acquisition sequence. t.Chdir stands in for the second
// process; the real two-process version is TestLockNoCrossProcessDeadlock.
func TestCanonicalLockOrderCwdIndependent(t *testing.T) {
	work := t.TempDir()
	adir := filepath.Join(work, "a")
	bdir := filepath.Join(work, "b")
	for _, d := range []string{adir, bdir} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// From a: "../b/g.go" < "f.go". From b: "../a/f.go" < "g.go". Sorting
	// the raw spellings would acquire in opposite orders.
	t.Chdir(adir)
	fromA, err := canonicalLockOrder([]fileSnapshot{{path: "f.go"}, {path: filepath.Join("..", "b", "g.go")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(bdir)
	fromB, err := canonicalLockOrder([]fileSnapshot{{path: "g.go"}, {path: filepath.Join("..", "a", "f.go")}})
	if err != nil {
		t.Fatal(err)
	}

	if len(fromA) != 2 {
		t.Fatalf("want 2 lock paths, got %v", fromA)
	}
	if !slices.Equal(fromA, fromB) {
		t.Fatalf("lock order depends on cwd spelling:\n  from a: %v\n  from b: %v", fromA, fromB)
	}
}

// Regresses a self-deadlock: locks exclude between file descriptors, so two
// snapshots naming the same file must collapse to one sidecar lock instead of
// blocking forever on a second fd.
func TestLockAllDuplicatePaths(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.go")
	c := lockCommit(fileSnapshot{path: p}, fileSnapshot{path: p})
	done := make(chan struct{})
	go func() {
		defer close(done)
		release, err := c.lockAll()
		if err != nil {
			t.Error(err)
			return
		}
		release()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: duplicate snapshot paths must collapse to one lock")
	}
}

// snapshotted writes a file and returns its pre-image snapshot, as if it had
// just been parsed.
func snapshotted(t *testing.T, path, content string) fileSnapshot {
	t.Helper()
	if err := os.WriteFile(filepath.Clean(path), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return newFileSnapshot(path, []byte(content))
}

// lockCommit builds a commit whose entries lock and verify the given snapshots
// without writing any data — for exercising lockAll/verify in isolation, where
// the production write path is not under test.
func lockCommit(snaps ...fileSnapshot) commit {
	entries := make([]commitEntry, len(snaps))
	for i, s := range snaps {
		entries[i] = commitEntry{snap: s}
	}
	return commit{entries: entries}
}

func TestCommitConflict_SourceChanged(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	snap := snapshotted(t, s, "original")
	if err := os.WriteFile(s, []byte("mutated"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := newMoveCommit(snap, []byte("rendered"), fileSnapshot{path: k}, []byte("moved")).run()
	if !errors.Is(err, errConflict) {
		t.Fatalf("want errConflict, got %v", err)
	}
	got, _ := os.ReadFile(filepath.Clean(s))
	if string(got) != "mutated" {
		t.Fatalf("conflicting commit must write nothing; src: %q", got)
	}
	if _, err := os.Stat(k); !os.IsNotExist(err) {
		t.Fatal("conflicting commit must not create sink")
	}
}

func TestCommitConflict_SinkAppeared(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	snap := snapshotted(t, s, "original")
	// Sink was absent at parse but a sibling run created it since.
	if err := os.WriteFile(k, []byte("surprise"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := newMoveCommit(snap, []byte("rendered"), fileSnapshot{path: k}, []byte("moved")).run()
	if !errors.Is(err, errConflict) {
		t.Fatalf("want errConflict, got %v", err)
	}
	got, _ := os.ReadFile(filepath.Clean(k))
	if string(got) != "surprise" {
		t.Fatalf("sink clobbered: %q", got)
	}
}

func TestCommitConflict_SourceDeleted(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	snap := snapshotted(t, s, "original")
	if err := os.Remove(s); err != nil {
		t.Fatal(err)
	}
	if err := newMoveCommit(
		snap,
		[]byte("rendered"),
		fileSnapshot{path: k},
		[]byte("moved"),
	).run(); !errors.Is(
		err,
		errConflict,
	) {
		t.Fatalf("want errConflict, got %v", err)
	}
}

func TestCommitClean_WritesBoth(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	snap := snapshotted(t, s, "original")
	if err := newMoveCommit(snap, []byte("rendered"), fileSnapshot{path: k}, []byte("moved")).run(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Clean(s))
	if string(got) != "rendered" {
		t.Fatalf("src: %q", got)
	}
	got, _ = os.ReadFile(filepath.Clean(k))
	if string(got) != "moved" {
		t.Fatalf("sink: %q", got)
	}
}

// Copy mode writes only the sink, but a mutated source still conflicts: the
// rendered sink was derived from a stale parse. The source snapshot lives in
// verifyOnly, so copy locks only the sink sidecar and verifies source lock-free.
func TestCommitSingle_VerifiesSourceSnapshot(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "sub", "b.go")
	snap := snapshotted(t, s, "original")
	if err := os.WriteFile(s, []byte("mutated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newCopyCommit(snap, fileSnapshot{path: k}, []byte("copied")).run(); !errors.Is(err, errConflict) {
		t.Fatalf("want errConflict, got %v", err)
	}
	if _, err := os.Stat(k); !os.IsNotExist(err) {
		t.Fatal("conflicting copy must not create sink")
	}
}

// noTempLitter asserts no temp file survived in dir: every failure path in
// the commit atom must clean up, or aborted runs accumulate *.tmp* files.
func noTempLitter(t *testing.T, dir string) {
	t.Helper()
	litter, err := filepath.Glob(filepath.Join(dir, "*.tmp*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(litter) > 0 {
		t.Errorf("temp-file litter left behind: %v", litter)
	}
}

// ADR-0001 atomicity: the sink is renamed first, so when that rename fails the
// source has not been touched — no declarations removed without landing. The
// beforeRename seam drops a directory at the sink target under the locks
// (after verify) so the sink rename fails deterministically (EISDIR).
func TestWritePair_SinkRenameFails(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	srcSnap := snapshotted(t, s, "original")
	k := filepath.Join(dir, "b.go")

	com := newMoveCommit(srcSnap, []byte("rendered"), fileSnapshot{path: k}, []byte("moved"))
	com.beforeRename = func() {
		_ = os.Mkdir(k, 0o750)
	}
	err := com.run()
	if err == nil {
		t.Fatal("want sink-rename error, got nil")
	}
	if !strings.Contains(err.Error(), "rename sink") {
		t.Errorf("error should name the failing step: %v", err)
	}
	got, readErr := os.ReadFile(filepath.Clean(s))
	if readErr != nil || string(got) != "original" {
		t.Errorf("source must be untouched when sink rename fails: %q (err %v)", got, readErr)
	}
	noTempLitter(t, dir)
}

// The other half: the sink committed but the source rename failed, so the user
// has duplicates but no data loss, and the error must name the sink that
// already holds the declarations. The beforeRename seam replaces the source
// with a directory so the sink commits and only the source rename fails (EISDIR).
func TestWritePair_SrcRenameFails(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	srcSnap := snapshotted(t, s, "original")
	k := filepath.Join(dir, "b.go")

	com := newMoveCommit(srcSnap, []byte("rendered"), fileSnapshot{path: k}, []byte("moved"))
	com.beforeRename = func() {
		_ = os.Remove(s)
		_ = os.Mkdir(s, 0o750)
	}
	err := com.run()
	if err == nil {
		t.Fatal("want src-rename error, got nil")
	}
	if !strings.Contains(err.Error(), "sink already committed at "+k) {
		t.Errorf("error must flag the committed sink for manual recovery: %v", err)
	}
	got, readErr := os.ReadFile(filepath.Clean(k))
	if readErr != nil || string(got) != "moved" {
		t.Errorf("sink must stay committed when src rename fails: %q (err %v)", got, readErr)
	}
	noTempLitter(t, dir)
}

// A conflicting commit writes nothing — including the temp files it staged
// before taking the locks.
func TestCommitConflict_NoTempLitter(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "b.go")
	snap := snapshotted(t, s, "original")
	if err := os.WriteFile(s, []byte("mutated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newMoveCommit(
		snap,
		[]byte("rendered"),
		fileSnapshot{path: k},
		[]byte("moved"),
	).run(); !errors.Is(
		err,
		errConflict,
	) {
		t.Fatalf("want errConflict, got %v", err)
	}
	noTempLitter(t, dir)

	if err := newCopyCommit(snap, fileSnapshot{path: k}, []byte("copied")).run(); !errors.Is(err, errConflict) {
		t.Fatalf("copy: want errConflict, got %v", err)
	}
	noTempLitter(t, dir)
}

// When MkdirAll creates some ancestors (a/, a/b/) then fails on a leaf name
// over the FS limit, the partially created tree must be rolled back, not
// leaked — a package-less directory is a `go build ./...` hazard. The rollback
// starts at a path deeper than MkdirAll created, so it must skip-and-climb.
func TestStaging_MkdirAllFailureRollsBackCreatedDirs(t *testing.T) {
	dir := t.TempDir()
	leaf := strings.Repeat("d", 300) // over every mainstream FS name limit
	sink := filepath.Join(dir, "a", "b", leaf, "x.go")

	err := commit{entries: []commitEntry{
		{
			label:         "sink",
			snap:          fileSnapshot{path: sink},
			data:          []byte("x"),
			wrapRenameErr: func(e error) error { return e },
		},
	}}.run()
	if err == nil {
		t.Skip("filesystem accepts 300-byte directory names; recipe does not apply")
	}
	if !strings.Contains(err.Error(), "write sink temp") {
		t.Errorf("error should name the staging step: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(statErr) {
		t.Errorf("partially created sink dir tree leaked after MkdirAll failure: stat err %v", statErr)
	}
}

// writeTempFile MkdirAlls the target dir immediately before creating the temp,
// so fs.ErrNotExist from staging can only mean a concurrent run removed the dir
// in between — a transient race a re-run absorbs, so it must classify as
// errConflict (ADR-0001), not a hard exit 1. Other staging failures stay non-retryable.
func TestStagingVanishedDirClassifiesAsConflict(t *testing.T) {
	vanished := wrapStageErr("sink", &fs.PathError{Op: "open", Path: "sub/x.go.tmp1", Err: fs.ErrNotExist})
	if !errors.Is(vanished, errConflict) {
		t.Errorf("vanished-dir staging failure must be retryable (errConflict): %v", vanished)
	}
	if !errors.Is(vanished, fs.ErrNotExist) {
		t.Errorf("classification must preserve the underlying cause: %v", vanished)
	}
	if !strings.Contains(vanished.Error(), "write sink temp") {
		t.Errorf("descriptive staging text lost: %v", vanished)
	}
	if other := wrapStageErr("sink", fs.ErrPermission); errors.Is(other, errConflict) {
		t.Errorf("non-ENOENT staging failure must not masquerade as a retryable conflict: %v", other)
	}
}

// A pre-image that cannot be re-read (permission denied) is an operational
// error, not a retryable conflict — retrying cannot fix EACCES.
func TestVerify_ReadErrorIsNotConflict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0 does not block reads on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	snap := snapshotted(t, s, "original")
	if err := os.Chmod(s, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s, 0o600) })

	err := lockCommit(snap).verify()
	if err == nil {
		t.Fatal("want read error, got nil")
	}
	if errors.Is(err, errConflict) {
		t.Fatalf("permission error must not masquerade as a retryable conflict: %v", err)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("want wrapped fs.ErrPermission, got %v", err)
	}
}

// When a later sidecar lock cannot be acquired, the locks already taken must
// be released, or an aborted commit leaves the first file locked until process
// exit. The second path's directory is read-only so its sidecar cannot be created.
func TestLockAllPartialAcquireRollback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only directory bits do not block file creation on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root creates through permission bits")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	rodir := filepath.Join(dir, "ro")
	if err := os.Mkdir(rodir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rodir, 0o700) })
	b := filepath.Join(rodir, "b.go") // sorts after a.go: acquired second

	c := lockCommit(fileSnapshot{path: a}, fileSnapshot{path: b})
	if _, err := c.lockAll(); err == nil {
		t.Fatal("want lock error for read-only sidecar dir, got nil")
	}

	// A fresh acquire on a.go must not block: locks exclude between fds, so a
	// leaked first lock would block forever.
	acquired := make(chan struct{})
	go func() {
		release, err := acquireFileLock(a)
		if err != nil {
			t.Error(err)
			return
		}
		close(acquired)
		_ = release()
	}()
	select {
	case <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("first lock leaked: partial acquire was not rolled back")
	}
}

func TestCommitSingle_Clean(t *testing.T) {
	dir := t.TempDir()
	s := filepath.Join(dir, "a.go")
	k := filepath.Join(dir, "sub", "b.go")
	snap := snapshotted(t, s, "original")
	if err := newCopyCommit(snap, fileSnapshot{path: k}, []byte("copied")).run(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Clean(k))
	if string(got) != "copied" {
		t.Fatalf("sink: %q", got)
	}
}

// temp+rename must not replace a file's permission bits with os.CreateTemp's
// 0600, and a new sink must get a regular 0644, not a private file.
func TestCommit_PreservesFileModes(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "b.go")
	writeFile(t, a, "package p\n\nfunc Foo() {}\n\nfunc Bar() {}\n")
	if err := os.Chmod(a, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Config{Source: a, Sink: b, Regex: "^Foo$", Move: true}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{a: 0o644, b: 0o644} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
		}
	}

	c := filepath.Join(dir, "c.go")
	writeFile(t, c, "package p\n\nfunc Existing() {}\n")
	if err := os.Chmod(c, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Config{Source: b, Sink: c, Regex: "^Foo$", Move: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("pre-existing sink mode = %o, want it preserved as 600", got)
	}
}

// Directories created for a new sink must be traversable: group read without
// group execute (the old 0o740) lets the group list the dir but not open
// anything inside it.
func TestCommit_NewDirGroupTraversable(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "sub", "b.go")
	writeFile(t, a, "package p\n\nfunc Foo() {}\n\nfunc Bar() {}\n")
	if _, err := Run(Config{Source: a, Sink: b, Regex: "^Foo$", Move: true}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(b))
	if err != nil {
		t.Fatal(err)
	}
	perm := info.Mode().Perm()
	if perm&0o700 != 0o700 {
		t.Errorf("dir mode = %o: owner must keep rwx", perm)
	}
	if perm&0o040 != 0 && perm&0o010 == 0 {
		t.Errorf("dir mode = %o: group can read the listing but not traverse", perm)
	}
}

// Two case-spellings of the same path prefix must produce an identical
// acquisition sequence so case-insensitive volumes (macOS APFS) cannot AB-BA
// deadlock. Pure (no FS access): proves the sort logic regardless of the volume.
func TestCanonicalLockOrderCaseFolded(t *testing.T) {
	dir := t.TempDir()

	// On a case-insensitive FS B.go and b.go are one file; byte-wise 'B' < 'a',
	// so without folding the two snaps sets yield opposite sequences.
	bUpper := filepath.Join(dir, "B.go")
	bLower := filepath.Join(dir, "b.go")
	a := filepath.Join(dir, "a.go")

	snaps1 := []fileSnapshot{{path: bUpper}, {path: a}}
	snaps2 := []fileSnapshot{{path: bLower}, {path: a}}

	order1, err := canonicalLockOrder(snaps1)
	if err != nil {
		t.Fatal(err)
	}
	order2, err := canonicalLockOrder(snaps2)
	if err != nil {
		t.Fatal(err)
	}
	if len(order1) != len(order2) {
		t.Fatalf("different lengths: %v vs %v", order1, order2)
	}
	for i := range order1 {
		if !strings.EqualFold(order1[i], order2[i]) {
			t.Errorf(
				"lock order differs at position %d: %q vs %q — "+
					"case-aliased paths must produce the same acquisition sequence",
				i, order1[i], order2[i],
			)
		}
	}
}

// Two entries whose paths are case-aliased spellings of one not-yet-existing
// file (Box.go vs box.go) must be rejected as a duplicate write. Before the
// pathFoldKey fix they compared unequal byte-wise, both passed, and the second
// rename clobbered the first inode at commit — silent data loss.
func TestCheckInvariants_CaseAliasedNewTargets(t *testing.T) {
	dir := t.TempDir()
	c := commit{entries: []commitEntry{
		{label: "sink1", snap: fileSnapshot{path: filepath.Join(dir, "new", "Box.go")}, data: []byte("A")},
		{label: "sink2", snap: fileSnapshot{path: filepath.Join(dir, "new", "box.go")}, data: []byte("B")},
	}}
	err := c.checkInvariants()
	if err == nil || !strings.Contains(err.Error(), "duplicate write targets") {
		t.Fatalf("checkInvariants = %v, want duplicate-write-targets error for case-aliased new sinks", err)
	}
}

// A verify-only path that is a case-aliased spelling of a written entry's path
// must be caught.
func TestCheckInvariants_CaseAliasedVerifyOnlyOverlap(t *testing.T) {
	dir := t.TempDir()
	c := commit{
		entries: []commitEntry{
			{label: "sink", snap: fileSnapshot{path: filepath.Join(dir, "Out.go")}, data: []byte("A")},
		},
		verifyOnly: []fileSnapshot{{path: filepath.Join(dir, "out.go")}},
	}
	err := c.checkInvariants()
	if err == nil || !strings.Contains(err.Error(), "overlaps written entry") {
		t.Fatalf("checkInvariants = %v, want verify-only overlap error for case-aliased path", err)
	}
}

// TestCanonicalLockOrderNormalizationFolded pins the Unicode-normalization
// fold in the lock-sort key. APFS is normalization-insensitive: the NFC
// ("café") and NFD ("café") spellings of café.go name one inode,
// but are neither byte-equal nor EqualFold-equal. With a third path that
// sorts BETWEEN the two encodings ("caff.go": byte 'f' is > NFD's 'e' and <
// NFC's 0xc3), a ToLower-only key sorts the pair in opposite orders across
// two runs — the AB-BA deadlock ADR-0001 exists to prevent. Pure (no FS access).
func TestCanonicalLockOrderNormalizationFolded(t *testing.T) {
	dir := t.TempDir()
	nfc := filepath.Join(dir, "café.go")  // café, é as one code point
	nfd := filepath.Join(dir, "café.go") // café, e + combining acute
	mid := filepath.Join(dir, "caff.go")  // sorts between NFD and NFC byte-wise

	order1, err := canonicalLockOrder([]fileSnapshot{{path: nfc}, {path: mid}})
	if err != nil {
		t.Fatal(err)
	}
	order2, err := canonicalLockOrder([]fileSnapshot{{path: nfd}, {path: mid}})
	if err != nil {
		t.Fatal(err)
	}
	if len(order1) != len(order2) {
		t.Fatalf("different lengths: %v vs %v", order1, order2)
	}
	sameLogicalPath := func(x, y string) bool {
		return strings.EqualFold(norm.NFC.String(x), norm.NFC.String(y))
	}
	for i := range order1 {
		if !sameLogicalPath(order1[i], order2[i]) {
			t.Errorf(
				"lock order differs at position %d: %q vs %q — "+
					"NFC/NFD-aliased paths must produce the same acquisition sequence",
				i, order1[i], order2[i],
			)
		}
	}
}

// Two entries whose paths are NFC vs NFD spellings of one not-yet-existing
// file must be rejected: a ToLower-only pathFoldKey compares them unequal,
// both pass, and the second rename clobbers the first inode — silent data loss.
func TestCheckInvariants_NormalizationAliasedNewTargets(t *testing.T) {
	dir := t.TempDir()
	c := commit{entries: []commitEntry{
		{label: "sink1", snap: fileSnapshot{path: filepath.Join(dir, "new", "café.go")}, data: []byte("A")},
		{label: "sink2", snap: fileSnapshot{path: filepath.Join(dir, "new", "café.go")}, data: []byte("B")},
	}}
	err := c.checkInvariants()
	if err == nil || !strings.Contains(err.Error(), "duplicate write targets") {
		t.Fatalf("checkInvariants = %v, want duplicate-write-targets error for NFC/NFD-aliased new sinks", err)
	}
}

// An NFC source and NFD sink spelling of one new file must be reported as the
// same file, so the move is rejected before it clobbers one inode. No inode
// exists yet, so identity rides on the fold key.
func TestSameFile_NormalizationAliasedNewSink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "new", "café.go")
	snk := filepath.Join(dir, "new", "café.go")
	same, err := sameFile(src, snk)
	if err != nil {
		t.Fatal(err)
	}
	if !same {
		t.Fatalf("sameFile(NFC, NFD) = false, want true for normalization-aliased new sink")
	}
}

// On a case-insensitive FS, lockAll given both "a.go" and "A.go" (same inode)
// must complete without self-deadlocking.
func TestLockAllCaseInsensitiveDedup(t *testing.T) {
	dir := t.TempDir()
	probeA := filepath.Join(dir, "probe.go")
	if err := os.WriteFile(probeA, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoA, err := os.Stat(probeA)
	if err != nil {
		t.Fatal(err)
	}
	probeB := filepath.Join(dir, "PROBE.GO")
	infoB, err := os.Stat(probeB)
	if err != nil {
		t.Skipf("FS is case-sensitive (stat %q: %v) — case-insensitive volumes only", probeB, err)
	}
	if !os.SameFile(infoA, infoB) {
		t.Skip("FS is case-sensitive — case-insensitive volumes only")
	}

	// Three spellings, not two: with more aliases than acquired locks the dedup
	// walk must index the held-lock list, not the sorted path list — a
	// paths-indexed walk reads past the held list and panics here.
	p := filepath.Join(dir, "a.go")
	pUpper := filepath.Join(dir, "A.go")
	pUpper2 := filepath.Join(dir, "A.GO")
	c := lockCommit(fileSnapshot{path: p}, fileSnapshot{path: pUpper}, fileSnapshot{path: pUpper2})
	done := make(chan struct{})
	go func() {
		defer close(done)
		release, err := c.lockAll()
		if err != nil {
			t.Error(err)
			return
		}
		release()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: case-aliased snapshot paths must collapse to one lock on case-insensitive FS")
	}
}
