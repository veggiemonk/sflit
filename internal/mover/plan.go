// plan.go — owns the batch plan: the JSON transport (decode + shape
// validation) and the keys selector that consumes analyze's declKeys (ADR-0002,
// ADR-0003). Executor and disjointness/stranded validation live in planrun.go.

package mover

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Plan is a batch split: one source, one plan-level move flag, and an ordered
// list of {sink, selector} entries. JSON contract (schema command, "plan" key);
// decoding is strict so a typo'd field fails loudly at exit 2.
type Plan struct {
	Source string      `json:"source"`
	Splits []PlanSplit `json:"splits"`
	Move   bool        `json:"move"`
}

// PlanSplit is one entry: a sink plus exactly one selector form (Keys is
// mutually exclusive with Regex/Receiver). Header, when non-empty, is injected
// as a one-line file comment before the package clause of a NEW sink; ignored
// for an existing sink.
type PlanSplit struct {
	Sink     string   `json:"sink"`
	Regex    string   `json:"regex"`
	Receiver string   `json:"receiver"`
	Header   string   `json:"header"`
	Keys     []string `json:"keys"`
}

// decodePlan reads a JSON plan with strict decoding: unknown fields and
// trailing data are usage errors (exit 2).
func decodePlan(r io.Reader) (Plan, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var p Plan
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return Plan{}, usageError(errors.New("plan: empty input"))
		}
		return Plan{}, usageError(fmt.Errorf("plan: invalid JSON: %w", err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Plan{}, usageError(errors.New("plan: unexpected trailing data after the plan object"))
	}
	return p, nil
}

// validate checks the plan's shape before any file is touched. Every problem
// here is a plan-shape (usage) error, exit 2.
func (p Plan) validate() error {
	if p.Source == "" {
		return usageError(errors.New("plan: missing source"))
	}
	if len(p.Splits) == 0 {
		return usageError(errors.New("plan: splits is empty; a plan needs at least one entry"))
	}
	for i, s := range p.Splits {
		if s.Sink == "" {
			return usageError(fmt.Errorf("plan entry %d: missing sink", i+1))
		}
		hasKeys := len(s.Keys) > 0
		hasPattern := s.Regex != "" || s.Receiver != ""
		switch {
		case hasKeys && hasPattern:
			return usageError(fmt.Errorf(
				"plan entry %d (sink %s): keys is mutually exclusive with regex/receiver; use one selector form",
				i+1,
				s.Sink,
			))
		case !hasKeys && !hasPattern:
			return usageError(fmt.Errorf(
				"plan entry %d (sink %s): needs one selector — regex, receiver, or keys",
				i+1, s.Sink,
			))
		}
		if s.Regex != "" {
			if _, err := regexp.Compile(s.Regex); err != nil {
				return usageError(
					fmt.Errorf("plan entry %d (sink %s): invalid regex: %w", i+1, s.Sink, err),
				)
			}
		}
		if hasKeys {
			if _, err := parseKeys(s.Keys); err != nil {
				return usageError(fmt.Errorf("plan entry %d (sink %s): %w", i+1, s.Sink, err))
			}
		}
		// A newline in Header would push bytes out of the `// ` comment and
		// produce an opaque late parse error in imports.Process; reject it here.
		if strings.ContainsAny(s.Header, "\n\r") {
			return usageError(fmt.Errorf(
				"plan entry %d (sink %s): header must be a single line (no newline)",
				i+1, s.Sink,
			))
		}
	}
	return nil
}

// keyKind classifies a declKey by namespace. The zero value is keyFunc, so a
// zero parsedKey reads as a valid func.
type keyKind int

const (
	keyFunc keyKind = iota
	keyMethod
	keyType
	keyVar
	keyConst
)

type parsedKey struct {
	raw  string
	recv string
	name string
	kind keyKind
}

// canonical rebuilds the declKeys-vocabulary string for this key, matching
// declKeys exactly so selectByKeys can verify every requested key resolved.
func (k parsedKey) canonical() string {
	switch k.kind {
	case keyMethod:
		return k.recv + "." + k.name
	case keyType:
		return "type " + k.name
	case keyVar:
		return "var " + k.name
	case keyConst:
		return "const " + k.name
	default:
		return k.name
	}
}

// stripTypeParams drops a trailing type-parameter list ("Box[T]" → "Box") to
// match the base form declKeys emits for generics. The cut is at the first '[',
// which a Go identifier never has before its type-parameter list.
func stripTypeParams(ident string) string {
	if before, _, ok := strings.Cut(ident, "["); ok {
		return strings.TrimSpace(before)
	}
	return ident
}

