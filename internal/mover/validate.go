package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"strings"
)

// errNoMatch is the sentinel behind every "no declarations matched" failure.
// The CLI's -json error path classifies it as kind "no_match" (jsonerr.go), so
// an orchestrator fanning out splits can tell an empty selection (often
// expected) apart from a real operation failure. Wrapped, not returned bare, so
// the message still names the source file and selection.
var errNoMatch = errors.New("no declarations matched")

// keyMode spells a GenDecl's spec names into keys two ways from one walk:
// the selector/report vocabulary (declKeys, specKeys) and the
// package-namespace duplicate-detection keys (collisionKeys). The FuncDecl arm
// is identical for both, so only these two flags vary.
type keyMode struct {
	prefix    bool // prepend "type "/"var "/"const " — the selector vocabulary
	skipBlank bool // drop the blank identifier "_" (irrelevant to collisions)
}

// selectorKeyMode is the published -plan/-analyze selector vocabulary and
// golden contract: prefixed names, blank "_" kept (1:1 with declared names).
var selectorKeyMode = keyMode{prefix: true, skipBlank: false}

// collisionKeyMode is the Go package-namespace view for duplicate detection:
// bare names, blank "_" dropped (it never collides).
var collisionKeyMode = keyMode{prefix: false, skipBlank: true}

// declNameKeys is the single declaration-name walk behind declKeys,
// collisionKeys, and (per spec) specKeys. A method with an unresolvable
// generic receiver yields no key, matching the contract that such methods are
// key-less.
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

// specNameKeys spells one GenDecl spec per mode: TypeSpec to a type name,
// ValueSpec to one key per declared name (handles `var a, b = …`).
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

// declKeys returns stable name keys for the JSON Matched report.
//
//	plain func:   ["Foo"]
//	method:       ["T.Foo"] (receiver base type)
//	type decl:    ["type T"]  (one entry per TypeSpec in the group)
//	var decl:     ["var X"]   (one entry per declared name, handles `var a, b = …`)
//	const decl:   ["const X"]
func declKeys(d ast.Decl) []string { return declNameKeys(d, selectorKeyMode) }

// specKeys returns the declKeys-style name keys for one spec of a GenDecl
// with the given keyword token.
func specKeys(tok token.Token, s ast.Spec) []string {
	return specNameKeys(tok, s, selectorKeyMode)
}

// collisionKeys returns names in the namespaces that matter for duplicate
// declarations in a Go package. Top-level funcs, types, vars, and consts share
// the package block, while methods are keyed by receiver type plus method name.
func collisionKeys(d ast.Decl) []string { return declNameKeys(d, collisionKeyMode) }

// packageLevelNames returns the package-block names a decl binds: its
// collisionKeys minus methods, which bind a receiver-scoped name ("Recv.Method")
// rather than a package-level identifier. validateImportAliases uses it both
// directions — a source import's local name shadowed by a sink package-level
// name (Direction A), and a moved declaration shadowing a sink import
// (Direction B) — so the method filter is structural (a FuncDecl receiver), not
// a "."-in-key sniff on the serialized collision key.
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
// structural checks per entry ([validateRenderOpStructural]), the cross-entry
// key-disjointness check ([validatePlanKeysDisjoint]), then the
// stranded-reference check once over all entries ([validateStrandedRefs], the
// destination-package model). It is the single composition both runSplit (N
// entries) and the N=1 path ([validateRenderOp], used by the unit tests) call,
// so validation ordering and attribution cannot drift between them.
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

// validateRenderOp validates one built op through the production composition
// ([validateEntries] with a single entry, the N=1 case of a split). It exists
// only for the unit tests that assert one op's invariants in isolation;
// production always reaches validateEntries via runSplit. Being a thin N=1
// adapter — not a re-composition of the same checks — is what keeps it from
// drifting from the production validation path.
func validateRenderOp(op renderOp) error {
	return validateEntries(
		op.SrcFile, op.SrcPath, op.Move,
		[]splitEntry{{op: op, extracted: op.extracted}},
		rawEntryErr,
	)
}

