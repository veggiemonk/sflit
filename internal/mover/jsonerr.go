// jsonerr.go — the structured error object emitted on a -json run failure.
//
// With -json, a successful run prints its [Result]/[PlanResult] to stdout; a
// failing run would otherwise print only a plain-text line to stderr, leaving
// a JSON consumer with no structured failure. encodeJSONError closes that gap:
// it writes {error, kind, attempts} to stdout so the same consumer that parses
// the success payload can branch on the failure. The exit code is unchanged —
// errorKind's taxonomy is orthogonal observability, not a new code (usage
// errors still exit 2, every other operation failure exits 1).
package mover

import (
	"encoding/json"
	"errors"
	"io"
)

// jsonError is the structured failure emitted on a failed -json run. The field
// names and the kind taxonomy are the published contract (documented in
// help.go / schema.go and golden-pinned). Attempts mirrors
// [Result.Attempts]/[PlanResult.Attempts] — how many pipeline attempts ran
// before giving up — so a "conflict" failure reports the retry count it
// exhausted (0 when the run never started, e.g. a usage error).
type jsonError struct {
	Error    string `json:"error"`
	Kind     string `json:"kind"`
	Attempts int    `json:"attempts"`
}

// errorKind classifies a run failure into the stable JSON taxonomy:
//
//   - "usage"    invalid invocation or plan shape (exit 2)
//   - "no_match" the selection matched no declarations (exit 1)
//   - "conflict" a concurrent write changed a participating file and -retries
//     were exhausted (exit 1)
//   - "failed"   any other operation failure — name collision, blocked split,
//     package/build-constraint mismatch, generated/cgo/dot-import file,
//     parse/render error, or I/O failure (exit 1)
//
// The checks run most-specific first: a wrapped UsageError outranks the
// sentinels, errNoMatch and errConflict outrank the "failed" fallback.
func errorKind(err error) string {
	var usageErr UsageError
	switch {
	case errors.As(err, &usageErr):
		return "usage"
	case errors.Is(err, errNoMatch):
		return "no_match"
	case errors.Is(err, errConflict):
		return "conflict"
	default:
		return "failed"
	}
}

// encodeJSONIndent writes v to w as the 2-space-indented JSON the -json
// contract uses — the success [Result]/[PlanResult] payloads and the jsonError
// object share one shape. The encode error is returned, never swallowed, so a
// broken stdout pipe surfaces instead of passing as success.
func encodeJSONIndent(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// encodeJSONError writes the JSON error object for a failed -json run to w with
// the same indentation as the success payload. The returned error lets the
// caller fall back to stderr when stdout is unwritable.
func encodeJSONError(w io.Writer, err error, attempts int) error {
	return encodeJSONIndent(w, jsonError{
		Error:    err.Error(),
		Kind:     errorKind(err),
		Attempts: attempts,
	})
}
