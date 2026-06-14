package mover

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
)

// topLevelNodes yields each top-level declaration node of f paired with the
// keyword token that introduces it: token.FUNC for a *ast.FuncDecl, and the
// enclosing GenDecl's token (token.TYPE / token.VAR / token.CONST) for each
// *ast.TypeSpec or *ast.ValueSpec it contains. Import declarations are skipped
// — they are carried and re-resolved by goimports, never part of the
// package-name or reference walks.
//
// The token is the minimal parent context a spec needs to spell a var/const
// selector key ([specKeys]) without re-deriving its GenDecl; callers that only
// need node identity range with `for _, n := range …` and ignore it. It is the
// single top-level walk behind the package-name collector ([validateImportAliases]),
// the stranded-reference check ([validateStrandedRefs] and its reverse pass),
// the destination-dir map ([buildPlanDest]), and analyze's fact collector.
func topLevelNodes(f *ast.File) iter.Seq2[token.Token, ast.Node] {
	return func(yield func(token.Token, ast.Node) bool) {
		for _, d := range f.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				if !yield(token.FUNC, x) {
					return
				}
			case *ast.GenDecl:
				if x.Tok == token.IMPORT {
					continue
				}
				for _, s := range x.Specs {
					if !yield(x.Tok, s) {
						return
					}
				}
			}
		}
	}
}

// fileSnapshot records the content hash of the exact bytes a parse ran on.
// The commit step re-reads the file and compares sums to detect concurrent
// writers (ADR-0001). exists=false means the file was absent at parse time
// and must still be absent at commit.
type fileSnapshot struct {
	path   string
	sum    [sha256.Size]byte
	exists bool
}

func newFileSnapshot(path string, data []byte) fileSnapshot {
	return fileSnapshot{path: path, sum: sha256.Sum256(data), exists: true}
}

// parseGoFile parses a Go source file with comments attached to nodes into
// a fresh FileSet, which must be used for all subsequent position lookups.
// Source and sink each get their own FileSet (see parseGoFileIfExists).
// Hash and AST come from one read so the snapshot matches what was parsed,
// for commit-time verify.
//
// The snapshot path is canonicalized through canonicalPath so the commit atom
// locks, verifies, and renames the real inode rather than a symlink spelling.
// The read and parse keep the caller's spelling (content is identical through a
// symlink, and the spelled filename feeds go/printer positions and analyze's
// file prefix); only the write-target snapshot is canonical.
func parseGoFile(path string) (*token.FileSet, *ast.File, fileSnapshot, error) {
	src, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, nil, fileSnapshot{}, fmt.Errorf("read %s: %w", path, err)
	}
	canon, err := canonicalPath(path)
	if err != nil {
		return nil, nil, fileSnapshot{}, err
	}
	fset := token.NewFileSet()
	// validateStrandedRefs depends on ast.Object resolution for reference
	// tracking. parser.SkipObjectResolution must NOT be added to this mode.
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, nil, fileSnapshot{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return fset, file, newFileSnapshot(canon, src), nil
}

// parseGoFileIfExists is like parseGoFile but returns nil ASTs and an
// exists=false snapshot when the file does not exist. Any other error is
// returned. The sink uses its own FileSet so position-based line heuristics
// in go/printer remain per-file when sink and moved decls are rendered
// separately.
//
// The not-yet-existing-sink snapshot path is canonicalized too (canonicalPath
// resolves the existing parent directory through any symlink and appends the
// absent base), so two aliased spellings of one new sink target one inode at
// commit — matching the exists branch parseGoFile already canonicalizes.
func parseGoFileIfExists(path string) (*token.FileSet, *ast.File, fileSnapshot, error) {
	fset, file, snap, err := parseGoFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			canon, cerr := canonicalPath(path)
			if cerr != nil {
				return nil, nil, fileSnapshot{}, cerr
			}
			return nil, nil, fileSnapshot{path: canon}, nil
		}
		return nil, nil, fileSnapshot{}, err
	}
	return fset, file, snap, nil
}
