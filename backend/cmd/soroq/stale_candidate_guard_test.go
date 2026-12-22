package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeArtifactWithModTime(t *testing.T, path string, modTime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte("artifact"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// staleGuardBuild lays out what a finished Android build leaves behind: the Flutter output of one
// variant (compiled Dart code per ABI plus flutter_assets) and an artifact packaging some code and
// assets, last written `age` before the build Soroq is about to be asked about.
type staleGuardBuild struct {
	variant       string            // build/app/intermediates/flutter/<variant>
	builtCode     []byte            // the variant's arm64-v8a/app.so
	builtAssets   map[string]string // the variant's flutter_assets
	artifact      string            // path relative to the project
	packagedCode  []byte
	packagedAsset map[string]string
}

func (b staleGuardBuild) write(t *testing.T, age time.Duration) (projectDir, artifactPath string, buildStart time.Time) {
	t.Helper()
	projectDir = t.TempDir()
	outputDir := filepath.Join(projectDir, "build", "app", "intermediates", "flutter", b.variant)
	built := map[string]string{filepath.Join("arm64-v8a", "app.so"): string(b.builtCode)}
	for name, content := range b.builtAssets {
		built[filepath.Join("flutter_assets", filepath.FromSlash(name))] = content
	}
	for rel, content := range built {
		path := filepath.Join(outputDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, content)
	}
	prefix := ""
	if strings.HasSuffix(b.artifact, ".aab") {
		prefix = "base/"
	}
	entries := map[string][]byte{prefix + "lib/arm64-v8a/libapp.so": b.packagedCode}
	for name, content := range b.packagedAsset {
		entries[prefix+"assets/flutter_assets/"+name] = []byte(content)
	}
	artifactPath = filepath.Join(projectDir, filepath.FromSlash(b.artifact))
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifactZip(t, artifactPath, entries)
	buildStart = time.Now()
	written := buildStart.Add(-age)
	if err := os.Chtimes(artifactPath, written, written); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	return projectDir, artifactPath, buildStart
}

// strippedLikeGradle returns the same library with different bytes and the same build-id, which is
// what the Android Gradle plugin's strip step does to libapp.so on its way into the artifact.
func strippedLikeGradle(t *testing.T, lib []byte) []byte {
	t.Helper()
	stripped := append(append([]byte{}, lib...), make([]byte, 64)...)
	if string(stripped) == string(lib) {
		t.Fatal("the packaged library must differ in bytes or the test proves nothing about build-ids")
	}
	return stripped
}

// A flavored build writes outside the globbed paths, so discovery returns a leftover artifact from an
// earlier build. Registering it ships code the developer did not just compile.
func TestStaleArtifactAfterOurOwnBuildIsRefused(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "app-release.apk")
	buildStart := time.Now()
	writeArtifactWithModTime(t, artifact, buildStart.Add(-45*time.Minute))

	err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, nil, explicitReleaseArtifactCommand)
	if err == nil {
		t.Fatal("an artifact older than the build Soroq just ran must be refused, not registered")
	}
	for _, want := range []string{"older than the build", "--flavor", "--build=false --artifact", "left no Flutter release output"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal should mention %q:\n%s", want, err)
		}
	}
}

func TestFreshArtifactFromOurBuildIsAccepted(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "app-release.apk")
	buildStart := time.Now()
	writeArtifactWithModTime(t, artifact, buildStart.Add(30*time.Second))
	if err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, nil, explicitReleaseArtifactCommand); err != nil {
		t.Fatalf("an artifact written by this build must be accepted: %v", err)
	}
}

// Coarse filesystem timestamps must not reject a genuinely fresh artifact.
func TestArtifactWrittenAtBuildStartIsAccepted(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "app-release.apk")
	buildStart := time.Now()
	writeArtifactWithModTime(t, artifact, buildStart.Add(-1*time.Second))
	if err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, nil, explicitReleaseArtifactCommand); err != nil {
		t.Fatalf("sub-second timestamp granularity must not trip the guard: %v", err)
	}
}

