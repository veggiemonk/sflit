package mover

import (
	"go/ast"
	"go/build/constraint"
	"iter"
	"path/filepath"
	"slices"
	"strings"
)

// buildConstraintComments yields each //go:build or "// +build" comment that
// precedes the package clause — the file-level build constraints. It is the one
// walk behind both the validation path (buildConstraintLinesFromAST, text only)
// and analyze's constraint collector (collectConstraints, which also needs each
// comment's line via fset), so the two cannot disagree on which lines count.
func buildConstraintComments(file *ast.File) iter.Seq[*ast.Comment] {
	return func(yield func(*ast.Comment) bool) {
		if file == nil {
			return
		}
		for _, group := range file.Comments {
			if group.Pos() > file.Package {
				break
			}
			for _, comment := range group.List {
				if isBuildConstraintLine(strings.TrimSpace(comment.Text)) {
					if !yield(comment) {
						return
					}
				}
			}
		}
	}
}

func buildConstraintLinesFromAST(file *ast.File) []string {
	var lines []string
	for comment := range buildConstraintComments(file) {
		lines = append(lines, strings.TrimSpace(comment.Text))
	}
	return lines
}

// filenameImpliedConstraints returns the build constraints a Go filename
// implies through its _GOOS / _GOARCH / _test suffixes — the constraints Go's
// build system derives from the name alone, with no //go:build line. The
// returned tokens are sorted so two filenames compare as sets.
//
// It mirrors go/build's goodOSArchFile filename grammar (name_GOOS,
// name_GOARCH, name_GOOS_GOARCH, each optionally _test), matching the trailing
// components against the known OS/arch tables below. validateBuildConstraints
// uses it to reject moving a file-name-constrained declaration into a sink
// whose name implies a different constraint set — a hole the //go:build-line
// check alone misses, since the sink cannot be renamed to carry the suffix.
func filenameImpliedConstraints(path string) []string {
	name := filepath.Base(path)
	name, _, _ = strings.Cut(name, ".") // drop .go (and anything after the first dot)
	parts := strings.Split(name, "_")
	var tags []string
	if n := len(parts); n > 0 && parts[n-1] == "test" {
		tags = append(tags, "test")
		parts = parts[:n-1]
	}
	switch n := len(parts); {
	case n >= 2 && knownOS[parts[n-2]] && knownArch[parts[n-1]]:
		tags = append(tags, parts[n-2], parts[n-1])
	case n >= 1 && (knownOS[parts[n-1]] || knownArch[parts[n-1]]):
		tags = append(tags, parts[n-1])
	}
	slices.Sort(tags)
	return tags
}

// knownOS and knownArch are the GOOS/GOARCH values Go recognizes in filename
// suffixes. Copied from the Go standard library's internal/syslist
// (BSD-licensed, © The Go Authors) because the tables are unexported there. The
// list is append-only by Go's own contract ("Do not remove from this list, as
// it is used for filename matching"), but a verbatim copy can still lag the
// running toolchain when Go adds a new value — TestKnownOSArchNotStale ratchets
// against `go tool dist list` so that gap fails loud instead of silently
// passing a constraint-stripping move.
var knownOS = map[string]bool{
	"aix":       true,
	"android":   true,
	"darwin":    true,
	"dragonfly": true,
	"freebsd":   true,
	"hurd":      true,
	"illumos":   true,
	"ios":       true,
	"js":        true,
	"linux":     true,
	"nacl":      true,
	"netbsd":    true,
	"openbsd":   true,
	"plan9":     true,
	"solaris":   true,
	"wasip1":    true,
	"windows":   true,
	"zos":       true,
}

var knownArch = map[string]bool{
	"386":         true,
	"amd64":       true,
	"amd64p32":    true,
	"arm":         true,
	"armbe":       true,
	"arm64":       true,
	"arm64be":     true,
	"loong64":     true,
	"mips":        true,
	"mipsle":      true,
	"mips64":      true,
	"mips64le":    true,
	"mips64p32":   true,
	"mips64p32le": true,
	"ppc":         true,
	"ppc64":       true,
	"ppc64le":     true,
	"riscv":       true,
	"riscv64":     true,
	"s390":        true,
	"s390x":       true,
	"sparc":       true,
	"sparc64":     true,
	"wasm":        true,
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isBuildConstraintLine(line string) bool {
	return constraint.IsGoBuild(line) || constraint.IsPlusBuild(line)
}

func fileImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path != nil && imp.Path.Value == "\"C\"" {
			return true
		}
	}
	return false
}

// travellingDirectives reports whether any comment group travelling with
// the extracted declarations carries a //go:embed or //go:linkname
// directive. Both are file-sensitive: each requires a file-scoped blank
// import in the file carrying it (`_ "embed"` / `_ "unsafe"`), embed
// patterns resolve relative to the file's directory, and linkname binds a
// symbol of the file's package.
func travellingDirectives(extracted []extraction) (embed, linkname bool) {
	for _, e := range extracted {
		for _, cg := range e.LeadComms {
			for _, c := range cg.List {
				switch {
				case isDirective(c.Text, "embed"):
					embed = true
				case isDirective(c.Text, "linkname"):
					linkname = true
				}
			}
		}
	}
	return embed, linkname
}

// isDirective reports whether text is the //go:<name> compiler directive —
// exact name match, so "//go:embedded" does not read as embed.
func isDirective(text, name string) bool {
	rest, ok := strings.CutPrefix(text, "//go:"+name)
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

func fileHasDotImport(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "." {
			return true
		}
	}
	return false
}
