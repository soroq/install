package depgraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// DART PUB WORKSPACES (`resolution: workspace`): the packages of a monorepo share ONE resolution. Its pubspec.lock and
// .dart_tool/package_config.json are the workspace root's, the app has neither, and the packages of the workspace are
// in no lock at all.

type workspacePubspec struct {
	Name                string               `yaml:"name"`
	Version             string               `yaml:"version"`
	Resolution          string               `yaml:"resolution"`
	Workspace           []string             `yaml:"workspace"`
	DependencyOverrides map[string]yaml.Node `yaml:"dependency_overrides"`
}

// readWorkspacePubspec reads dir's pubspec.yaml as pub does: a pubspec_overrides.yaml next to it replaces
// `resolution`, `workspace` and `dependency_overrides`. ok is false when dir holds no pubspec.
func readWorkspacePubspec(dir string) (p workspacePubspec, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, "pubspec.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return p, false, fmt.Errorf("parse %s: %w", filepath.Join(dir, "pubspec.yaml"), err)
	}
	over, err := os.ReadFile(filepath.Join(dir, "pubspec_overrides.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return p, true, nil
	}
	if err != nil {
		return p, false, err
	}
	var keys map[string]yaml.Node
	var o workspacePubspec
	if err := yaml.Unmarshal(over, &keys); err != nil {
		return p, false, fmt.Errorf("parse %s: %w", filepath.Join(dir, "pubspec_overrides.yaml"), err)
	}
	if err := yaml.Unmarshal(over, &o); err != nil {
		return p, false, fmt.Errorf("parse %s: %w", filepath.Join(dir, "pubspec_overrides.yaml"), err)
	}
	if _, set := keys["resolution"]; set {
		p.Resolution = o.Resolution
	}
	if _, set := keys["workspace"]; set {
		p.Workspace = o.Workspace
	}
	if _, set := keys["dependency_overrides"]; set {
		p.DependencyOverrides = o.DependencyOverrides
	}
	return p, true, nil
}

// WorkspaceRoot returns the root directory of the pub workspace projectDir's package resolves in, or "" when it
// resolves on its own.
func WorkspaceRoot(projectDir string) (string, error) {
	dir, err := filepath.Abs(projectDir)
	if err != nil {
		return "", err
	}
	p, ok, err := readWorkspacePubspec(dir)
	if err != nil || !ok || p.Resolution != "workspace" {
		return "", err
	}
	// The first package above that does not itself resolve in a workspace is the root (workspaces nest).
	for at := filepath.Dir(dir); ; at = filepath.Dir(at) {
		p, ok, err := readWorkspacePubspec(at)
		if err != nil {
			return "", err
		}
		if ok && p.Resolution != "workspace" {
			if len(p.Workspace) == 0 {
				break
			}
			return at, nil
		}
		if at == filepath.Dir(at) {
			break
		}
	}
	return "", fmt.Errorf("%s has `resolution: workspace`, but no pubspec.yaml above it lists a `workspace:`", filepath.Join(dir, "pubspec.yaml"))
}

// LockPath is the pubspec.lock projectDir's package resolves with: its own, or its workspace root's.
func LockPath(projectDir string) string { return resolutionFile(projectDir, "pubspec.lock") }

// ConfigPath is the package_config.json projectDir's package builds with: its own when it has one (a Soroq build
// installs one there, in a workspace too), else its workspace root's.
func ConfigPath(projectDir string) string {
	own := filepath.Join(projectDir, ".dart_tool", "package_config.json")
	if _, err := os.Stat(own); err == nil {
		return own
	}
	return resolutionFile(projectDir, filepath.Join(".dart_tool", "package_config.json"))
}

func resolutionFile(projectDir, rel string) string {
	if root, err := WorkspaceRoot(projectDir); err == nil && root != "" {
		return filepath.Join(root, rel)
	}
	return filepath.Join(projectDir, rel)
}

// WorkspaceOverrides returns the dependency_overrides that make projectDir's package resolve on its own to what it
// resolves to in the workspace at root: the workspace's overrides, and each workspace package it reaches at its path.
// (Only those it reaches: pub adds every overridden package to a resolution.) `flutter pub get` must have run.
func WorkspaceOverrides(projectDir, root string) (map[string]any, error) {
	dir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	app, _, err := readWorkspacePubspec(dir)
	if err != nil {
		return nil, err
	}
	var graph struct {
		Roots    []string `json:"roots"`
		Packages []struct {
			Name            string   `json:"name"`
			Dependencies    []string `json:"dependencies"`
			DevDependencies []string `json:"devDependencies"`
		} `json:"packages"`
	}
	var cfg packageConfig
	cfgPath := filepath.Join(root, ".dart_tool", "package_config.json")
	for path, into := range map[string]any{filepath.Join(root, ".dart_tool", "package_graph.json"): &graph, cfgPath: &cfg} {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read the pub workspace's resolution (run `flutter pub get`): %w", err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	edges := map[string][]string{}
	for _, p := range graph.Packages {
		edges[p.Name] = p.Dependencies
		if p.Name == app.Name {
			edges[p.Name] = append(append([]string{}, p.Dependencies...), p.DevDependencies...)
		}
	}
	if _, ok := edges[app.Name]; !ok {
		return nil, fmt.Errorf("the pub workspace at %s was resolved without %s (run `flutter pub get`)", root, app.Name)
	}
	reached := map[string]bool{}
	for queue := []string{app.Name}; len(queue) > 0; queue = queue[1:] {
		if name := queue[0]; !reached[name] {
			reached[name] = true
			queue = append(queue, edges[name]...)
		}
	}
	roots := map[string]string{}
	for _, p := range cfg.Packages {
		roots[p.Name] = resolveRoot(cfgPath, p.RootURI)
	}
	out := map[string]any{}
	for _, member := range graph.Roots { // every package of the workspace, its root included
		at := roots[member]
		if at == "" {
			return nil, fmt.Errorf("the pub workspace at %s has no location for its package %s", root, member)
		}
		p, _, err := readWorkspacePubspec(at)
		if err != nil {
			return nil, err
		}
		for name, node := range p.DependencyOverrides {
			if !reached[name] {
				continue
			}
			var v any
			if err := node.Decode(&v); err != nil {
				return nil, fmt.Errorf("%s: dependency_overrides %s: %w", filepath.Join(at, "pubspec.yaml"), name, err)
			}
			if m, ok := v.(map[string]any); ok {
				if rel, ok := m["path"].(string); ok && !filepath.IsAbs(rel) {
					m["path"] = filepath.Join(at, rel)
				}
			}
			out[name] = v
		}
		if member != app.Name && reached[member] {
			out[member] = map[string]any{"path": at}
		}
	}
	return out, nil
}

// workspaceLockEntry describes a package of the app's own workspace, which no lock lists: a local package, like a path
// dependency.
func workspaceLockEntry(projectDir, dir string) (lockPackage, bool) {
	app, ok, err := readWorkspacePubspec(projectDir)
	if err != nil || !ok || app.Resolution != "workspace" || dir == "" {
		return lockPackage{}, false
	}
	p, ok, err := readWorkspacePubspec(dir)
	if err != nil || !ok || p.Resolution != "workspace" {
		return lockPackage{}, false
	}
	if p.Version == "" {
		p.Version = "0.0.0" // (what pub locks for a path dependency without one)
	}
	return lockPackage{Source: string(SourcePath), Version: p.Version}, true
}
