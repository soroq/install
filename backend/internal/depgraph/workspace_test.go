package depgraph

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A monorepo: apps/shop and packages/shared resolve in the workspace at its root, packages/other too but shop does not
// use it. Its lock lists neither.
func writeWorkspace(t *testing.T) (root, app string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sum := strings.Repeat("ab", 32)
	for rel, text := range map[string]string{
		"pubspec.yaml": "name: mono\nworkspace:\n  - apps/shop\n  - packages/*\ndependency_overrides:\n" +
			"  collection: 1.19.1\n  unused: 2.0.0\n",
		"apps/shop/pubspec.yaml":                 "name: shop\nresolution: workspace\ndependencies:\n  shared: ^1.0.0\ndev_dependencies:\n  lints: any\n",
		"packages/shared/pubspec.yaml":           "name: shared\nversion: 1.2.0\nresolution: workspace\ndependencies:\n  collection: any\n",
		"packages/shared/pubspec_overrides.yaml": "dependency_overrides:\n  lints:\n    path: ../../vendor/lints\n",
		"packages/other/pubspec.yaml":            "name: other\nresolution: workspace\n",
		"cache/collection/pubspec.yaml":          "name: collection\n",
		"pubspec.lock": "packages:\n  collection:\n    dependency: \"direct overridden\"\n    description:\n      name: collection\n" +
			"      sha256: " + sum + "\n      url: \"https://pub.dev\"\n    source: hosted\n    version: \"1.19.1\"\n",
		".dart_tool/package_config.json": `{"configVersion":2,"packages":[
			{"name":"mono","rootUri":"../"},{"name":"shop","rootUri":"../apps/shop"},{"name":"shared","rootUri":"../packages/shared"},
			{"name":"other","rootUri":"../packages/other"},{"name":"collection","rootUri":"../cache/collection"}]}`,
		".dart_tool/package_graph.json": `{"roots":["mono","other","shared","shop"],"packages":[
			{"name":"mono","dependencies":[],"devDependencies":[]},{"name":"other","dependencies":["unused"],"devDependencies":[]},
			{"name":"shop","dependencies":["shared"],"devDependencies":["lints"]},
			{"name":"shared","dependencies":["collection"],"devDependencies":[]},
			{"name":"collection","dependencies":[]},{"name":"lints","dependencies":[]},{"name":"unused","dependencies":[]}]}`,
	} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, filepath.Join(root, "apps", "shop")
}

func TestAnAppInAPubWorkspaceUsesTheWorkspacesResolution(t *testing.T) {
	root, app := writeWorkspace(t)
	if got, err := WorkspaceRoot(app); err != nil || got != root {
		t.Fatalf("workspace root %q, %v", got, err)
	}
	if got := LockPath(app); got != filepath.Join(root, "pubspec.lock") {
		t.Errorf("lock %s", got)
	}
	if got := ConfigPath(app); got != filepath.Join(root, ".dart_tool", "package_config.json") {
		t.Errorf("package config %s", got)
	}
	g, err := Resolve(app)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.PackageNames(); !reflect.DeepEqual(got, []string{"collection", "shared"}) {
		t.Errorf("runtime packages %v", got)
	}
	if p := g.Packages["shared"]; p.Source != SourcePath || p.Version != "1.2.0" || p.TreeHash == "" {
		t.Errorf("the workspace package is recorded as %+v", p)
	}
	// Not a workspace package, and not locked: still refused.
	if err := os.WriteFile(filepath.Join(app, "pubspec.yaml"), []byte("name: shop\nresolution: workspace\ndependencies:\n  absent: any\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(app); err == nil {
		t.Error("an unresolved dependency of a workspace app was accepted")
	}

	// A build's own package config, installed in the app, is the one it built with.
	own := filepath.Join(app, ".dart_tool", "package_config.json")
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ConfigPath(app); got != own {
		t.Errorf("package config %s", got)
	}
}

func TestWorkspaceOverridesAreWhatTheAppReaches(t *testing.T) {
	root, app := writeWorkspace(t)
	got, err := WorkspaceOverrides(app, root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"collection": "1.19.1",
		"lints":      map[string]any{"path": filepath.Join(root, "vendor", "lints")},
		"shared":     map[string]any{"path": filepath.Join(root, "packages", "shared")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("overrides %v, want %v", got, want)
	}
}

func TestAProjectOfItsOwnHasNoWorkspace(t *testing.T) {
	root, _ := writeWorkspace(t)
	if got, err := WorkspaceRoot(root); err != nil || got != "" {
		t.Errorf("the workspace root resolves in %q, %v", got, err)
	}
	// Under a workspace, but not of it.
	vendor := filepath.Join(root, "vendor", "app")
	if err := os.MkdirAll(vendor, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendor, "pubspec.yaml"), []byte("name: app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := WorkspaceRoot(vendor); err != nil || got != "" {
		t.Errorf("a project of its own resolves in %q, %v", got, err)
	}
	if got := LockPath(vendor); got != filepath.Join(vendor, "pubspec.lock") {
		t.Errorf("lock %s", got)
	}
	// Said to be of one, and none is there.
	alone := t.TempDir()
	if err := os.WriteFile(filepath.Join(alone, "pubspec.yaml"), []byte("name: app\nresolution: workspace\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkspaceRoot(alone); err == nil {
		t.Error("a workspace package without its workspace was accepted")
	}
}
