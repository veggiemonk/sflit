package mover

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// errWriter fails every Write, standing in for a broken stdout pipe.
type errWriter struct{}

var errWrite = errors.New("write failed")

func (errWriter) Write([]byte) (int, error) { return 0, errWrite }

func TestRunCLI_JSONEncodeFailureSurfaces(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\nfunc FilterA() int { return 1 }\n\nfunc Other() int { return 2 }\n"
	if err := os.WriteFile(filepath.Join(dir, "big.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	t.Run("success path", func(t *testing.T) {
		var stderr bytes.Buffer
		code := RunCLI(
			[]string{"move", "-source", "big.go", "-sink", "filter.go", "-regex", "^Filter", "-json"},
			nil,
			errWriter{},
			&stderr,
		)
		// The move commits but the stdout report fails: must still exit non-zero.
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "writing JSON output") {
			t.Errorf("stderr missing encode-failure note, got:\n%s", stderr.String())
		}
	})

	t.Run("failure path falls back to stderr", func(t *testing.T) {
		var stderr bytes.Buffer
		code := RunCLI(
			[]string{"move", "-source", "big.go", "-sink", "filter.go", "-regex", "^NoMatch", "-json"},
			nil,
			errWriter{},
			&stderr,
		)
		// The JSON object can't be written, so the original error AND the
		// encode failure both land on stderr.
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		got := stderr.String()
		if !strings.Contains(got, "no declarations matched") {
			t.Errorf("stderr missing original error, got:\n%s", got)
		}
		if !strings.Contains(got, "writing JSON error output") {
			t.Errorf("stderr missing encode-failure note, got:\n%s", got)
		}
	})
}
