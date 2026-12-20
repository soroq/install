package main

import (
	"os"
	"path/filepath"
	"testing"
)

// An iOS build leaves a Soroq-resolved package_config.json (generator "soroq"). Flutter skips its implicit
// `pub get` for a third-party package config, so an Android build of the same project never resolved a
// dependency added after it (3.50.3 lifecycle lane, gate 4). Before an Android build the Soroq config is
// handed back to pub; one pub wrote is untouched.
func TestReleaseSoroqIsolatedResolution(t *testing.T) {
	write := func(t *testing.T, dir, generator string) string {
		t.Helper()
		p := filepath.Join(dir, ".dart_tool", "package_config.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"configVersion":2,"packages":[],"generator":"` + generator + `"}`
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("soroq config is removed so flutter re-resolves", func(t *testing.T) {
		dir := t.TempDir()
		p := write(t, dir, "soroq")
		if err := releaseSoroqIsolatedResolution(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("Soroq-generated package config still present (stat err %v)", err)
		}
	})

	t.Run("pub config is left alone", func(t *testing.T) {
		dir := t.TempDir()
		p := write(t, dir, "pub")
		if err := releaseSoroqIsolatedResolution(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("pub-generated package config was removed: %v", err)
		}
	})

	t.Run("iOS-pinned lock is removed even beside a pub config", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "pub")
		lock := pinnedLockPath(dir)
		if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, []byte("packages: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := releaseSoroqIsolatedResolution(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("iOS-pinned lock still present (stat err %v): the Android dependency check would read a stale graph", err)
		}
	})

	t.Run("no config is fine", func(t *testing.T) {
		if err := releaseSoroqIsolatedResolution(t.TempDir()); err != nil {
			t.Fatal(err)
		}
	})
}
