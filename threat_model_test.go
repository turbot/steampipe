package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// THREAT-MODEL.md names each trust boundary and the control that holds it. Each boundary section lists
// anchors: a file and a line of text that must stay in it. These tests fail when the file is missing, a
// boundary the model must cover is gone, a boundary names no anchor, or an anchor no longer matches the
// code, which is what a change that removes or weakens a control looks like.

const threatModelFile = "THREAT-MODEL.md"

// the assets the model must name, and the boundary sections it must have (matched against section titles)
var (
	requiredAssets = []string{
		"Local database and its passwords",
		"Pipes tokens",
		"Connection credentials in config files",
		"CI release secrets",
	}
	requiredBoundaries = []string{
		"image downloads",
		"Plugin images",
		"socket and network listener",
		"Pipes login",
		"Config file loading",
		"gRPC",
		"CI workflows",
	}
)

var (
	boundaryHeading = regexp.MustCompile(`(?m)^### \d+\. (.+)$`)
	anchorLine      = regexp.MustCompile("(?m)^- `([^`]+)` contains `([^`]+)`$")
)

// checkThreatModel returns every way the model, read as text, fails to describe the code under root.
func checkThreatModel(root, model string) []string {
	var problems []string

	assets := between(model, "## Assets")
	for _, a := range requiredAssets {
		if !strings.Contains(assets, a) {
			problems = append(problems, fmt.Sprintf("asset %q is not named in the Assets section", a))
		}
	}

	boundaries := sections(model, "## Boundaries and their controls")
	for _, want := range requiredBoundaries {
		found := false
		for _, b := range boundaries {
			if strings.Contains(b.title, want) {
				found = true
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("no boundary section for %q", want))
		}
	}

	for _, b := range boundaries {
		anchors := anchorLine.FindAllStringSubmatch(b.body, -1)
		if len(anchors) == 0 {
			problems = append(problems, fmt.Sprintf("boundary %q has no anchor", b.title))
		}
		for _, a := range anchors {
			file, text := a[1], a[2]
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
			if err != nil {
				problems = append(problems, fmt.Sprintf("boundary %q: anchor file %s cannot be read: %v", b.title, file, err))
				continue
			}
			if !strings.Contains(string(data), text) {
				problems = append(problems, fmt.Sprintf("boundary %q: %s no longer contains %q", b.title, file, text))
			}
		}
	}
	return problems
}

type section struct{ title, body string }

// sections returns the "### n. title" sections under the "## " heading that starts with parent.
func sections(model, parent string) []section {
	start := strings.Index(model, parent)
	if start < 0 {
		return nil
	}
	rest := model[start+len(parent):]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}
	locs := boundaryHeading.FindAllStringSubmatchIndex(rest, -1)
	var out []section
	for i, loc := range locs {
		bodyEnd := len(rest)
		if i+1 < len(locs) {
			bodyEnd = locs[i+1][0]
		}
		out = append(out, section{title: rest[loc[2]:loc[3]], body: rest[loc[1]:bodyEnd]})
	}
	return out
}

// between returns the text after the heading that starts with from, up to the next "## " heading.
func between(model, from string) string {
	start := strings.Index(model, from)
	if start < 0 {
		return ""
	}
	rest := model[start+len(from):]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func TestThreatModel_MatchesTheCode(t *testing.T) {
	data, err := os.ReadFile(threatModelFile)
	if err != nil {
		t.Fatalf("the repo must keep %s at its root: %v", threatModelFile, err)
	}
	for _, p := range checkThreatModel(".", string(data)) {
		t.Error(p)
	}
}

// the replay: a control that is removed or weakened must fail the check, and a model that leaves a
// boundary out or names no control for one must fail too.
func TestThreatModel_FailsWhenAControlIsWeakened(t *testing.T) {
	data, err := os.ReadFile(threatModelFile)
	if err != nil {
		t.Fatal(err)
	}
	model := string(data)

	// a copy of the tree holding only the files the model anchors on
	root := t.TempDir()
	for _, a := range anchorLine.FindAllStringSubmatch(model, -1) {
		src, err := os.ReadFile(a[1])
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(root, filepath.FromSlash(a[1]))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, src, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := checkThreatModel(root, model); len(got) != 0 {
		t.Fatalf("the copy of the tree must pass before it is weakened: %v", got)
	}

	t.Run("socket permissions loosened", func(t *testing.T) {
		weakenFile(t, root, "pkg/db/db_local/root_socket.go", "unix_socket_permissions=0700", "unix_socket_permissions=0777")
		expectProblem(t, checkThreatModel(root, model), "root_socket.go no longer contains")
	})
	t.Run("password file loosened", func(t *testing.T) {
		weakenFile(t, root, "pkg/db/db_local/password.go", "0600", "0644")
		expectProblem(t, checkThreatModel(root, model), "password.go no longer contains")
	})
	t.Run("anchored file removed", func(t *testing.T) {
		if err := os.Remove(filepath.Join(root, "pkg", "ociinstaller", "fdw.go")); err != nil {
			t.Fatal(err)
		}
		expectProblem(t, checkThreatModel(root, model), "fdw.go cannot be read")
	})
}

func TestThreatModel_FailsWhenTheModelIsIncomplete(t *testing.T) {
	data, err := os.ReadFile(threatModelFile)
	if err != nil {
		t.Fatal(err)
	}
	model := string(data)

	t.Run("empty model", func(t *testing.T) {
		got := checkThreatModel(".", "")
		expectProblem(t, got, "no boundary section")
		expectProblem(t, got, "is not named in the Assets section")
	})
	t.Run("boundary left out", func(t *testing.T) {
		start := strings.Index(model, "### 6. ")
		end := strings.Index(model, "### 7. ")
		if start < 0 || end < 0 {
			t.Fatal("the model changed shape: update this test")
		}
		expectProblem(t, checkThreatModel(".", model[:start]+model[end:]), `no boundary section for "gRPC"`)
	})
	t.Run("boundary with no anchor", func(t *testing.T) {
		start := strings.Index(model, "### 4. ")
		end := strings.Index(model, "### 5. ")
		if start < 0 || end < 0 {
			t.Fatal("the model changed shape: update this test")
		}
		stripped := anchorLine.ReplaceAllString(model[start:end], "")
		expectProblem(t, checkThreatModel(".", model[:start]+stripped+model[end:]), "has no anchor")
	})
}

func weakenFile(t *testing.T, root, file, from, to string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(file))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), from) {
		t.Fatalf("%s does not contain %q: update this test", file, from)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), from, to)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func expectProblem(t *testing.T, problems []string, want string) {
	t.Helper()
	for _, p := range problems {
		if strings.Contains(p, want) {
			return
		}
	}
	t.Errorf("expected a problem containing %q, got %v", want, problems)
}
