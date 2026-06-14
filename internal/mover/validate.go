package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"strings"
)

// errNoMatch is the sentinel behind every "no declarations matched" failure;
// the -json error path classifies it as kind "no_match" (jsonerr.go).
var errNoMatch = errors.New("no declarations matched")

type keyMode struct {
	prefix    bool
	skipBlank bool
}

// selectorKeyMode is the published plan/analyze selector vocabulary and
// golden contract: prefixed names, blank "_" kept.
var selectorKeyMode = keyMode{prefix: true, skipBlank: false}

// collisionKeyMode is the package-namespace view for duplicate detection: bare
// names, blank "_" dropped.
var collisionKeyMode = keyMode{prefix: false, skipBlank: true}

func declNameKeys(d ast.Decl, mode keyMode) []string {
	switch x := d.(type) {
	case *ast.FuncDecl:
		if x.Recv == nil || len(x.Recv.List) == 0 {
			return []string{x.Name.Name}
		}
		recv := receiverBaseName(x.Recv.List[0].Type)
		if recv == "" {
			return nil
		}
		return []string{recv + "." + x.Name.Name}
	case *ast.GenDecl:
		var keys []string
		for _, s := range x.Specs {
			keys = append(keys, specNameKeys(x.Tok, s, mode)...)
		}
		return keys
	}
	return nil
}

func specNameKeys(tok token.Token, s ast.Spec, mode keyMode) []string {
	switch ss := s.(type) {
	case *ast.TypeSpec:
		if mode.prefix {
			return []string{"type " + ss.Name.Name}
		}
		return []string{ss.Name.Name}
	case *ast.ValueSpec:
		prefix := ""
		if mode.prefix {
			prefix = "var "
			if tok == token.CONST {
				prefix = "const "
			}
		}
		keys := make([]string, 0, len(ss.Names))
		for _, n := range ss.Names {
			if mode.skipBlank && n.Name == "_" {
				continue
			}
			keys = append(keys, prefix+n.Name)
		}
		return keys
	}
	return nil
}

// declKeys returns the JSON Matched report key forms (published contract):
// func "Foo", method "T.Foo", "type T", "var X", "const X" (one per declared
// name).
func declKeys(d ast.Decl) []string { return declNameKeys(d, selectorKeyMode) }

func specKeys(tok token.Token, s ast.Spec) []string {
	return specNameKeys(tok, s, selectorKeyMode)
}

func collisionKeys(d ast.Decl) []string { return declNameKeys(d, collisionKeyMode) }

// packageLevelNames returns the package-block names a decl binds: collisionKeys
// minus methods, which bind a receiver-scoped name.
func packageLevelNames(d ast.Decl) []string {
	if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil && len(fn.Recv.List) > 0 {
		return nil
	}
	return collisionKeys(d)
}

func receiverBaseName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return receiverBaseName(t.X)
	case *ast.ParenExpr: // (T), (*T)
		return receiverBaseName(t.X)
	case *ast.IndexExpr: // R[T]
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.IndexListExpr: // R[T, U]
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name
		}
	}
	return ""
}

func selectionSummary(cfg Config) string {
	parts := make([]string, 0, 2)
	if cfg.Receiver != "" {
		parts = append(parts, fmt.Sprintf("-receiver %q", cfg.Receiver))
	}
	if cfg.Regex != "" {
		parts = append(parts, fmt.Sprintf("-regex %q", cfg.Regex))
	}
	return strings.Join(parts, " ")
}

// validateEntries runs every pre-write invariant over a fully built plan: the
// per-entry structural checks, the cross-entry key-disjointness check, then
// validateStrandedRefs once over all entries. The single composition both
// runSplit (N) and the N=1 path call, so ordering and attribution cannot drift.
func validateEntries(src *ast.File, srcPath string, move bool, entries []splitEntry, attrib entryErrFunc) error {
	for i := range entries {
		op := entries[i].op
		if err := validateRenderOpStructural(op, op.OrigSink, src); err != nil {
			return attrib(i, op.SinkPath, err)
		}
	}
	if err := validatePlanKeysDisjoint(entries); err != nil {
		return err
	}
	return validateStrandedRefs(src, srcPath, move, entries, attrib)
}

// validateRenderOp validates one built op through validateEntries (N=1). Used
// by unit tests that assert one op's invariants in isolation.
func validateRenderOp(op renderOp) error {
	return validateEntries(
		op.SrcFile, op.SrcPath, op.Move,
		[]splitEntry{{op: op, extracted: op.extracted}},
		rawEntryErr,
	)
}