// The developer naming a file explicitly (or --build=false) is not Soroq's build; leave it alone.
func TestGuardIsInertWhenSoroqDidNotBuild(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "app-release.apk")
	writeArtifactWithModTime(t, artifact, time.Now().Add(-72*time.Hour))
	if err := guardStaleDiscoveredArtifact(dir, "", artifact, time.Time{}, nil, explicitReleaseArtifactCommand); err != nil {
		t.Fatalf("an explicitly supplied artifact must not be second-guessed: %v", err)
	}
}

// THE DEFECT: Gradle is up to date, so it does not rewrite the artifact, and the artifact is exactly
// what this build produces. Its age is not evidence; refusing it blocked every retry of a release.
func TestUpToDateGradleBuildArtifactIsAccepted(t *testing.T) {
	code := gateBuildIDFixture(t, "arm64-v8a", "a")
	assets := map[string]string{"AssetManifest.bin": "manifest-v1", "soroq/soroq_metadata.json": `{"v":1}`}
	for name, build := range map[string]struct {
		flavor string
		layout staleGuardBuild
	}{
		"unflavored apk": {"", staleGuardBuild{variant: "release", artifact: "build/app/outputs/flutter-apk/app-release.apk"}},
		"unflavored aab": {"", staleGuardBuild{variant: "release", artifact: "build/app/outputs/bundle/release/app-release.aab"}},
		"flavored aab":   {"Prod", staleGuardBuild{variant: "prodRelease", artifact: "build/app/outputs/bundle/prodRelease/app-prod-release.aab"}},
	} {
		t.Run(name, func(t *testing.T) {
			layout := build.layout
			layout.builtCode, layout.builtAssets = code, assets
			layout.packagedCode, layout.packagedAsset = strippedLikeGradle(t, code), assets
			dir, artifact, buildStart := layout.write(t, 45*time.Minute)
			if err := guardStaleDiscoveredArtifact(dir, build.flavor, artifact, buildStart, nil, explicitReleaseArtifactCommand); err != nil {
				t.Fatalf("an up-to-date build's unchanged artifact is this build's output and must be accepted:\n%v", err)
			}
		})
	}
}

// The other half: an artifact the build did not rewrite AND that does not hold what the build
// compiled is a leftover, whichever earlier build or flavor it came from.
func TestStaleArtifactFromAnotherBuildOrFlavorIsRefused(t *testing.T) {
	current := gateBuildIDFixture(t, "arm64-v8a", "a")
	earlier := gateBuildIDFixture(t, "arm64-v8a", "b")
	assets := map[string]string{"AssetManifest.bin": "manifest-v1"}
	for name, tc := range map[string]struct {
		flavor string
		layout staleGuardBuild
		want   string
	}{
		"code from an earlier build": {"", staleGuardBuild{
			variant: "release", artifact: "build/app/outputs/flutter-apk/app-release.apk",
			builtCode: current, builtAssets: assets, packagedCode: earlier, packagedAsset: assets,
		}, "lib/arm64-v8a/libapp.so has build-id"},
		"same code, assets from an earlier build": {"", staleGuardBuild{
			variant: "release", artifact: "build/app/outputs/bundle/release/app-release.aab",
			builtCode: current, builtAssets: assets, packagedCode: strippedLikeGradle(t, current),
			packagedAsset: map[string]string{"AssetManifest.bin": "manifest-v0"},
		}, "base/assets/flutter_assets/AssetManifest.bin differs"},
		"an asset this build no longer produces": {"", staleGuardBuild{
			variant: "release", artifact: "build/app/outputs/flutter-apk/app-release.apk",
			builtCode: current, builtAssets: assets, packagedCode: current,
			packagedAsset: map[string]string{"AssetManifest.bin": "manifest-v1", "assets/removed.png": "png"},
		}, "assets/flutter_assets/assets/removed.png has no counterpart"},
		// The only Flutter output on disk is the dev flavor's and it matches the artifact byte for
		// byte — which proves the artifact is dev's, not the prod build Soroq just ran.
		"another flavor's build": {"prod", staleGuardBuild{
			variant: "devRelease", artifact: "build/app/outputs/bundle/prodRelease/app-prod-release.aab",
			builtCode: current, builtAssets: assets, packagedCode: current, packagedAsset: assets,
		}, `left no Flutter release output for flavor "prod"`},
		"an unflavored build when a flavor was asked for": {"prod", staleGuardBuild{
			variant: "release", artifact: "build/app/outputs/flutter-apk/app-prod-release.apk",
			builtCode: current, builtAssets: assets, packagedCode: current, packagedAsset: assets,
		}, `left no Flutter release output for flavor "prod"`},
	} {
		t.Run(name, func(t *testing.T) {
			dir, artifact, buildStart := tc.layout.write(t, 45*time.Minute)
			err := guardStaleDiscoveredArtifact(dir, tc.flavor, artifact, buildStart, nil, explicitPatchArtifactCommand)
			if err == nil {
				t.Fatal("a leftover artifact must be refused")
			}
			for _, want := range []string{tc.want, "older than the build", "--build=false --candidate-artifact"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal should mention %q:\n%s", want, err)
				}
			}
		})
	}
}

