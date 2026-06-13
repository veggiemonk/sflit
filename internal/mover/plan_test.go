package mover

import (
	"errors"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

func TestDecodePlan_Strict(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		usage   bool
	}{
		{"valid", `{"source":"a.go","move":true,"splits":[{"sink":"b.go","regex":"^X"}]}`, false, false},
		{"unknown field", `{"source":"a.go","recevier":"X","splits":[]}`, true, true},
		{"unknown nested field", `{"source":"a.go","splits":[{"sink":"b.go","rgex":"^X"}]}`, true, true},
		{"trailing data", `{"source":"a.go","splits":[]}{"x":1}`, true, true},
		{"empty input", ``, true, true},
		{"bad json", `{"source":`, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodePlan(strings.NewReader(tc.input))
			if tc.wantErr != (err != nil) {
				t.Fatalf("decodePlan(%q) err=%v, wantErr=%v", tc.input, err, tc.wantErr)
			}
			if tc.usage {
				var ue UsageError
				if !errors.As(err, &ue) {
					t.Fatalf("want UsageError, got %T: %v", err, err)
				}
			}
		})
	}
}

func TestPlanValidate(t *testing.T) {
	tests := []struct {
		name    string
		wantErr string
		plan    Plan
	}{
		{name: "ok regex", plan: Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "^X"}}}},
		{
			name: "ok keys",
			plan: Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo", "T.Bar"}}}},
		},
		{name: "ok receiver", plan: Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Receiver: "T"}}}},
		{
			name:    "no source",
			plan:    Plan{Splits: []PlanSplit{{Sink: "b.go", Regex: "^X"}}},
			wantErr: "missing source",
		},
		{name: "empty splits", plan: Plan{Source: "a.go"}, wantErr: "splits is empty"},
		{
			name:    "no sink",
			plan:    Plan{Source: "a.go", Splits: []PlanSplit{{Regex: "^X"}}},
			wantErr: "missing sink",
		},
		{
			name: "keys and regex",
			plan: Plan{
				Source: "a.go",
				Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo"}, Regex: "^X"}},
			},
			wantErr: "mutually exclusive",
		},
		{
			name: "keys and receiver",
			plan: Plan{
				Source: "a.go",
				Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo"}, Receiver: "T"}},
			},
			wantErr: "mutually exclusive",
		},
		{
			name:    "no selector",
			plan:    Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go"}}},
			wantErr: "needs one selector",
		},
		{
			name:    "bad regex",
			plan:    Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "("}}},
			wantErr: "invalid regex",
		},
		{
			name:    "empty key",
			plan:    Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{""}}}},
			wantErr: "empty key",
		},
		{
			name:    "malformed key",
			plan:    Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"type "}}}},
			wantErr: "malformed key",
		},
		{
			name: "ok header",
			plan: Plan{
				Source: "a.go",
				Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "b.go — the X half"}},
			},
		},
		{
			name: "newline header",
			plan: Plan{
				Source: "a.go",
				Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "line one\nline two"}},
			},
			wantErr: "header must be a single line",
		},
		{
			name: "carriage-return header",
			plan: Plan{
				Source: "a.go",
				Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "line one\rline two"}},
			},
			wantErr: "header must be a single line",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.plan.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validate() = %v, want substring %q", err, tc.wantErr)
			}
			var ue UsageError
			if !errors.As(err, &ue) {
				t.Fatalf("want UsageError, got %T", err)
			}
		})
	}
}

const keysSrc = `package p

import "fmt"

func Foo() { fmt.Println("foo") }

func (t T) Bar() {}

func (t T) Baz() {}

type T struct{}

type U int

var (
	A = 1
	B = 2
)

const (
	X = "x"
	Y = "y"
)
`

func matchedKeysOf(matches []match) []string {
	ks := make([]string, 0, len(matches))
	for _, m := range matches {
		ks = append(ks, declKeys(m.Decl)...)
	}
	slices.Sort(ks)
	return ks
}

