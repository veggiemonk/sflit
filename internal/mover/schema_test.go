package mover

import (
	"encoding/json"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func schemaMap(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(toolSchemaJSON(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func splitFlagNames(t *testing.T) map[string]string {
	t.Helper()
	var cfg Config
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	bindSplitFlags(fs, &cfg)
	defs := map[string]string{}
	fs.VisitAll(func(f *flag.Flag) { defs[f.Name] = f.DefValue })
	return defs
}

func commandParams(t *testing.T, m map[string]any, verb string) map[string]any {
	t.Helper()
	cmds, ok := m["commands"].(map[string]any)
	if !ok {
		t.Fatal("commands missing")
	}
	cmd, ok := cmds[verb].(map[string]any)
	if !ok {
		t.Fatalf("command %q missing", verb)
	}
	params, ok := cmd["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("command %q has no parameters", verb)
	}
	return params
}

// Both directions: a split flag added without documenting it in the schema (how
// -debug went missing once) fails, and so does a documented parameter with no
// flag. Checked for both move and copy since they share bindSplitFlags.
func TestToolSchema_SplitPropertiesMatchFlagSet(t *testing.T) {
	defs := splitFlagNames(t)
	m := schemaMap(t)
	for _, verb := range []string{"move", "copy"} {
		props, ok := commandParams(t, m, verb)["properties"].(map[string]any)
		if !ok {
			t.Fatalf("command %q parameters.properties missing", verb)
		}
		for name := range defs {
			if _, ok := props[name]; !ok {
				t.Errorf("flag -%s is not documented in the %s schema", name, verb)
			}
		}
		for name := range props {
			if _, ok := defs[name]; !ok {
				t.Errorf("%s schema documents parameter %q but no such flag exists", verb, name)
			}
		}
	}
}

func TestToolSchema_SplitDefaultsMatchFlagSet(t *testing.T) {
	defs := splitFlagNames(t)
	m := schemaMap(t)
	for _, verb := range []string{"move", "copy"} {
		props := commandParams(t, m, verb)["properties"].(map[string]any)
		for name, p := range props {
			prop, ok := p.(map[string]any)
			if !ok {
				t.Fatalf("%s property %q is not an object", verb, name)
			}
			dflt, declared := prop["default"]
			if !declared {
				continue
			}
			if got := fmt.Sprint(dflt); got != defs[name] {
				t.Errorf(
					"%s schema default for %q = %v, flag default = %q",
					verb,
					name,
					dflt,
					defs[name],
				)
			}
		}
		retries := props["retries"].(map[string]any)
		if got := fmt.Sprint(retries["default"]); got != strconv.Itoa(defaultRetries) {
			t.Errorf(
				"%s schema retries.default = %v, defaultRetries = %d",
				verb,
				retries["default"],
				defaultRetries,
			)
		}
	}
}

func TestToolSchema_ExitCodesMatchRunCLI(t *testing.T) {
	codes, ok := schemaMap(t)["exit_codes"].(map[string]any)
	if !ok {
		t.Fatal("exit_codes missing")
	}
	want := []string{"0", "1", "2"}
	if len(codes) != len(want) {
		t.Errorf("exit_codes documents %d codes, want %d", len(codes), len(want))
	}
	for _, c := range want {
		if _, ok := codes[c]; !ok {
			t.Errorf("exit code %s undocumented", c)
		}
	}
}

func TestToolSchema_ValidJSON(t *testing.T) {
	data := toolSchemaJSON()
	if !json.Valid(data) {
		t.Fatalf("toolSchemaJSON returned invalid JSON:\n%s", data)
	}
	m := schemaMap(t)
	if m["name"] != "sflit" {
		t.Errorf("name = %v, want sflit", m["name"])
	}
	for _, key := range []string{"commands", "blocked_splits", "exit_codes", "json_errors"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing %s key", key)
		}
	}
	cmds, ok := m["commands"].(map[string]any)
	if !ok {
		t.Fatal("commands is not an object")
	}
	for _, verb := range []string{"move", "copy", "analyze", "plan", "schema", "version"} {
		if _, ok := cmds[verb]; !ok {
			t.Errorf("commands missing %q", verb)
		}
	}
}

func TestToolSchema_DescribesAllSupportedTopLevelDecls(t *testing.T) {
	desc, ok := schemaMap(t)["description"].(string)
	if !ok {
		t.Fatal("description missing or not string")
	}
	for _, want := range []string{"functions", "methods", "types", "vars", "consts"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description %q missing %q", desc, want)
		}
	}
}

func TestToolSchema_UsesStandardAnyOfForSelectionRequirement(t *testing.T) {
	m := schemaMap(t)
	for _, verb := range []string{"move", "copy"} {
		params := commandParams(t, m, verb)
		if _, ok := params["oneOf_required"]; ok {
			t.Fatalf("%s parameters contains non-standard oneOf_required", verb)
		}
		anyOf, ok := params["anyOf"].([]any)
		if !ok || len(anyOf) != 2 {
			t.Fatalf("%s parameters anyOf = %#v, want two alternatives", verb, params["anyOf"])
		}
	}
}
