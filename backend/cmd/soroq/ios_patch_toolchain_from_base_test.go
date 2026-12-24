package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An iOS patch is built with the toolchain whose ENGINE built its base, read from the base's baseline,
// whatever the active frontend prefers (an R9 base on a machine whose active toolchain is R10).
func TestDeriveIOSPatchToolchainFromBase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := zeroTouchFixture(t, "void main() {}\n")
	soroqBytes, err := readProjectSoroqYAML(dir)
	if err != nil {
		t.Fatal(err)
	}
	pubBytes, _ := os.ReadFile(filepath.Join(dir, "pubspec.yaml"))
	meta, err := buildSoroqBundledMetadata(soroqBytes, pubBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := deriveIOSPatchToolchainFromBase(dir); ok {
		t.Fatal("no baseline yet: nothing to derive")
	}
	writeFixtureFile(t, freehandReleaseDir(dir, strings.ToLower(meta.Soroq.RuntimeID)), "baseline.json",
		`{"engine_revision":"soroq.ios_engine.x.r9"}`)
	tool := func(name, rev string) {
		writeFixtureFile(t, filepath.Join(home, ".soroq", "toolchains", name, "ios"), "engine.json",
			`{"soroq_engine_revision":"`+rev+`"}`)
	}
	tool("soroq-ios-3.44.9-r10", "soroq.ios_engine.x.r10")
	tool("soroq-ios-3.44.9-r9", "soroq.ios_engine.x.r9")
	if got, ok := deriveIOSPatchToolchainFromBase(dir); !ok || got != "soroq-ios-3.44.9-r9" {
		t.Fatalf("derived %q (ok=%v), want the R9 toolchain that built the base", got, ok)
	}
	// Two directories claiming the base's engine: ambiguous, so the caller derives as before.
	tool("soroq-ios-3.44.9-r9-copy", "soroq.ios_engine.x.r9")
	if got, ok := deriveIOSPatchToolchainFromBase(dir); ok {
		t.Fatalf("ambiguous engine must not pick one, got %q", got)
	}
}

// The explicit iOS commands find their toolchain the way `--platforms=ios` does.
func TestExplicitIOSCommandsDefaultTheirToolchain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Cleanup(func() { iosPatchBaseFrontend = soroqFrontendChoice{} })
	dir := zeroTouchFixture(t, "void main() {}\n")
	args := []string{"--engine", "--project-dir", dir, "--", "--dart-define=A=b"}
	toolchainOf := func(got []string) string {
		head, tail := splitFlutterPassthrough(got)
		if len(tail) != 1 || tail[0] != "--dart-define=A=b" {
			t.Fatalf("Flutter flags changed: %q", tail)
		}
		v, _ := flagValue(head, "toolchain")
		return v
	}
	tool := func(name, rev string) {
		writeFixtureFile(t, filepath.Join(home, ".soroq", "toolchains", name, "ios"), "engine.json",
			`{"soroq_engine_revision":"`+rev+`"}`)
	}

	if got := toolchainOf(withDefaultIOSReleaseToolchain(args)); got != "" {
		t.Fatalf("nothing installed, yet release got %q", got)
	}
	tool("soroq-ios-new", "rev-new")
	if got := toolchainOf(withDefaultIOSReleaseToolchain(args)); got != "soroq-ios-new" {
		t.Fatalf("release toolchain %q", got)
	}
	// A patch never falls back to a toolchain that did not build the base.
	if got := toolchainOf(withDefaultIOSPatchToolchain(args)); got != "" {
		t.Fatalf("no base, yet patch got %q", got)
	}
	soroqBytes, err := readProjectSoroqYAML(dir)
	if err != nil {
		t.Fatal(err)
	}
	pubBytes, _ := os.ReadFile(filepath.Join(dir, "pubspec.yaml"))
	meta, err := buildSoroqBundledMetadata(soroqBytes, pubBytes)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, freehandReleaseDir(dir, strings.ToLower(meta.Soroq.RuntimeID)), "baseline.json", `{"engine_revision":"rev-old"}`)
	if got := toolchainOf(withDefaultIOSPatchToolchain(args)); got != "" {
		t.Fatalf("the base's toolchain is not installed, yet patch got %q", got)
	}
	tool("soroq-ios-old", "rev-old")
	if got := toolchainOf(withDefaultIOSPatchToolchain(args)); got != "soroq-ios-old" {
		t.Fatalf("patch toolchain %q, want the base's", got)
	}
	explicit := append([]string{"--toolchain", "mine"}, args...)
	if r, p := toolchainOf(withDefaultIOSReleaseToolchain(explicit)), toolchainOf(withDefaultIOSPatchToolchain(explicit)); r != "mine" || p != "mine" {
		t.Fatalf("an explicit toolchain was replaced: release %q, patch %q", r, p)
	}
}