// errSameDirCopy is the same-directory copy rejection (exit 1, kind "failed"):
// the source keeps the declarations, so the package would gain duplicate names
// and stop compiling. One message used by the live pipeline and the single-shot
// dry-run preview (runDryRun), so the two paths can't drift.
func errSameDirCopy(srcPath, sinkPath string) error {
	return fmt.Errorf(
		"cannot copy within the same directory: source %s and sink %s are in the same package, so the copied declarations would duplicate the originals and the package would no longer compile; use the move command, or copy into a different directory",
		srcPath,
		sinkPath,
	)
}

// validateRenderOpStructural runs every per-entry pre-write invariant except
// the stranded-reference check, which validateStrandedRefs runs once over all
// entries.
func validateRenderOpStructural(op renderOp, origSink, origSrc *ast.File) error {
	if len(op.SinkFile.Decls) == op.OrigSinkDeclCount {
		selection := op.Selection
		if selection == "" {
			selection = "selection criteria"
		}
		return fmt.Errorf("%w in %s for %s", errNoMatch, op.SrcPath, selection)
	}
	if origSink != nil && origSink.Name.Name != origSrc.Name.Name {
		return fmt.Errorf(
			"sink %s has package %q, but source %s has package %q",
			op.SinkPath, origSink.Name.Name, op.SrcPath, origSrc.Name.Name,
		)
	}
	sameF, err := sameFile(op.SrcPath, op.SinkPath)
	if err != nil {
		return err
	}
	if sameF {
		return fmt.Errorf(
			"source %s and sink %s are the same file: a file cannot be its own sink; choose a different sink",
			op.SrcPath,
			op.SinkPath,
		)
	}
	same, err := sameDir(op.SrcPath, op.SinkPath)
	if err != nil {
		return err
	}
	if !op.Move && same {
		return errSameDirCopy(op.SrcPath, op.SinkPath)
	}
	type fileRole struct {
		file *ast.File
		path string
		role string
	}
	roles := []fileRole{{origSrc, op.SrcPath, "source"}}
	if origSink != nil {
		roles = append(roles, fileRole{origSink, op.SinkPath, "sink"})
	}
	for _, r := range roles {
		if ast.IsGenerated(r.file) {
			if r.role == "source" {
				return fmt.Errorf(
					"cannot %s declarations out of generated file %s: generated files should be changed at the generator source",
					op.opVerb(),
					r.path,
				)
			}
			return fmt.Errorf(
				"cannot write to generated file %s: generated files should be changed at the generator source",
				r.path,
			)
		}
		if fileImportsC(r.file) {
			if r.role == "source" {
				return fmt.Errorf(
					"cannot %s declarations out of cgo file %s: import \"C\" and its preamble are file-sensitive",
					op.opVerb(),
					r.path,
				)
			}
			return fmt.Errorf(
				"cannot write to cgo file %s: import \"C\" and its preamble are file-sensitive",
				r.path,
			)
		}
		if fileHasDotImport(r.file) {
			if r.role == "source" {
				return fmt.Errorf(
					"cannot %s declarations out of %s: source has dot imports, which obscure dependencies; refactor to qualified imports first",
					op.opVerb(),
					r.path,
				)
			}
			return fmt.Errorf(
				"cannot write to %s: sink has dot imports, which obscure dependencies and defeat collision detection; refactor to qualified imports first",
				r.path,
			)
		}
	}
	if err := validateDirectives(op, same); err != nil {
		return err
	}
	if err := validateBuildConstraints(op); err != nil {
		return err
	}
	if err := validateImportAliases(op, origSink, origSrc); err != nil {
		return err
	}
	existing := make(map[string]bool)
	for i := range op.OrigSinkDeclCount {
		for _, k := range collisionKeys(op.SinkFile.Decls[i]) {
			existing[k] = true
		}
	}
	for i := op.OrigSinkDeclCount; i < len(op.SinkFile.Decls); i++ {
		for _, k := range collisionKeys(op.SinkFile.Decls[i]) {
			if existing[k] {
				return fmt.Errorf(
					"cannot write to %s: declaration %s already exists in sink",
					op.SinkPath,
					k,
				)
			}
		}
	}
	return nil
}