// parseKeys parses each declKey into a parsedKey, rejecting empty or
// prefix-only keys. Accepted forms mirror declKeys.
func parseKeys(keys []string) ([]parsedKey, error) {
	out := make([]parsedKey, 0, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" {
			return nil, errors.New("empty key in keys list")
		}
		var pk parsedKey
		pk.raw = raw
		switch {
		case strings.HasPrefix(k, "type "):
			pk.kind, pk.name = keyType, stripTypeParams(strings.TrimSpace(k[len("type "):]))
		case strings.HasPrefix(k, "var "):
			pk.kind, pk.name = keyVar, strings.TrimSpace(k[len("var "):])
		case strings.HasPrefix(k, "const "):
			pk.kind, pk.name = keyConst, strings.TrimSpace(k[len("const "):])
		case k == "type" || k == "var" || k == "const" || k == "func":
			return nil, fmt.Errorf("malformed key %q", raw)
		default:
			if recv, method, ok := strings.Cut(k, "."); ok {
				// Only the receiver carries type params (Box[T].Get).
				pk.kind, pk.recv, pk.name = keyMethod, stripTypeParams(
					strings.TrimSpace(recv),
				), strings.TrimSpace(
					method,
				)
			} else {
				pk.kind, pk.name = keyFunc, stripTypeParams(k)
			}
		}
		if pk.name == "" || (pk.kind == keyMethod && pk.recv == "") {
			return nil, fmt.Errorf("malformed key %q", raw)
		}
		out = append(out, pk)
	}
	return out, nil
}

// selectByKeys resolves an explicit declKeys list against the source, with the
// same narrowing and move-blocking guards as the regex path. A key resolving to
// no declaration is a sharp "unknown key", not the regex path's "no
// declarations matched". Round-trip selector for ADR-0003's analyze map.
func selectByKeys(file *ast.File, keys []string) ([]match, error) {
	parsed, err := parseKeys(keys)
	if err != nil {
		return nil, err
	}
	funcNames := map[string]bool{}
	methodKeys := map[string]bool{}
	typeNames := map[string]bool{}
	varNames := map[string]bool{}
	constNames := map[string]bool{}
	for _, k := range parsed {
		switch k.kind {
		case keyFunc:
			funcNames[k.name] = true
		case keyMethod:
			methodKeys[k.recv+"."+k.name] = true
		case keyType:
			typeNames[k.name] = true
		case keyVar:
			varNames[k.name] = true
		case keyConst:
			constNames[k.name] = true
		}
	}
	typeRe := exactNamesRegex(typeNames)
	varRe := exactNamesRegex(varNames)
	constRe := exactNamesRegex(constNames)

	var out []match
	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil || len(x.Recv.List) == 0 {
				if funcNames[x.Name.Name] {
					if err := rejectInitSplit(x); err != nil {
						return nil, err
					}
					out = append(out, match{Decl: x})
				}
			} else if recv := receiverBaseName(x.Recv.List[0].Type); recv != "" &&
				methodKeys[recv+"."+x.Name.Name] {
				out = append(out, match{Decl: x})
			}
		case *ast.GenDecl:
			switch x.Tok {
			case token.TYPE:
				if typeRe != nil {
					out = append(out, selectTypeSpecs(x, Config{}, typeRe)...)
				}
			case token.VAR:
				if varRe != nil {
					ms, err := selectValueSpecs(x, varRe)
					if err != nil {
						return nil, err
					}
					out = append(out, ms...)
				}
			case token.CONST:
				if constRe != nil {
					ms, err := selectValueSpecs(x, constRe)
					if err != nil {
						return nil, err
					}
					out = append(out, ms...)
				}
			}
		}
	}

	matched := map[string]bool{}
	for _, m := range out {
		for _, k := range declKeys(m.Decl) {
			matched[k] = true
		}
	}
	var unknown []string
	for _, k := range parsed {
		if !matched[k.canonical()] {
			unknown = append(unknown, fmt.Sprintf("%q", k.raw))
		}
	}
	if len(unknown) > 0 {
		if len(unknown) == 1 {
			return nil, fmt.Errorf("unknown key %s: no matching declaration in source", unknown[0])
		}
		return nil, fmt.Errorf(
			"unknown keys: %s — no matching declaration in source",
			strings.Join(unknown, ", "),
		)
	}
	return out, nil
}

// exactNamesRegex builds an anchored alternation matching exactly the given
// names (sorted for determinism), or nil when the set is empty.
func exactNamesRegex(names map[string]bool) *regexp.Regexp {
	if len(names) == 0 {
		return nil
	}
	parts := make([]string, 0, len(names))
	for n := range names {
		parts = append(parts, regexp.QuoteMeta(n))
	}
	slices.Sort(parts)
	return regexp.MustCompile("^(" + strings.Join(parts, "|") + ")$")
}

// selectForSplit runs one plan entry's selector against the source: the keys
// matcher for a keys entry, else the single-shot selectDecls.
func selectForSplit(file *ast.File, ps PlanSplit) ([]match, error) {
	if len(ps.Keys) > 0 {
		return selectByKeys(file, ps.Keys)
	}
	return selectDecls(file, Config{Regex: ps.Regex, Receiver: ps.Receiver})
}

func splitSelectionSummary(ps PlanSplit) string {
	if len(ps.Keys) > 0 {
		return "keys " + strings.Join(ps.Keys, ",")
	}
	return selectionSummary(Config{Regex: ps.Regex, Receiver: ps.Receiver})
}
