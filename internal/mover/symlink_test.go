package mover

import (
	"os"
	"path/filepath"
	"testing"
)

func requireSymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
}

func TestCanonicalPath_ResolvesSymlinkedFile(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.go")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.go")
	requireSymlink(t, real, link)

	gotReal, err := canonicalPath(real)
	if err != nil {
		t.Fatal(err)
	}
	gotLink, err := canonicalPath(link)
	if err != nil {
		t.Fatal(err)
	}
	if gotReal != gotLink {
		t.Fatalf("symlink spellings did not collapse: real=%q link=%q", gotReal, gotLink)
	}
}

func TestCanonicalPath_ResolvesSymlinkedParentForNewSink(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	requireSymlink(t, realDir, linkDir)

	viaReal, err := canonicalPath(filepath.Join(realDir, "new.go"))
	if err != nil {
		t.Fatal(err)
	}
	viaLink, err := canonicalPath(filepath.Join(linkDir, "new.go"))
	if err != nil {
		t.Fatal(err)
	}
	if viaReal != viaLink {
		t.Fatalf("symlinked-parent spellings did not collapse: real=%q link=%q", viaReal, viaLink)
	}
}

func TestParseGoFile_CanonicalizesSymlinkPath(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.go")
	if err := os.WriteFile(real, []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.go")
	requireSymlink(t, real, link)

	_, _, snap, err := parseGoFile(link)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if snap.path != want {
		t.Fatalf("snapshot path not canonicalized: got %q want %q", snap.path, want)
	}
}

func TestParseGoFileIfExists_CanonicalizesNewSinkUnderSymlinkedDir(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	requireSymlink(t, realDir, linkDir)

	_, _, snap, err := parseGoFileIfExists(filepath.Join(linkDir, "new.go"))
	if err != nil {
		t.Fatal(err)
	}
	if snap.exists {
		t.Fatal("sink should not exist yet")
	}
	realResolved, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(realResolved, "new.go")
	if snap.path != want {
		t.Fatalf("new-sink snapshot path not canonicalized: got %q want %q", snap.path, want)
	}
}

// A rename onto the symlink spelling would replace the link with a regular
// file; the commit must instead write the real inode and leave the link.
func TestCommit_SymlinkedSourceWritesRealInodeKeepsLink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.go")
	if err := os.WriteFile(real, []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.go")
	requireSymlink(t, real, link)

	_, _, snap, err := parseGoFile(link)
	if err != nil {
		t.Fatal(err)
	}
	sink := filepath.Join(dir, "sink.go")
	if err := newMoveCommit(
		snap,
		[]byte("package p // new\n"),
		fileSnapshot{path: sink},
		[]byte("S"),
	).run(); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced with a regular file; rename did not target the real inode")
	}
	got, err := os.ReadFile(filepath.Clean(real))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "package p // new\n" {
		t.Fatalf("real file content: got %q want %q", got, "package p // new\n")
	}
}
