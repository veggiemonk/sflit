package mover

import (
	"bytes"
	"flag"
	"strconv"
	"strings"
	"testing"
)

// splitUsage is the README source for move/copy flags, so a flag missing from
// it ships to docs.
func TestSplitUsage_FlagsAppearInOutput(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	bindSplitFlags(fs, &cfg)

	var buf bytes.Buffer
	splitUsage(&buf, "move")
	help := buf.String()

	fs.VisitAll(func(f *flag.Flag) {
		if !strings.Contains(help, "-"+f.Name) {
			t.Errorf("flag -%s is not mentioned in splitUsage", f.Name)
		}
	})
}

func TestSplitUsage_DefaultsMatchFlagSet(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	bindSplitFlags(fs, &cfg)

	var buf bytes.Buffer
	splitUsage(&buf, "move")
	help := buf.String()

	fs.VisitAll(func(f *flag.Flag) {
		if f.DefValue == "" || f.DefValue == "false" {
			return
		}
		if !strings.Contains(help, f.DefValue) {
			t.Errorf("flag -%s has default %q not mentioned in splitUsage", f.Name, f.DefValue)
		}
	})
}

func TestSplitUsage_RetriesDefaultEqualsConstant(t *testing.T) {
	var buf bytes.Buffer
	splitUsage(&buf, "move")
	help := buf.String()
	defaultStr := strconv.Itoa(defaultRetries)
	count := strings.Count(help, defaultStr)
	if count == 0 {
		t.Fatalf("splitUsage does not mention defaultRetries value %q", defaultStr)
	}
	// "16" should appear twice: the default itself and the ~16-mover guidance.
	if count < 2 {
		t.Errorf("splitUsage mentions defaultRetries %q only %d time(s), want >= 2", defaultStr, count)
	}
}

// printHelp lists every subcommand the dispatcher routes, so a verb missing
// from it leaves users with no pointer to it.
func TestTopLevelHelp_ListsAllCommands(t *testing.T) {
	var buf bytes.Buffer
	printHelp(&buf)
	help := buf.String()
	for _, verb := range []string{"move", "copy", "analyze", "plan", "schema", "version"} {
		if !strings.Contains(help, verb) {
			t.Errorf("top-level help missing command %q", verb)
		}
	}
}
