package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type pluginSetTestPlugin struct {
	name          string
	version       string
	nativeBuild   *bool
	devDependency bool
}

func boolPtr(v bool) *bool { return &v }

// writeFlutterPluginsDependencies writes .flutter-plugins-dependencies the way `flutter pub get` does,
// with each plugin's own pubspec.yaml at the path the file points to.
func writeFlutterPluginsDependencies(t *testing.T, projectDir string, plugins []pluginSetTestPlugin) {
	t.Helper()
	cache := t.TempDir()
	android := []map[string]any{}
	for _, plugin := range plugins {
		pluginDir := filepath.Join(cache, plugin.name+"-"+plugin.version)
		if err := os.MkdirAll(pluginDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(pluginDir, "pubspec.yaml"), "name: "+plugin.name+"\nversion: "+plugin.version+"\n")
		entry := map[string]any{"name": plugin.name, "path": pluginDir + "/", "dependencies": []string{}, "dev_dependency": plugin.devDependency}
		if plugin.nativeBuild != nil {
			entry["native_build"] = *plugin.nativeBuild
		}
		android = append(android, entry)
	}
	raw, err := json.Marshal(map[string]any{
		"info":    "This is a generated file; do not edit or check into version control.",
		"plugins": map[string]any{"ios": []any{}, "android": android},
		"version": "3.50.3",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(projectDir, ".flutter-plugins-dependencies"), string(raw))
}

var pluginSetAtRelease = []pluginSetTestPlugin{
	{name: "url_launcher_android", version: "6.3.2", nativeBuild: boolPtr(true)},
	{name: "shared_preferences_android", version: "2.4.0", nativeBuild: boolPtr(true)},
	// Listed without native_build, as older Flutter versions wrote the file: still Android code.
	{name: "legacy_plugin", version: "1.0.0"},
	// Neither of these puts Kotlin/Java in a release build, so neither may cause a refusal.
	{name: "dart_only_android_impl", version: "1.0.0", nativeBuild: boolPtr(false)},
	{name: "integration_test", version: "0.0.0", nativeBuild: boolPtr(true), devDependency: true},
}

func TestAndroidPluginSetRecordsOnlyPluginsWithAndroidCode(t *testing.T) {
	dir := t.TempDir()
	writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
	if err := recordAndroidReleasePluginSet(dir, "rel-1"); err != nil {
		t.Fatal(err)
	}
	got, recorded, err := loadAndroidReleasePluginSet(dir, "rel-1")
	if err != nil || !recorded {
		t.Fatalf("record not readable: recorded=%v err=%v", recorded, err)
	}
	want := []androidNativePlugin{
		{Name: "legacy_plugin", Version: "1.0.0"},
		{Name: "shared_preferences_android", Version: "2.4.0"},
		{Name: "url_launcher_android", Version: "6.3.2"},
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("recorded %+v, want %+v", got, want)
		}
	}
}

// THE DEFECT: a Kotlin/Java-only plugin change moves no native library and no asset, so the artifact
// gate passed it and the patched Dart called channels the installed dex does not have.
func TestAndroidCodePatchRefusesChangedPluginSetByName(t *testing.T) {
	for name, tc := range map[string]struct {
		candidate []pluginSetTestPlugin
		want      []string
	}{
		"plugin added": {
			append(append([]pluginSetTestPlugin{}, pluginSetAtRelease...), pluginSetTestPlugin{name: "camera_android", version: "0.10.9", nativeBuild: boolPtr(true)}),
			[]string{"camera_android 0.10.9 — added"},
		},
		"plugin upgraded": {
			append([]pluginSetTestPlugin{{name: "url_launcher_android", version: "6.3.9", nativeBuild: boolPtr(true)}}, pluginSetAtRelease[1:]...),
			[]string{"url_launcher_android 6.3.2 -> 6.3.9"},
		},
		"plugin removed": {
			pluginSetAtRelease[1:],
			[]string{"url_launcher_android 6.3.2 — removed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
			if err := recordAndroidReleasePluginSet(dir, "rel-1"); err != nil {
				t.Fatal(err)
			}
			writeFlutterPluginsDependencies(t, dir, tc.candidate)
			err := assertAndroidPluginSetUnchanged(dir, "rel-1")
			if err == nil {
				t.Fatal("a changed Android plugin set must refuse the code patch")
			}
			for _, want := range append(tc.want, "release rel-1", "new store release") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal should mention %q:\n%s", want, err)
				}
			}
		})
	}
}

