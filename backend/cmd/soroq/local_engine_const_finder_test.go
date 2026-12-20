package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Flutter 3.50 removed const_finder.dart.snapshot from the host engine cache: its icon tree shaker reads the
// compiler's recorded_uses.json instead. The 3.50.3 frontend therefore has no const_finder, and a local-engine
// layout that required it failed every 3.50.3 build before compiling anything (found on the first device
// build, 2026-12-20). Older frontends still ship it and their builds still need it linked.

func writeHostEngineFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveFrontendHostEngineDirWithoutConstFinder(t *testing.T) {
	cache := t.TempDir()
	engine := filepath.Join(cache, "artifacts", "engine")
	writeHostEngineFile(t, filepath.Join(engine, "android-arm64-release", "darwin-x64"), "gen_snapshot")
	writeHostEngineFile(t, filepath.Join(engine, "darwin-x64"), "icudtl.dat") // the 3.50 shape: no const_finder
	writeHostEngineFile(t, filepath.Join(engine, "darwin-x64"), "font-subset")

	got, err := resolveFrontendHostEngineDir(cache)
	if err != nil {
		t.Fatalf("3.50-shaped cache: %v", err)
	}
	if want := filepath.Join(engine, "darwin-x64"); got != want {
		t.Fatalf("host engine dir = %s, want %s", got, want)
	}
}

func TestResolveFrontendHostEngineDirPrefersConstFinder(t *testing.T) {
	cache := t.TempDir()
	engine := filepath.Join(cache, "artifacts", "engine")
	writeHostEngineFile(t, filepath.Join(engine, "aaa-icu-only"), "icudtl.dat")
	writeHostEngineFile(t, filepath.Join(engine, "darwin-x64"), "icudtl.dat")
	writeHostEngineFile(t, filepath.Join(engine, "darwin-x64"), "const_finder.dart.snapshot")

	got, err := resolveFrontendHostEngineDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(engine, "darwin-x64"); got != want {
		t.Fatalf("host engine dir = %s, want the one with const_finder %s", got, want)
	}
}

func TestResolveFrontendHostEngineDirRefusesWithoutICU(t *testing.T) {
	cache := t.TempDir()
	writeHostEngineFile(t, filepath.Join(cache, "artifacts", "engine", "darwin-x64"), "font-subset")
	if _, err := resolveFrontendHostEngineDir(cache); err == nil {
		t.Fatal("a cache with no icudtl.dat anywhere must be refused")
	}
}

func TestLinkOptionalConstFinder(t *testing.T) {
	hostOut := filepath.Join(t.TempDir(), "host_release")
	link := filepath.Join(hostOut, "gen", "const_finder.dart.snapshot")

	without := t.TempDir()
	if err := linkOptionalConstFinder(without, hostOut); err != nil {
		t.Fatalf("absent const_finder (Flutter 3.50) must not be an error: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("nothing should be linked when the frontend has no const_finder (lstat err %v)", err)
	}

	with := t.TempDir()
	writeHostEngineFile(t, with, "const_finder.dart.snapshot")
	if err := linkOptionalConstFinder(with, hostOut); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(link)
	if err != nil || target != filepath.Join(with, "const_finder.dart.snapshot") {
		t.Fatalf("const_finder link = %q (%v), want %s", target, err, filepath.Join(with, "const_finder.dart.snapshot"))
	}
}
