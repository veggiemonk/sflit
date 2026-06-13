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
		plan    Plan
		wantErr string // substring; "" = valid
	}{
		{"ok regex", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "^X"}}}, ""},
		{"ok keys", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo", "T.Bar"}}}}, ""},
		{"ok receiver", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Receiver: "T"}}}, ""},
		{"no source", Plan{Splits: []PlanSplit{{Sink: "b.go", Regex: "^X"}}}, "missing source"},
		{"empty splits", Plan{Source: "a.go"}, "splits is empty"},
		{"no sink", Plan{Source: "a.go", Splits: []PlanSplit{{Regex: "^X"}}}, "missing sink"},
		{"keys and regex", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo"}, Regex: "^X"}}}, "mutually exclusive"},
		{"keys and receiver", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"Foo"}, Receiver: "T"}}}, "mutually exclusive"},
		{"no selector", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go"}}}, "needs one selector"},
		{"bad regex", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "("}}}, "invalid regex"},
		{"empty key", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{""}}}}, "empty key"},
		{"malformed key", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Keys: []string{"type "}}}}, "malformed key"},
		{"ok header", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "b.go — the X half"}}}, ""},
		{"newline header", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "line one\nline two"}}}, "header must be a single line"},
		{"carriage-return header", Plan{Source: "a.go", Splits: []PlanSplit{{Sink: "b.go", Regex: "^X", Header: "line one\rline two"}}}, "header must be a single line"},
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
	var ks []string
	for _, m := range matches {
		ks = append(ks, declKeys(m.Decl)...)
	}
	slices.Sort(ks)
	return ks
}

func TestSelectByKeys(t *testing.T) {
	tests := []struct {
		name    string
		keys    []string
		want    []string
		wantErr string
	}{
		{"func", []string{"Foo"}, []string{"Foo"}, ""},
		{"method", []string{"T.Bar"}, []string{"T.Bar"}, ""},
		{"type narrowed", []string{"type U"}, []string{"type U"}, ""},
		{"var narrowed", []string{"var A"}, []string{"var A"}, ""},
		{"const narrowed", []string{"const X"}, []string{"const X"}, ""},
		{"mixed", []string{"Foo", "T.Bar", "type T", "var B"}, []string{"Foo", "T.Bar", "type T", "var B"}, ""},
		{"unknown func", []string{"Nope"}, nil, `unknown key "Nope"`},
		{"unknown method", []string{"T.Nope"}, nil, `unknown key "T.Nope"`},
		{"wrong kind", []string{"var Foo"}, nil, `unknown key "var Foo"`},
		{"multiple unknown", []string{"Nope", "Zip"}, nil, "unknown keys"},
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
		keys    []string
		want    []string
		wantErr string
	}{
		// Bracketed forms (the bug): must select the same as the base form.
		{"generic method brackets", []string{"Box[T].Get"}, []string{"Box.Get"}, ""},
		{"generic type brackets", []string{"type Box[T]"}, []string{"type Box"}, ""},
		{"multi-param method brackets", []string{"Pair[K,V].Key"}, []string{"Pair.Key"}, ""},
		{"multi-param type brackets", []string{"type Pair[K, V]"}, []string{"type Pair"}, ""},
		{"generic func brackets", []string{"Make[T]"}, []string{"Make"}, ""},
		// Base forms (analyze round-trip) still resolve.
		{"generic method base", []string{"Box.Get"}, []string{"Box.Get"}, ""},
		{"generic type base", []string{"type Box"}, []string{"type Box"}, ""},
		{"generic func base", []string{"Make"}, []string{"Make"}, ""},
		// A genuinely absent decl is still a sharp unknown-key error.
		{"unknown generic method", []string{"Box[T].Nope"}, nil, `unknown key "Box[T].Nope"`},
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
