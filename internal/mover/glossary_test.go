package mover

import (
	"os"
	"strings"
	"testing"
)

func TestGlossary_NoForbiddenPhrasing(t *testing.T) {
	forbidden := []string{
		"cannot split",
		"partially split",
		"partial split",
		"Partial split",
	}
	for _, file := range []string{"select.go", "validate.go", "help.go", "schema.go", "mover.go"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, phrase := range forbidden {
			if strings.Contains(string(data), phrase) {
				t.Errorf(
					"%s uses forbidden glossary phrasing %q: operations are move/copy, partial group selection is narrowing",
					file,
					phrase,
				)
			}
		}
	}
}
