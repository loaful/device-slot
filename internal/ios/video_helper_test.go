package ios

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The helper is compiled with what xcrun finds, staged beside its place and named
// after its source. A compiler that fails leaves the one that is there.
func TestBuildVideoHelper(t *testing.T) {
	t.Parallel()
	stateDir, bin := t.TempDir(), t.TempDir()
	xcrun := func(body string) {
		t.Helper()
		// A child that another test forks meanwhile would hold the open file for
		// a moment, and Linux runs no file that is open for writing.
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		if err := os.WriteFile(filepath.Join(bin, "xcrun"), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	getenv := func(string) string { return bin }
	r := Runner{Environ: []string{"PATH=/usr/bin:/bin"}}
	if got := FindVideoHelper(stateDir); got != "" {
		t.Fatalf("found %s before a build", got)
	}
	if _, err := r.BuildVideoHelper(context.Background(), getenv, stateDir); err == nil {
		t.Fatal("built without xcrun")
	}

	xcrun(`[ "$1 $2 $3" = "--sdk macosx swiftc" ] || exit 9
while [ $# -gt 1 ]; do [ "$1" = -o ] && out="$2"; shift; done
cp "$1" "$out"
`)
	path, err := r.BuildVideoHelper(context.Background(), getenv, stateDir)
	if err != nil || path != FindVideoHelper(stateDir) || path == "" {
		t.Fatalf("built %q, %v; found %q", path, err, FindVideoHelper(stateDir))
	}
	made, _ := os.ReadFile(path)
	if string(made) != string(videoHelperSource) {
		t.Fatal("it was not made of the embedded source")
	}

	xcrun("echo 'main.swift:1: error: no such module' >&2; exit 1\n")
	if _, err := r.BuildVideoHelper(context.Background(), getenv, stateDir); err == nil || !strings.Contains(err.Error(), "no such module") {
		t.Fatalf("a compiler that fails: %v", err)
	}
	xcrun("exit 0\n")
	if _, err := r.BuildVideoHelper(context.Background(), getenv, stateDir); err == nil {
		t.Fatal("a compiler that makes nothing")
	}
	entries, _ := os.ReadDir(filepath.Join(stateDir, "ios"))
	if FindVideoHelper(stateDir) != path || len(entries) != 1 {
		t.Fatalf("after failed builds: %v", entries)
	}

	// Another source is another helper.
	if err := os.Rename(path, filepath.Join(stateDir, "ios", "video-helper-0011223344556677")); err != nil {
		t.Fatal(err)
	}
	if got := FindVideoHelper(stateDir); got != "" {
		t.Fatalf("found %s of another version", got)
	}
}
