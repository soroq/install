package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

var errVersionTestBuildRan = errors.New("the build ran")

// newVersionedReleaseProject is a release project whose pubspec states version.
func newVersionedReleaseProject(t *testing.T, version string) string {
	t.Helper()
	dir := newFlavorReleaseProject(t)
	writeFile(t, filepath.Join(dir, "pubspec.yaml"), "name: app\nversion: "+version+"\n"+testSoroqFlutterPubspec)
	return dir
}

// THE DEFECT: `--version 2.0.0+9` against `version: 1.2.3+45` passed every pre-build check, spent the
// whole Gradle build, and was then refused because the artifact says 1.2.3+45.
func TestReleaseAndroidRefusesAContradictedVersionBeforeBuilding(t *testing.T) {
	dir := newVersionedReleaseProject(t, "1.2.3+45")
	builds := 0
	stubAndroidReleaseBuild(t, func([]string) error { builds++; return errVersionTestBuildRan })

	err := runReleaseAndroid([]string{"--project-dir", dir, "--api", "http://127.0.0.1:1", "--version", "2.0.0+9"})
	if err == nil {
		t.Fatal("a --version the pubspec contradicts must be refused")
	}
	if builds != 0 {
		t.Fatalf("the build ran %d time(s) before the refusal", builds)
	}
	for _, want := range []string{`--version "2.0.0+9"`, `"1.2.3+45"`, "bump `version:` in", "pubspec.yaml", "Nothing has been built"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal should mention %q:\n%s", want, err)
		}
	}
}

// No false refusals: an agreeing --version, and every case where only the artifact knows its version,
// go on to the build.
func TestReleaseAndroidVersionPreCheckLetsTheBuildDecideWhenUnsure(t *testing.T) {
	for name, tc := range map[string]struct {
		pubspecVersion string
		args           []string
	}{
		"override equals pubspec":             {"1.2.3+45", []string{"--version", "1.2.3+45"}},
		"no override":                         {"1.2.3+45", nil},
		"pubspec states no build number":      {"1.2.3", []string{"--version", "1.2.3+1"}},
		"version set on the flutter command":  {"1.2.3+45", []string{"--version", "2.0.0+9", "--", "--build-name=2.0.0", "--build-number=9"}},
		"build number set on flutter command": {"1.2.3+45", []string{"--version", "1.2.3+46", "--", "--build-number", "46"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newVersionedReleaseProject(t, tc.pubspecVersion)
			builds := 0
			stubAndroidReleaseBuild(t, func([]string) error { builds++; return errVersionTestBuildRan })
			args := append([]string{"--project-dir", dir, "--api", "http://127.0.0.1:1"}, tc.args...)
			err := runReleaseAndroid(args)
			if !errors.Is(err, errVersionTestBuildRan) || builds != 1 {
				t.Fatalf("the build must run and decide (builds=%d): %v", builds, err)
			}
		})
	}
}
