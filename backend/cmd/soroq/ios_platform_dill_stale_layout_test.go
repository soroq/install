package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A build that fails after the local-engine layout links the frontend's STOCK flutter_patched_sdk, but before
// materializeIOSSoroqPatchedSDK swaps in the Soroq platform, leaves the stock platform at the layout path.
// The base-contract compile must not pick it up: it lacks Soroq's dart:_internal hooks and every later build
// failed with "Method not found: 'soroqRedirectToPatch'" (2026-12-20).
func TestIOSToolchainPlatformDillIgnoresStaleStockLayoutLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const version = "soroq-ios-test-stale-layout"
	bundle := filepath.Join(home, ".soroq", "toolchains", version, "ios")

	soroqPlatform := []byte("SOROQ platform_strong with soroqRedirectToPatch")
	sum := sha256.Sum256(soroqPlatform)
	writeFile := func(rel string, data []byte) {
		t.Helper()
		p := filepath.Join(bundle, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("platform_strong", soroqPlatform)
	writeFile("engine.json", []byte(`{"artifacts":{"platform_strong":"`+hex.EncodeToString(sum[:])+`"}}`))
	// The stale stock platform a failed layout left behind.
	writeFile(filepath.Join("out", iosLocalEngineTargetName, "flutter_patched_sdk", "platform_strong.dill"), []byte("STOCK platform"))

	got, err := iosToolchainPlatformDill(version)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(bundle, "platform_strong") {
		t.Fatalf("platform = %s, want the hash-checked bundle artifact, not the stale layout link", got)
	}

	// A tampered bundle artifact is still refused rather than silently replaced by the layout path.
	writeFile("platform_strong", []byte("tampered"))
	if _, err := iosToolchainPlatformDill(version); err == nil || !strings.Contains(err.Error(), "engine.json declares") {
		t.Fatalf("tampered platform_strong: err = %v, want a hash refusal", err)
	}
}

// Bundles without the flat artifact still resolve through the layout.
func TestIOSToolchainPlatformDillFallsBackToLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const version = "soroq-ios-test-layout-only"
	p := filepath.Join(home, ".soroq", "toolchains", version, "ios", "out", iosLocalEngineTargetName, "flutter_patched_sdk", "platform_strong.dill")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("layout platform"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := iosToolchainPlatformDill(version)
	if err != nil || got != p {
		t.Fatalf("layout-only bundle: got %q, %v; want %q", got, err, p)
	}
}
