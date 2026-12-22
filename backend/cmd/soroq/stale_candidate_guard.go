package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"soroq/backend/internal/nativeelf"
)

// When SOROQ ran the build, the artifact it then discovers must be one THIS build produced.
//
// Artifact discovery globs a fixed set of output paths and returns the newest match. That is correct
// for the ordinary single-flavor project, and silently wrong the moment the build writes somewhere the
// globs do not cover -- a custom output directory, a build script that writes elsewhere, another
// artifact type. Discovery then finds nothing from this build and happily returns a LEFTOVER artifact
// from an earlier, unrelated build. The release registers, the digests are internally consistent, and
// the shipped code is not the code the developer just built.
//
// Ownership is decided in two steps:
//
//  1. An artifact written after the build began was written by the build. Nothing more to prove.
//  2. An artifact the build did NOT rewrite is the normal result of a Gradle build that was already up
//     to date (a retry after a network failure, a second `soroq release` with no source change), so
//     its age proves nothing either way. Its CONTENT does: a successful build leaves the variant's
//     Flutter output in build/app/intermediates/flutter/<variant>/, current for today's sources, and
//     the artifact is this build's output exactly when it packages that code and those assets.
//
// Step 2 used to be a refusal, which turned every up-to-date build into "the artifact is older than
// the build" and left the developer to delete build/ to get a release out.
//
// It applies ONLY when Soroq ran the build. An explicit --artifact, or --build=false, is the developer
// naming the file on purpose and is left alone.
//
// flutterBuildArgs are the arguments the build was run with. explicitArtifactCommand is the command
// line that names the artifact by hand, shown in the refusal: it differs between release (--artifact)
// and patch (--candidate-artifact).
func guardStaleDiscoveredArtifact(projectDir, flavor, artifactPath string, buildStartedAt time.Time, flutterBuildArgs []string, explicitArtifactCommand string) error {
	if buildStartedAt.IsZero() || strings.TrimSpace(artifactPath) == "" {
		return nil
	}
	info, err := os.Stat(artifactPath)
	if err != nil {
		return nil // a missing artifact is reported by the caller's own not-found path
	}
	// Filesystem timestamp granularity can be as coarse as a second; allow a small margin so a
	// genuinely fresh artifact is never rejected for rounding.
	if !info.ModTime().Before(buildStartedAt.Add(-2 * time.Second)) {
		return nil
	}
	notThisBuild := nonReleaseBuildEvidence(flutterBuildArgs)
	if notThisBuild == "" {
		notThisBuild = androidArtifactDiffersFromFlutterBuildOutput(projectDir, flavor, artifactPath)
	}
	if notThisBuild == "" {
		return nil
	}
	return fmt.Errorf(`the artifact Soroq found is older than the build it just ran, and is not that build's output

  found:        %s
  last written: %s
  build began:  %s
  evidence:     %s

A build that is already up to date leaves its artifact untouched, so Soroq compared the artifact with
the Flutter output this build left in build/app/intermediates/flutter/ — and they differ. This file is
left over from an earlier build and is NOT the code you just compiled. Registering it would ship the
wrong code under a release that looks internally consistent.

The usual cause is a build whose output lands outside the paths Soroq scans: a custom output
directory, a build script that writes elsewhere, or a flavored build run without telling Soroq the
flavor (pass --flavor <name> so Soroq builds it and looks only in that flavor's output locations).
Soroq does not guess.

Point Soroq at the file your build actually produced:

    %s`,
		artifactPath,
		info.ModTime().UTC().Format(time.RFC3339),
		buildStartedAt.UTC().Format(time.RFC3339),
		notThisBuild,
		explicitArtifactCommand)
}

const (
	explicitReleaseArtifactCommand = "soroq release android --build=false --artifact <path-to-your-artifact> [--flavor <name>]"
	explicitPatchArtifactCommand   = "soroq patch android --build=false --candidate-artifact <path-to-your-artifact> [--flavor <name>]"
)

// nonReleaseBuildEvidence reports a build that was told to be something other than a release build.
// Such a build assembles the debug or profile variant and leaves the RELEASE variant's Flutter output
// exactly as an earlier build wrote it — where it matches a leftover release artifact perfectly and
// proves nothing about this build. The content comparison is only evidence for the variant the build
// actually built, so it is not consulted.
func nonReleaseBuildEvidence(flutterBuildArgs []string) string {
	for _, arg := range flutterBuildArgs {
		if arg == "--debug" || arg == "--profile" {
			return fmt.Sprintf("this build was run with %s, so it did not build the release variant this artifact belongs to", arg)
		}
	}
	return ""
}

// flutterBuildOutputDirForFlavor returns the directory the Flutter Gradle plugin assembles a release
// variant into: build/app/intermediates/flutter/<variant>/, holding <abi>/app.so and flutter_assets/.
// The variant is "release" without a flavor and "<flavor>Release" with one; Gradle fixes the casing
// from the flavor's declaration, not from what was typed after --flavor, so the directory is matched
// case-insensitively, as flavored artifact discovery is.
func flutterBuildOutputDirForFlavor(projectDir, flavor string) (string, bool) {
	root := filepath.Join(projectDir, "build", "app", "intermediates", "flutter")
	want := strings.ToLower(flavor) + "release"
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.ToLower(entry.Name()) == want {
			return filepath.Join(root, entry.Name()), true
		}
	}
	return "", false
}

