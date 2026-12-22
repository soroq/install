package main

// Android plugin-set gate for the native-AOT code lane.
//
// A code patch replaces lib/<abi>/libapp.so and nothing else. A plugin's Kotlin/Java half is compiled
// into the installed app's classes*.dex, which stays exactly as the store release shipped it. So when a
// plugin with Android code is added, removed or upgraded after the release, the patched Dart calls
// platform channels the installed app does not have, or has with an older contract — a
// MissingPluginException after first frame, which no rollback catches.
//
// The base-vs-candidate artifact comparison cannot see this: it compares native libraries and assets,
// and a Kotlin/Java-only plugin changes neither. So the release records the set of plugins that
// contribute Android code, with their versions, and a patch built from a different set is refused by
// plugin name.
//
// The dex itself is deliberately NOT compared. One measurement (the same project built twice, eight
// hours apart, APK and AAB) gave byte-identical classes*.dex, but one project on one machine does not
// establish that R8 output is stable across checkouts, machines and AGP versions, and a digest that is
// wrong even occasionally refuses deliverable patches. The plugin set is derived from the resolved
// dependencies, not from compiler output, so it cannot differ between two builds of the same inputs.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	androidPluginSetRecordFile   = "android_plugins.json"
	androidPluginSetRecordSchema = "soroq.android.plugins.v1"
)

// androidNativePlugin is one plugin that compiles Android (Kotlin/Java/C++) code into the app.
type androidNativePlugin struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// androidPluginSetRecord is written beside the stashed release artifact in .soroq/releases/<release-id>/.
// Its absence means "unknown": the release predates the record, or Soroq did not build it and so has
// no project state that provably belongs to the artifact.
type androidPluginSetRecord struct {
	Schema     string                `json:"schema"`
	ReleaseID  string                `json:"release_id"`
	Plugins    []androidNativePlugin `json:"plugins"`
	RecordedAt time.Time             `json:"recorded_at"`
}

func androidPluginSetRecordPath(projectDir, releaseID string) string {
	return filepath.Join(projectDir, ".soroq", "releases", slugifyReleaseID(releaseID), androidPluginSetRecordFile)
}