// A --debug or --profile build leaves the release variant's output untouched, so a leftover release
// artifact matches it exactly. That match says nothing about this build and must not be taken as proof.
func TestUpToDateProofIsNotUsedForANonReleaseBuild(t *testing.T) {
	code := gateBuildIDFixture(t, "arm64-v8a", "a")
	assets := map[string]string{"AssetManifest.bin": "manifest-v1"}
	layout := staleGuardBuild{
		variant: "release", artifact: "build/app/outputs/flutter-apk/app-release.apk",
		builtCode: code, builtAssets: assets, packagedCode: strippedLikeGradle(t, code), packagedAsset: assets,
	}
	for _, mode := range []string{"--debug", "--profile"} {
		dir, artifact, buildStart := layout.write(t, 45*time.Minute)
		err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, []string{"--no-pub", mode}, explicitReleaseArtifactCommand)
		if err == nil || !strings.Contains(err.Error(), "was run with "+mode) {
			t.Fatalf("%s: a leftover release artifact must be refused after a non-release build, got %v", mode, err)
		}
		if err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, []string{"--no-pub"}, explicitReleaseArtifactCommand); err != nil {
			t.Fatalf("the same layout after a release build is the up-to-date case and must pass: %v", err)
		}
	}
}

// A library with no build-id cannot be identified across a strip, so only identical bytes prove it.
func TestUpToDateArtifactWithoutBuildIDNeedsIdenticalCode(t *testing.T) {
	assets := map[string]string{"AssetManifest.bin": "manifest-v1"}
	same := staleGuardBuild{
		variant: "release", artifact: "build/app/outputs/flutter-apk/app-release.apk",
		builtCode: []byte("not-elf"), builtAssets: assets, packagedCode: []byte("not-elf"), packagedAsset: assets,
	}
	dir, artifact, buildStart := same.write(t, time.Hour)
	if err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, nil, explicitReleaseArtifactCommand); err != nil {
		t.Fatalf("identical code must be accepted without a build-id: %v", err)
	}
	different := same
	different.packagedCode = []byte("not-elf-either")
	dir, artifact, buildStart = different.write(t, time.Hour)
	err := guardStaleDiscoveredArtifact(dir, "", artifact, buildStart, nil, explicitReleaseArtifactCommand)
	if err == nil || !strings.Contains(err.Error(), "no comparable ELF build-id") {
		t.Fatalf("differing code without a build-id must be refused, got %v", err)
	}
}

// Unflavored patches had no guard at all: after a build that rewrote nothing Soroq looks at, the
// newest leftover became the candidate and its code was published as the patch.
func TestPatchAndroidUnflavoredCandidateBuildRefusesStaleOutput(t *testing.T) {
	dir := newFlavorReleaseProject(t)
	old := filepath.Join(dir, "build", "app", "outputs", "bundle", "release", "app-release.aab")
	writeFlavorTestArtifact(t, old, "runtime-old")
	_ = os.Chtimes(old, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour))
	builds := 0
	prev := androidPatchBuildFn
	androidPatchBuildFn = func(string, string, string, []string) error { builds++; return nil }
	t.Cleanup(func() { androidPatchBuildFn = prev })

	err := runPatchAndroid([]string{"--project-dir", dir, "--api", "http://127.0.0.1:1"})
	if err == nil || !strings.Contains(err.Error(), "older than the build") || !strings.Contains(err.Error(), "--candidate-artifact") {
		t.Fatalf("expected the stale-candidate refusal on the unflavored path, got %v", err)
	}
	if builds != 1 {
		t.Fatalf("candidate builds = %d, want 1", builds)
	}
}
