package mover

import (
	"flag"
	"io"
	"strconv"
	"strings"
	"testing"
)

// helpText is the README source, so a flag missing from it ships to docs.
func TestHelpText_FlagsAppearInOutput(t *testing.T) {
	var cfg Config
	var jsonOutput, debug bool
	fs := cliFlagSet(io.Discard, &cfg, &jsonOutput, &debug, new(string), new(bool))

	flags := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) { flags[f.Name] = true })

	for name := range flags {
		if !strings.Contains(helpText, "-"+name) {
			t.Errorf("flag -%s is not mentioned in helpText", name)
		}
	}
}

func TestHelpText_DefaultsMatchFlagSet(t *testing.T) {
	var cfg Config
	var jsonOutput, debug bool
	fs := cliFlagSet(io.Discard, &cfg, &jsonOutput, &debug, new(string), new(bool))

	fs.VisitAll(func(f *flag.Flag) {
		if f.DefValue == "" || f.DefValue == "false" {
			return
		}

		if !strings.Contains(helpText, f.DefValue) {
			t.Errorf("flag -%s has default %q not mentioned in helpText", f.Name, f.DefValue)
		}
	})
}

func TestHelpText_RetriesDefaultEqualsConstant(t *testing.T) {
	defaultStr := strconv.Itoa(defaultRetries)
	count := strings.Count(helpText, defaultStr)
	if count == 0 {
		t.Fatalf("helpText does not mention defaultRetries value %q", defaultStr)
	}
	// "16" should appear twice: the default itself and the ~16-mover guidance.
	if count < 2 {
		t.Errorf("helpText mentions defaultRetries %q only %d time(s), want >= 2", defaultStr, count)
	}
}