// validateDirectives rejects cross-directory operations on declarations
// carrying //go:embed or //go:linkname; same-directory moves are allowed.
func validateDirectives(op renderOp, sameDirHint bool) error {
	embed, linkname := travellingDirectives(op.extracted)
	if !embed && !linkname {
		return nil
	}
	if sameDirHint {
		return nil
	}
	if embed {
		return fmt.Errorf(
			"cannot %s declarations carrying //go:embed into a different directory %s: embed patterns are directory-relative, so the embedded files would silently change; move within the source directory or relocate the embedded files first",
			op.opVerb(),
			op.SinkPath,
		)
	}
	return fmt.Errorf(
		"cannot %s declarations carrying //go:linkname into a different directory %s: the directive binds a symbol of the source package; move within the source directory or refactor first",
		op.opVerb(),
		op.SinkPath,
	)
}

// validateImportAliases rejects a split whose sink and source bind the same
// local import name to different paths, or where a moved decl and an import
// shadow each other in either direction. Unaliased names are guessed from the
// path, so the check can over-reject; the escape hatch is an explicit alias.
func validateImportAliases(op renderOp, origSink, origSrc *ast.File) error {
	if origSink == nil {
		return nil
	}
	sinkBindings := importBindings(origSink)
	sinkByName := make(map[string]importBinding, len(sinkBindings))
	for _, b := range sinkBindings {
		sinkByName[b.name] = b
	}

	sinkDeclNames := make(map[string]bool)
	for _, d := range origSink.Decls {
		for _, k := range packageLevelNames(d) {
			sinkDeclNames[k] = true
		}
	}

	for _, sb := range importBindings(origSrc) {
		if other, ok := sinkByName[sb.name]; ok && other.path != sb.path {
			return fmt.Errorf(
				"cannot write to %s: source %s %s but the sink %s; both bind %s, so the moved code would not compile or would resolve to the wrong package — add an explicit alias to one of the imports",
				op.SinkPath,
				op.SrcPath,
				describeImport(sb),
				describeImport(other),
				sb.name,
			)
		}
		if sinkDeclNames[sb.name] {
			return fmt.Errorf(
				"cannot write to %s: source %s %s but the sink declares %s at package level; the moved code's %s would resolve to that declaration — add an explicit alias to the import or rename the sink declaration",
				op.SinkPath,
				op.SrcPath,
				describeImport(sb),
				sb.name,
				sb.name,
			)
		}
	}

	for i := op.OrigSinkDeclCount; i < len(op.SinkFile.Decls); i++ {
		for _, k := range packageLevelNames(op.SinkFile.Decls[i]) {
			if b, ok := sinkByName[k]; ok {
				return fmt.Errorf(
					"cannot write to %s: moved declaration %s would shadow the sink's import of %q (bound as %s); rename the declaration or add an explicit alias to the import",
					op.SinkPath,
					k,
					b.path,
					b.name,
				)
			}
		}
	}

	return nil
}

// validateBuildConstraints guards two constraint sources: filename-implied
// constraints (_GOOS/_GOARCH/_test suffixes) must match on both filenames, and
// explicit //go:build lines must match on an existing sink (a new sink inherits
// the source's).
func validateBuildConstraints(op renderOp) error {
	srcImplied := filenameImpliedConstraints(op.SrcPath)
	sinkImplied := filenameImpliedConstraints(op.SinkPath)
	if !sameStringSlice(srcImplied, sinkImplied) {
		return fmt.Errorf(
			"cannot %s declarations between files with different filename-implied build constraints: source %s implies %v but sink %s implies %v — rename the sink to carry the same _GOOS/_GOARCH/_test suffix",
			op.opVerb(),
			op.SrcPath,
			srcImplied,
			op.SinkPath,
			sinkImplied,
		)
	}

	srcConstraints := buildConstraintLinesFromAST(op.SrcFile)
	if op.SinkIsNew {
		return nil
	}

	sinkConstraints := buildConstraintLinesFromAST(op.OrigSink)
	if sameStringSlice(srcConstraints, sinkConstraints) {
		return nil
	}
	if len(srcConstraints) == 0 {
		return fmt.Errorf(
			"cannot move declarations into sink with different build constraints: source %s is unconstrained but sink %s has build constraints",
			op.SrcPath,
			op.SinkPath,
		)
	}
	return fmt.Errorf(
		"cannot move build-constrained declarations into sink with different build constraints: source %s and sink %s have different build constraints",
		op.SrcPath,
		op.SinkPath,
	)
}
