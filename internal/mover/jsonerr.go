// jsonerr.go — the structured error object emitted on a -json run failure:
// {error, kind, attempts} to stdout so a JSON consumer can branch on failure
// the same way it parses the success payload. The exit code is unchanged —
// kind is orthogonal observability (usage errors exit 2, every other operation
// failure exits 1).

package mover

import (
	"encoding/json"
	"errors"
	"io"
)

// jsonError is the published contract (golden-pinned): field names and kind
// taxonomy are stable. Attempts is how many pipeline attempts ran before giving
// up (0 when the run never started, e.g. a usage error).
type jsonError struct {
	Error    string `json:"error"`
	Kind     string `json:"kind"`
	Attempts int    `json:"attempts"`
}

// errorKind classifies a run failure into the stable JSON taxonomy:
//
//   - "usage"    invalid invocation or plan shape (exit 2)
//   - "no_match" the selection matched no declarations (exit 1)
//   - "conflict" a concurrent write changed a participating file, retries
//     exhausted (exit 1)
//   - "failed"   any other operation failure (exit 1)
//
// Checked most-specific first: UsageError outranks the sentinels, errNoMatch
// and errConflict outrank the "failed" fallback.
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
// contract uses. The encode error is returned so a broken stdout pipe surfaces
// instead of passing as success.
func encodeJSONIndent(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// encodeJSONError writes the JSON error object for a failed -json run to w. The
// returned error lets the caller fall back to stderr when stdout is unwritable.
func encodeJSONError(w io.Writer, err error, attempts int) error {
	return encodeJSONIndent(w, jsonError{
		Error:    err.Error(),
		Kind:     errorKind(err),
		Attempts: attempts,
	})
}