// No false refusals: the same set, and changes confined to plugins that put no Android code in a
// release build, are deliverable.
func TestAndroidCodePatchAcceptsUnchangedPluginSet(t *testing.T) {
	dir := t.TempDir()
	writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
	if err := recordAndroidReleasePluginSet(dir, "rel-1"); err != nil {
		t.Fatal(err)
	}
	if err := assertAndroidPluginSetUnchanged(dir, "rel-1"); err != nil {
		t.Fatalf("an unchanged plugin set must pass: %v", err)
	}
	dartOnlyChanges := append([]pluginSetTestPlugin{}, pluginSetAtRelease[:3]...)
	dartOnlyChanges = append(dartOnlyChanges,
		pluginSetTestPlugin{name: "dart_only_android_impl", version: "2.0.0", nativeBuild: boolPtr(false)},
		pluginSetTestPlugin{name: "another_dart_only_impl", version: "1.0.0", nativeBuild: boolPtr(false)},
		pluginSetTestPlugin{name: "integration_test", version: "9.9.9", nativeBuild: boolPtr(true), devDependency: true},
	)
	writeFlutterPluginsDependencies(t, dir, dartOnlyChanges)
	if err := assertAndroidPluginSetUnchanged(dir, "rel-1"); err != nil {
		t.Fatalf("Dart-only and dev-only plugin changes are deliverable and must pass: %v", err)
	}
}

// Releases registered by CLI v0.16.0 and older have no record, and a project may have no plugin file.
// Unknown never refuses and never fails.
func TestAndroidPluginSetUnknownNeverRefuses(t *testing.T) {
	dir := t.TempDir()
	writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
	if err := assertAndroidPluginSetUnchanged(dir, "released-by-an-older-cli"); err != nil {
		t.Fatalf("a release with no plugin record must stay patchable: %v", err)
	}

	noPluginFile := t.TempDir()
	if err := recordAndroidReleasePluginSet(noPluginFile, "rel-1"); err != nil {
		t.Fatalf("a project with no plugin file must still release: %v", err)
	}
	if _, recorded, err := loadAndroidReleasePluginSet(noPluginFile, "rel-1"); recorded || err != nil {
		t.Fatalf("an unknown set must not be recorded as an empty one: recorded=%v err=%v", recorded, err)
	}

	if err := recordAndroidReleasePluginSet(dir, "rel-2"); err != nil {
		t.Fatal(err)
	}
	for _, unreadable := range []string{"", "not json", `{"plugins": null}`} {
		writeFile(t, filepath.Join(dir, ".flutter-plugins-dependencies"), unreadable)
		if err := assertAndroidPluginSetUnchanged(dir, "rel-2"); err != nil {
			t.Fatalf("an unreadable candidate plugin file (%q) is unknown, not a change: %v", unreadable, err)
		}
	}
}

// A damaged record is reported, not treated as "no record": that would switch the check off silently.
func TestAndroidPluginSetDamagedRecordIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
	path := androidPluginSetRecordPath(dir, "rel-1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, `{"schema":"soroq.android.plugins.v1","plugins":[`)
	err := assertAndroidPluginSetUnchanged(dir, "rel-1")
	if err == nil || !strings.Contains(err.Error(), "unreadable Android plugin record") {
		t.Fatalf("a truncated record must be reported, got %v", err)
	}
}

// The release command writes the record when — and only when — Soroq ran the build.
func TestReleaseAndroidRecordsThePluginSetOnlyForItsOwnBuild(t *testing.T) {
	dir := newFlavorReleaseProject(t)
	plane := newFakeReleasePlane(t)
	writeFlutterPluginsDependencies(t, dir, pluginSetAtRelease)
	built := filepath.Join(dir, "build", "app", "outputs", "bundle", "release", "app-release.aab")
	stubAndroidReleaseBuild(t, func([]string) error {
		writeFlavorTestArtifact(t, built, "runtime-built")
		return nil
	})
	if err := runReleaseAndroid([]string{"--project-dir", dir, "--api", plane.server.URL, "--arch", "arm64-v8a"}); err != nil {
		t.Fatalf("release: %v", err)
	}
	plugins, recorded, err := loadAndroidReleasePluginSet(dir, plane.registered[0].ID)
	if err != nil || !recorded || len(plugins) != 3 {
		t.Fatalf("a Soroq-built release must record its plugin set: %+v recorded=%v err=%v", plugins, recorded, err)
	}

	explicitDir := newFlavorReleaseProject(t)
	explicitPlane := newFakeReleasePlane(t)
	writeFlutterPluginsDependencies(t, explicitDir, pluginSetAtRelease)
	explicit := filepath.Join(explicitDir, "elsewhere", "app-release.aab")
	writeFlavorTestArtifact(t, explicit, "runtime-explicit")
	if err := runReleaseAndroid([]string{"--project-dir", explicitDir, "--api", explicitPlane.server.URL, "--arch", "arm64-v8a", "--artifact", explicit}); err != nil {
		t.Fatalf("release --artifact: %v", err)
	}
	if _, recorded, err := loadAndroidReleasePluginSet(explicitDir, explicitPlane.registered[0].ID); recorded || err != nil {
		t.Fatalf("an --artifact release is not tied to this project's plugins and must record nothing: recorded=%v err=%v", recorded, err)
	}
}
