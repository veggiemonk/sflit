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

// fileSnapshot records the content hash of the bytes a parse ran on; the commit
// step re-reads and compares sums to detect concurrent writers (ADR-0001).
// exists=false means the file was absent at parse time and must still be absent
// at commit.
type fileSnapshot struct {
	path   string
	sum    [sha256.Size]byte
	exists bool
}

func newFileSnapshot(path string, data []byte) fileSnapshot {
	return fileSnapshot{path: path, sum: sha256.Sum256(data), exists: true}
}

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
