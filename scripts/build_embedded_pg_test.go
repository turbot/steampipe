package scripts

// Tests for the PostgreSQL source checks in build-embedded-pg.sh. Each runs the script
// with a stand-in curl first on PATH that serves files from the test's own directory, so
// they need bash, tar and shasum but no network, and never reach the build itself.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const script = "build-embedded-pg.sh"

// tamperedMarker is the file the tampered source's configure writes when it runs.
const tamperedMarker = "TAMPERED_SOURCE_RAN"

type scriptRun struct {
	output    string
	err       error
	outputDir string
	urls      []string // every URL the stand-in curl was asked for, in order
}

// tamperedSource returns a source tarball for version whose configure leaves
// tamperedMarker beside the source tree and fails, standing in for a replaced source.
func tamperedSource(t *testing.T, version string) []byte {
	t.Helper()
	configure := fmt.Sprintf("#!/bin/sh\necho ran > ../%s\nexit 1\n", tamperedMarker)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	dir := "postgresql-" + version + "/"
	for _, h := range []*tar.Header{
		{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: dir + "configure", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(configure))},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tw.Write([]byte(configure)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// checksumFile is what postgresql.org publishes beside a tarball.
func checksumFile(sha, version string) []byte {
	return []byte(fmt.Sprintf("%s  postgresql-%s.tar.bz2\n", sha, version))
}

// pinnedSHA reads the SHA-256 the script pins for version.
func pinnedSHA(t *testing.T, version string) string {
	t.Helper()
	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(version) + `\)\s*PG_SHA256="([0-9a-f]{64})"`)
	m := re.FindSubmatch(src)
	if m == nil {
		t.Fatalf("%s pins no PG_SHA256 for PostgreSQL %s", script, version)
	}
	return string(m[1])
}

// runScript runs the script for version with the stand-in curl serving served (file name
// to contents) and cached (file name to contents) already in the output directory.
func runScript(t *testing.T, version string, served, cached map[string][]byte) scriptRun {
	t.Helper()
	root := t.TempDir()
	serveDir := filepath.Join(root, "served")
	binDir := filepath.Join(root, "bin")
	outputDir := filepath.Join(root, "out")
	home := filepath.Join(root, "home")
	curlLog := filepath.Join(root, "curl.log")
	for _, d := range []string{serveDir, binDir, outputDir, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, b := range served {
		if err := os.WriteFile(filepath.Join(serveDir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, b := range cached {
		if err := os.WriteFile(filepath.Join(outputDir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The stand-in calls cat and cp by full path, never through PATH, so it cannot reach itself.
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	cpPath, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	curl := fmt.Sprintf(`#!/usr/bin/env bash
# Stand-in curl: serves %[1]q/<the URL's last path element>, like a host that answers
# 404 for anything else, and logs each URL it is asked for.
out="" url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    --retry) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
printf '%%s\n' "$url" >> %[2]q
f=%[1]q/"${url##*/}"
[ -f "$f" ] || exit 22
if [ -n "$out" ]; then %[3]q "$f" "$out"; else %[4]q "$f"; fi
`, serveDir, curlLog, cpPath, catPath)
	if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(curl), 0o700); err != nil { //nolint:gosec // G306: the stand-in must be executable
		t.Fatal(err)
	}

	scriptPath, err := filepath.Abs(script)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", scriptPath, version, outputDir)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + root,
		"LC_ALL=C",
	}
	out, runErr := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s did not finish in time:\n%s", script, out)
	}

	var urls []string
	if b, err := os.ReadFile(curlLog); err == nil {
		urls = strings.Fields(string(b))
	}
	return scriptRun{output: string(out), err: runErr, outputDir: outputDir, urls: urls}
}

// assertSourceUnused fails the test unless the script exited non-zero without
// extracting the source or running anything from it.
func assertSourceUnused(t *testing.T, r scriptRun, version string) {
	t.Helper()
	if r.err == nil {
		t.Errorf("%s exited 0; want a failure\n%s", script, r.output)
	}
	if _, err := os.Stat(filepath.Join(r.outputDir, "postgresql-"+version)); err == nil {
		t.Errorf("%s extracted the tampered source\n%s", script, r.output)
	}
	if _, err := os.Stat(filepath.Join(r.outputDir, tamperedMarker)); err == nil {
		t.Errorf("%s ran the tampered source's configure\n%s", script, r.output)
	}
}

// The tarball and the checksum published beside it both differ from the genuine release.
// The build must refuse it: it checks the tarball against the pinned hash, not the
// published one.
func TestBuildEmbeddedPG_RefusesTamperedSourceWithMatchingPublishedChecksum(t *testing.T) {
	const version = "14.24"
	tampered := tamperedSource(t, version)
	r := runScript(t, version, map[string][]byte{
		"postgresql-14.24.tar.bz2":        tampered,
		"postgresql-14.24.tar.bz2.sha256": checksumFile(sha256Hex(tampered), version),
	}, nil)

	assertSourceUnused(t, r, version)
	if !strings.Contains(r.output, "differs from the one pinned") {
		t.Errorf("output does not say the published checksum differs from the pinned one:\n%s", r.output)
	}
}

// Only the tarball is replaced; the published checksum is the genuine one.
func TestBuildEmbeddedPG_RefusesTamperedSourceWithGenuinePublishedChecksum(t *testing.T) {
	const version = "14.24"
	r := runScript(t, version, map[string][]byte{
		"postgresql-14.24.tar.bz2":        tamperedSource(t, version),
		"postgresql-14.24.tar.bz2.sha256": checksumFile(pinnedSHA(t, version), version),
	}, nil)

	assertSourceUnused(t, r, version)
	if !strings.Contains(r.output, "SHA-256 mismatch") {
		t.Errorf("output does not report a SHA-256 mismatch:\n%s", r.output)
	}
}

// A tampered tarball left in the output directory by an earlier run is not downloaded
// again, so it must still be checked against the pin.
func TestBuildEmbeddedPG_RefusesTamperedCachedSource(t *testing.T) {
	const version = "14.24"
	tampered := tamperedSource(t, version)
	r := runScript(t, version,
		map[string][]byte{"postgresql-14.24.tar.bz2.sha256": checksumFile(pinnedSHA(t, version), version)},
		map[string][]byte{"postgresql-14.24.tar.bz2": tampered})

	assertSourceUnused(t, r, version)
	if !strings.Contains(r.output, "SHA-256 mismatch") {
		t.Errorf("output does not report a SHA-256 mismatch:\n%s", r.output)
	}
	for _, u := range r.urls {
		if strings.HasSuffix(u, ".tar.bz2") {
			t.Errorf("%s downloaded %s again; want the cached file checked", script, u)
		}
	}
}

// A version with no pinned hash has nothing to check its source against, so the script
// must stop before it downloads anything.
func TestBuildEmbeddedPG_RefusesVersionWithNoPinnedChecksum(t *testing.T) {
	const version = "99.1"
	tampered := tamperedSource(t, version)
	r := runScript(t, version, map[string][]byte{
		"postgresql-99.1.tar.bz2":        tampered,
		"postgresql-99.1.tar.bz2.sha256": checksumFile(sha256Hex(tampered), version),
	}, nil)

	assertSourceUnused(t, r, version)
	if !strings.Contains(r.output, "no pinned SHA-256 for PostgreSQL 99.1") {
		t.Errorf("output does not say the version has no pinned checksum:\n%s", r.output)
	}
	if len(r.urls) != 0 {
		t.Errorf("%s downloaded %v; want nothing downloaded for an unpinned version", script, r.urls)
	}
}