// validateRenderOpStructural runs every pre-write invariant except the
// stranded-reference check: empty selection, package match, file identity,
// same-directory copy, per-file role guards, directives, build constraints,
// import-alias collisions, and package-namespace collisions. Splitting this
// out lets every entry reuse the structural checks while [validateStrandedRefs]
// runs once over all entries (the destination-package model computes directory
// identity itself, so no sameDir result is threaded out).
func validateRenderOpStructural(op renderOp, origSink, origSrc *ast.File) error {
	// Empty selection: op's sink has no decls appended beyond the original.
	if len(op.SinkFile.Decls) == op.OrigSinkDeclCount {
		selection := op.Selection
		if selection == "" {
			selection = "selection criteria"
		}
		return fmt.Errorf("%w in %s for %s", errNoMatch, op.SrcPath, selection)
	}
	// Package mismatch.
	if origSink != nil && origSink.Name.Name != origSrc.Name.Name {
		return fmt.Errorf(
			"sink %s has package %q, but source %s has package %q",
			op.SinkPath, origSink.Name.Name, op.SrcPath, origSrc.Name.Name,
		)
	}
	// Identity: a file cannot be its own sink. On move, commit renames the
	// rendered sink in and then the rendered source — which no longer holds
	// the selected declarations — over it, so they vanish; on copy, the sink
	// would duplicate every selected declaration. Guarded before the
	// mode-specific checks below.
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
	// Compute sameDir once; used for the copy guard below and threaded into
	// validateDirectives to avoid a redundant stat.
	same, err := sameDir(op.SrcPath, op.SinkPath)
	if err != nil {
		return err
	}
	// Same-directory copy: the source keeps every selected declaration, so a
	// sink in the same directory (same package) would gain duplicates and the
	// package would no longer compile. Copying is only valid into a different
	// directory (same package name, different package).
	if !op.Move && same {
		return fmt.Errorf(
			"cannot copy within the same directory: source %s and sink %s are in the same package, so the copied declarations would duplicate the originals and the package would no longer compile; use -move to move them, or copy into a different directory",
			op.SrcPath,
			op.SinkPath,
		)
	}
	// Per-file-role guards: generated, cgo, and dot-import checks apply to
	// both source and sink with role-appropriate messages. Appending to a
	// generated or cgo file is unsafe; a dot-import sink defeats the
	// parse-level collision check below.
	type fileRole struct {
		file *ast.File
		path string
		role string // "source" or "sink"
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
	// Collisions: Go package-namespace keys from the appended tail against keys
	// from the pre-existing head. This prevents writing invalid Go such as a
	// sink that already has `var Foo` receiving `func Foo`.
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
// carrying //go:embed or //go:linkname: embed patterns resolve relative to
// the directory of the file containing the directive, so the operation
// would compile green yet silently embed different files; linkname binds a
// symbol of the package the declaration lives in. Same-directory moves are
// allowed — rendering carries the directive's required blank import into
// the sink (see requiredBlankImports).
// sameDirHint is the precomputed sameDir result from validateRenderOpStructural.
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

// validateImportAliases rejects a split whose sink already binds an alias
// the source binds to a different path: carryNamedImports re-adds the
// source's named imports to the combined sink, so the written file would
// declare one alias twice and not compile. Like the dot-import rule, the
// check is file-wide rather than per moved declaration — conservative, but
// it fails before anything is written.
//
// It also checks two adjacent directions, each over the full local binding of
// every import — alias if written, else the parse-level guess
// (implicitImportName) — so unaliased imports are covered too:
//   - Direction A (source import binding vs sink decl): if a source import's
//     local name equals a package-level declared name in the sink, the moved
//     code's qualified use resolves to that declaration (or the carried import
//     is pruned as shadowed), breaking the sink.
//   - Direction B (moved decl vs sink import binding): if a moved declaration's
//     name equals a sink import's local name, the declaration shadows the
//     import in the combined sink and goimports prunes it.
//
// Because unaliased local names are guessed from the path, the check can
// over-reject when a package's name differs from its import-path base (e.g.
// two distinct paths whose base is "template"); this conservative false
// rejection is accepted like the dot-import rule, and the escape hatch is to
// add an explicit alias — which routes back through the same comparison.
func validateImportAliases(op renderOp, origSink, origSrc *ast.File) error {
	if origSink == nil {
		return nil
	}
	sinkBindings := importBindings(origSink)
	sinkByName := make(map[string]importBinding, len(sinkBindings))
	for _, b := range sinkBindings {
		sinkByName[b.name] = b
	}

	// Sink package-level declared names for Direction A (funcs without
	// receivers, types, vars, consts — methods do NOT bind package-level
	// names; packageLevelNames drops them).
	sinkDeclNames := make(map[string]bool)
	for _, d := range origSink.Decls {
		for _, k := range packageLevelNames(d) {
			sinkDeclNames[k] = true
		}
	}

	for _, sb := range importBindings(origSrc) {
		// Same local name bound to different paths on each side: the carried
		// import would redeclare the sink's binding (alias side) or the moved
		// code's qualified use would silently resolve to the wrong package
		// (unaliased side). Either way the written sink is broken.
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
		// Direction A: the source import's local name is declared at package
		// level in the sink, shadowing it for the moved code.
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

	// Direction B: a moved declaration name equals a sink import's local name;
	// the declaration shadows the import and goimports prunes it. Collect the
	// declarations appended to the sink (the tail beyond OrigSinkDeclCount).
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

// validateBuildConstraints guards two independent constraint sources between
// source and sink:
//
//   - Filename-implied constraints (_GOOS/_GOARCH/_test suffixes): the sink
//     cannot be renamed to carry a suffix, so these must already match on both
//     filenames — for new and existing sinks alike. A `foo_linux.go` →
//     `bar.go` move is rejected even with no //go:build line in sight.
//   - Explicit //go:build lines: a new sink inherits the source's lines
//     (renderSink carries them in), so there is nothing to reject; an existing
//     sink must already carry the identical lines.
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
		// A new sink inherits the source's explicit //go:build lines
		// (renderSink prepends them), so there is nothing to reject here.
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