// readProjectAndroidNativePlugins reads the plugins Flutter resolved for the project's Android build
// from .flutter-plugins-dependencies, which `flutter pub get` (and so every build) rewrites. The second
// result is false when the set cannot be known — the file is absent or not in the shape Flutter writes
// — and the caller must then neither record nor compare: an unknown set is not an empty one.
//
// Only plugins that put Android code in the app are returned. A Dart-only Android implementation
// (native_build: false) lives in libapp.so and IS delivered by a code patch; a dev_dependency plugin is
// left out of release builds altogether. The version comes from the plugin's own pubspec.yaml at the
// path Flutter resolved, which holds for hosted, git and path dependencies alike.
func readProjectAndroidNativePlugins(projectDir string) ([]androidNativePlugin, bool) {
	raw, err := os.ReadFile(filepath.Join(projectDir, ".flutter-plugins-dependencies"))
	if err != nil {
		return nil, false
	}
	var parsed struct {
		Plugins map[string][]struct {
			Name          string `json:"name"`
			Path          string `json:"path"`
			NativeBuild   *bool  `json:"native_build"`
			DevDependency bool   `json:"dev_dependency"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Plugins == nil {
		return nil, false
	}
	plugins := []androidNativePlugin{}
	for _, plugin := range parsed.Plugins["android"] {
		name := strings.TrimSpace(plugin.Name)
		// native_build was added to the file after the list itself; a Flutter that does not write it
		// lists only plugins with native code.
		if name == "" || plugin.DevDependency || (plugin.NativeBuild != nil && !*plugin.NativeBuild) {
			continue
		}
		version, _ := inferFlutterProjectVersion(filepath.Join(plugin.Path, "pubspec.yaml"))
		plugins = append(plugins, androidNativePlugin{Name: name, Version: version})
	}
	sort.Slice(plugins, func(i, j int) bool { return plugins[i].Name < plugins[j].Name })
	return plugins, true
}

// recordAndroidReleasePluginSet stores the project's Android plugin set with a release Soroq just
// built. When the set is unknown nothing is written, so a later patch sees "unknown", never "none".
func recordAndroidReleasePluginSet(projectDir, releaseID string) error {
	plugins, known := readProjectAndroidNativePlugins(projectDir)
	if !known {
		return nil
	}
	path := androidPluginSetRecordPath(projectDir, releaseID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(androidPluginSetRecord{
		Schema:     androidPluginSetRecordSchema,
		ReleaseID:  releaseID,
		Plugins:    plugins,
		RecordedAt: time.Now().UTC(),
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadAndroidReleasePluginSet returns (plugins, true, nil) when the release has a record. No record is
// (nil, false, nil): releases registered by CLI v0.16.0 and older, or from an explicit --artifact, have
// none and stay patchable on the artifact comparison alone. A record that exists but cannot be read as
// one is an error, not "unknown": a damaged safety record must not quietly switch the check off.
func loadAndroidReleasePluginSet(projectDir, releaseID string) ([]androidNativePlugin, bool, error) {
	path := androidPluginSetRecordPath(projectDir, releaseID)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var record androidPluginSetRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.Schema != androidPluginSetRecordSchema {
		return nil, false, fmt.Errorf("release %s: unreadable Android plugin record %s", releaseID, path)
	}
	return record.Plugins, true, nil
}

// diffAndroidNativePlugins lists, one line per plugin, what differs between the set a release shipped
// and the set a candidate was built with.
func diffAndroidNativePlugins(base, candidate []androidNativePlugin) []string {
	baseVersions := map[string]string{}
	for _, plugin := range base {
		baseVersions[plugin.Name] = plugin.Version
	}
	candidateVersions := map[string]string{}
	for _, plugin := range candidate {
		candidateVersions[plugin.Name] = plugin.Version
	}
	describe := func(version string) string {
		if version == "" {
			return "(no version)"
		}
		return version
	}
	var changes []string
	for name, version := range candidateVersions {
		baseVersion, shipped := baseVersions[name]
		switch {
		case !shipped:
			changes = append(changes, fmt.Sprintf("%s %s — added; the release does not contain it", name, describe(version)))
		case baseVersion != version:
			changes = append(changes, fmt.Sprintf("%s %s -> %s — the release contains %s", name, describe(baseVersion), describe(version), describe(baseVersion)))
		}
	}
	for name, version := range baseVersions {
		if _, kept := candidateVersions[name]; !kept {
			changes = append(changes, fmt.Sprintf("%s %s — removed; the release still contains it", name, describe(version)))
		}
	}
	sort.Strings(changes)
	return changes
}

// assertAndroidPluginSetUnchanged refuses a code patch whose candidate was built with a different set
// of Android-code plugins than its base release shipped. It must only be called when Soroq built the
// candidate from projectDir in this run: only then does the project's plugin set describe the candidate.
func assertAndroidPluginSetUnchanged(projectDir, releaseID string) error {
	base, recorded, err := loadAndroidReleasePluginSet(projectDir, releaseID)
	if err != nil || !recorded {
		return err
	}
	candidate, known := readProjectAndroidNativePlugins(projectDir)
	if !known {
		return nil
	}
	changes := diffAndroidNativePlugins(base, candidate)
	if len(changes) == 0 {
		return nil
	}
	return fmt.Errorf(`android code patch refused — the app's Android plugins changed since release %s:

  %s

A plugin's Kotlin/Java code is compiled into the installed app (classes.dex), and a code patch replaces
only the Dart payload (lib/<abi>/libapp.so). The patched Dart would call platform channels the installed
app does not have, or has in the older version — a failure after startup that no rollback catches.

This change needs a new store release. To patch release %s instead, build from the plugin versions it
shipped with (restore pubspec.yaml and pubspec.lock to the release's commit, then run the patch again).`,
		releaseID, strings.Join(changes, "\n  "), releaseID)
}
