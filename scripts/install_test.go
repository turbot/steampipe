package scripts

// Test for install.sh arriving incomplete. It is run as
// sh -c "$(curl -fsSL https://steampipe.io/install/steampipe.sh)" or piped into sh, and
// either way a download that stops early hands the shell the first part of the script.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

const installScript = "install.sh"

// parses reports whether sh accepts src as a script. sh -n reads commands and checks
// them without running any.
func parses(ctx context.Context, sh string, src []byte) bool {
	cmd := exec.CommandContext(ctx, sh, "-n")
	cmd.Stdin = bytes.NewReader(src)
	return cmd.Run() == nil
}

// The body of install.sh is one group in braces, and the shell reads a group up to its
// closing brace before it runs any of it. So a copy that ends early must be a syntax
// error, at every line it can end on: a part that parses is a part the shell would run.
func TestInstallScript_CutShortIsASyntaxError(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	src, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if !parses(ctx, sh, src) {
		t.Fatalf("%s -n rejects the complete %s", sh, installScript)
	}

	lines := bytes.SplitAfter(bytes.TrimRight(src, "\n"), []byte("\n"))
	var parsed []int
	// The first line alone is the shebang, a comment to the shell, with nothing to run.
	for n := 2; n < len(lines); n++ {
		if parses(ctx, sh, bytes.Join(lines[:n], nil)) {
			parsed = append(parsed, n)
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("checking %s did not finish in time", installScript)
	}
	if len(parsed) > 0 {
		t.Errorf("%s still parses when it ends after any of %d of its %d lines, so the shell would run that part of a download that stopped there: lines %v",
			installScript, len(parsed), len(lines), parsed)
	}
}