// androidArtifactDiffersFromFlutterBuildOutput compares what an APK/AAB packages with what the build
// of this flavor compiled. It returns "" when the artifact is that build's output, and otherwise one
// sentence naming the first thing that proves it is not (or that prevents the proof: no proof is a
// refusal, never an assumption).
//
// Code is compared by ELF build-id, not by digest. The Android Gradle plugin strips libapp.so while
// packaging, so the packaged library never has the bytes of the compiler's app.so; the Dart AOT
// build-id is a hash of the snapshot's instructions and data and survives the strip unchanged.
// Measured on a Soroq-built APK+AAB and a stock Flutter 3.50 AAB: sizes 26.8 MB vs 18.1 MB, build-ids
// identical for every ABI. Only when a library carries no build-id are the bytes compared.
//
// Assets are compared byte for byte: the Gradle plugin copies flutter_assets/ into the artifact
// unmodified (same measurement: 133 of 133 entries identical), and an asset-only change leaves the
// code, and so the build-id, exactly as it was.
func androidArtifactDiffersFromFlutterBuildOutput(projectDir, flavor, artifactPath string) string {
	outputDir, ok := flutterBuildOutputDirForFlavor(projectDir, flavor)
	if !ok {
		return fmt.Sprintf("this build left no Flutter release output for %s under %s, so it did not build what this artifact holds",
			describeFlavor(flavor), filepath.Join(projectDir, "build", "app", "intermediates", "flutter"))
	}
	reader, err := zip.OpenReader(artifactPath)
	if err != nil {
		return fmt.Sprintf("the artifact cannot be read as an APK/AAB: %v", err)
	}
	defer reader.Close()

	// An AAB nests each module's files under the module's name (base/lib/..., base/assets/...).
	moduleDepth := 0
	if strings.EqualFold(filepath.Ext(artifactPath), ".aab") {
		moduleDepth = 1
	}
	comparedLibraries := 0
	for _, entry := range reader.File {
		parts := strings.Split(entry.Name, "/")
		if len(parts) <= moduleDepth {
			continue
		}
		parts = parts[moduleDepth:]
		switch {
		case len(parts) == 3 && parts[0] == "lib" && parts[2] == "libapp.so":
			if reason := packagedDartCodeDiffers(entry, filepath.Join(outputDir, parts[1], "app.so")); reason != "" {
				return reason
			}
			comparedLibraries++
		case len(parts) > 2 && parts[0] == "assets" && parts[1] == "flutter_assets" && !entry.FileInfo().IsDir():
			built := filepath.Join(append([]string{outputDir, "flutter_assets"}, parts[2:]...)...)
			if reason := packagedAssetDiffers(entry, built); reason != "" {
				return reason
			}
		}
	}
	if comparedLibraries == 0 {
		return "the artifact packages no libapp.so, so there is no compiled Dart code to match against this build"
	}
	return ""
}

func packagedDartCodeDiffers(entry *zip.File, builtPath string) string {
	built, err := os.ReadFile(builtPath)
	if err != nil {
		return fmt.Sprintf("%s has no counterpart in this build (%s: %v)", entry.Name, builtPath, err)
	}
	packaged, err := readZipEntryBytes(entry)
	if err != nil {
		return fmt.Sprintf("%s cannot be read from the artifact: %v", entry.Name, err)
	}
	packagedID, packagedOK := nativeelf.GNUBuildID(packaged)
	builtID, builtOK := nativeelf.GNUBuildID(built)
	if packagedOK && builtOK {
		if packagedID != builtID {
			return fmt.Sprintf("%s has build-id %s, but this build compiled build-id %s (%s)", entry.Name, packagedID, builtID, builtPath)
		}
		return ""
	}
	if !bytes.Equal(packaged, built) {
		return fmt.Sprintf("%s carries no comparable ELF build-id and its bytes differ from what this build compiled (%s)", entry.Name, builtPath)
	}
	return ""
}

func packagedAssetDiffers(entry *zip.File, builtPath string) string {
	built, err := os.Open(builtPath)
	if err != nil {
		return fmt.Sprintf("%s has no counterpart in this build (%s: %v)", entry.Name, builtPath, err)
	}
	defer built.Close()
	builtHash := sha256.New()
	if _, err := io.Copy(builtHash, built); err != nil {
		return fmt.Sprintf("%s cannot be read: %v", builtPath, err)
	}
	packaged, err := entry.Open()
	if err != nil {
		return fmt.Sprintf("%s cannot be read from the artifact: %v", entry.Name, err)
	}
	defer packaged.Close()
	packagedHash := sha256.New()
	if _, err := io.Copy(packagedHash, packaged); err != nil {
		return fmt.Sprintf("%s cannot be read from the artifact: %v", entry.Name, err)
	}
	if !bytes.Equal(packagedHash.Sum(nil), builtHash.Sum(nil)) {
		return fmt.Sprintf("%s differs from the asset this build produced (%s)", entry.Name, builtPath)
	}
	return ""
}

func readZipEntryBytes(entry *zip.File) ([]byte, error) {
	reader, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}