func TestSelectByKeys(t *testing.T) {
	tests := []struct {
		name    string
		wantErr string
		keys    []string
		want    []string
	}{
		{name: "func", keys: []string{"Foo"}, want: []string{"Foo"}},
		{name: "method", keys: []string{"T.Bar"}, want: []string{"T.Bar"}},
		{name: "type narrowed", keys: []string{"type U"}, want: []string{"type U"}},
		{name: "var narrowed", keys: []string{"var A"}, want: []string{"var A"}},
		{name: "const narrowed", keys: []string{"const X"}, want: []string{"const X"}},
		{
			name: "mixed",
			keys: []string{"Foo", "T.Bar", "type T", "var B"},
			want: []string{"Foo", "T.Bar", "type T", "var B"},
		},
		{name: "unknown func", keys: []string{"Nope"}, wantErr: `unknown key "Nope"`},
		{name: "unknown method", keys: []string{"T.Nope"}, wantErr: `unknown key "T.Nope"`},
		{name: "wrong kind", keys: []string{"var Foo"}, wantErr: `unknown key "var Foo"`},
		{name: "multiple unknown", keys: []string{"Nope", "Zip"}, wantErr: "unknown keys"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "src.go", keysSrc, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			matches, err := selectByKeys(f, tc.keys)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("selectByKeys = %v, want err %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectByKeys: %v", err)
			}
			got := matchedKeysOf(matches)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("matched = %v, want %v", got, tc.want)
			}
		})
	}
}

// genericKeysSrc exercises the type-parameter forms: a generic type, a method
// on a generic receiver, a multi-parameter generic type/method, and a generic
// function. declKeys emits the BASE form for all of these (no brackets), so a
// hand-written key that carries the brackets must canonicalize to the same base.
const genericKeysSrc = `package p

type Box[T any] struct{ v T }

func (b Box[T]) Get() T { return b.v }

type Pair[K comparable, V any] struct {
	k K
	v V
}

func (p Pair[K, V]) Key() K { return p.k }

func Make[T any]() T { var z T; return z }
`

// TestSelectByKeys_Generics pins that keys spelled WITH type-parameter brackets
// canonicalize to the declKeys base form, so a generic decl that plainly exists
// is selected rather than falsely reported "unknown key".
func TestSelectByKeys_Generics(t *testing.T) {
	tests := []struct {
		name    string
		wantErr string
		keys    []string
		want    []string
	}{
		// Bracketed forms (the bug): must select the same as the base form.
		{name: "generic method brackets", keys: []string{"Box[T].Get"}, want: []string{"Box.Get"}},
		{name: "generic type brackets", keys: []string{"type Box[T]"}, want: []string{"type Box"}},
		{name: "multi-param method brackets", keys: []string{"Pair[K,V].Key"}, want: []string{"Pair.Key"}},
		{name: "multi-param type brackets", keys: []string{"type Pair[K, V]"}, want: []string{"type Pair"}},
		{name: "generic func brackets", keys: []string{"Make[T]"}, want: []string{"Make"}},
		// Base forms (analyze round-trip) still resolve.
		{name: "generic method base", keys: []string{"Box.Get"}, want: []string{"Box.Get"}},
		{name: "generic type base", keys: []string{"type Box"}, want: []string{"type Box"}},
		{name: "generic func base", keys: []string{"Make"}, want: []string{"Make"}},
		// A genuinely absent decl is still a sharp unknown-key error.
		{name: "unknown generic method", keys: []string{"Box[T].Nope"}, wantErr: `unknown key "Box[T].Nope"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "src.go", genericKeysSrc, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			matches, err := selectByKeys(f, tc.keys)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("selectByKeys = %v, want err %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectByKeys: %v", err)
			}
			got := matchedKeysOf(matches)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("matched = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSelectByKeys_IotaGuard pins that the keys path reuses the same
// move-blocking guard as regex: narrowing an iota const block is rejected.
func TestSelectByKeys_IotaGuard(t *testing.T) {
	src := `package p

const (
	A = iota
	B
	C
)
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "src.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := selectByKeys(f, []string{"const A"}); err == nil ||
		!strings.Contains(err.Error(), "iota") {
		t.Fatalf("want iota-narrowing rejection, got %v", err)
	}
}
