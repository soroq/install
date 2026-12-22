package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// passthroughProject is a project plus a HOME holding exactly one toolchain per platform, so the
// toolchain, the release id and the API base are all DERIVED -- the three flags v0.16.0 appended after
// the developer's `--`.
func passthroughProject(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, toolchain := range []string{"soroq-android-test", "soroq-ios-test"} {
		if err := os.MkdirAll(filepath.Join(home, ".soroq", "toolchains", toolchain), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return projectWithIdentity(t, "dev.soroq.canonapp", "1.2.3+4")
}

// assertLaneArgs checks one platform's lane arguments: the Flutter flags are exactly what the
// developer typed, still last, and every Soroq flag the lane needs is in front of the `--`.
func assertLaneArgs(t *testing.T, platform string, got []string, wantPassthrough []string, wantHead map[string]string) {
	t.Helper()
	head, passthrough := splitFlutterPassthrough(got)
	if !reflect.DeepEqual(passthrough, wantPassthrough) {
		t.Fatalf("%s: Flutter passthrough = %q, want %q (full args %q)", platform, passthrough, wantPassthrough, got)
	}
	for flag, want := range wantHead {
		value, ok := flagValue(head, flag)
		if !ok {
			t.Fatalf("%s: --%s is not among the Soroq flags before `--`: %q", platform, flag, got)
		}
		if want != "" && value != want {
			t.Fatalf("%s: --%s = %q, want %q (full args %q)", platform, flag, value, want, got)
		}
	}
}

func TestPlatformsArgumentSplittingKeepsDerivedFlagsBeforeTheFlutterPassthrough(t *testing.T) {
	flutterFlags := []string{"--dart-define=A=b", "--obfuscate", "--split-debug-info", "out/symbols"}
	laneArgs := map[string]func(platform string, rest []string) ([]string, error){
		"release": releaseLaneArgs,
		"patch":   patchLaneArgs,
	}
	cases := []struct {
		name      string
		platforms string
		extra     []string
		want      map[string]map[string]string
	}{
		{
			name:      "one platform, everything derived",
			platforms: "ios",
			want: map[string]map[string]string{
				"ios": {"toolchain": "soroq-ios-test", "release-id": "canonapp-1-2-3-ios", "api": ""},
			},
		},
		{
			name:      "one platform (android), everything derived",
			platforms: "android",
			want: map[string]map[string]string{
				"android": {"toolchain": "soroq-android-test", "release-id": "canonapp-1-2-3-android", "api": ""},
			},
		},
		{
			name:      "several platforms, everything derived",
			platforms: "android,ios",
			want: map[string]map[string]string{
				"android": {"toolchain": "soroq-android-test", "release-id": "canonapp-1-2-3-android", "api": ""},
				"ios":     {"toolchain": "soroq-ios-test", "release-id": "canonapp-1-2-3-ios", "api": ""},
			},
		},
		{
			name:      "several platforms, per-platform overrides",
			platforms: "ios,android",
			extra:     []string{"--release-id-ios", "mine-ios", "--toolchain-android", "soroq-android-mine", "--api", "http://127.0.0.1:1"},
			want: map[string]map[string]string{
				"android": {"toolchain": "soroq-android-mine", "release-id": "canonapp-1-2-3-android", "api": "http://127.0.0.1:1"},
				"ios":     {"toolchain": "soroq-ios-test", "release-id": "mine-ios", "api": "http://127.0.0.1:1"},
			},
		},
	}
	for verb, build := range laneArgs {
		for _, tc := range cases {
			t.Run(verb+"/"+tc.name, func(t *testing.T) {
				projectDir := passthroughProject(t)
				args := append([]string{"--platforms=" + tc.platforms, "--project-dir", projectDir}, tc.extra...)
				args = append(append(args, "--"), flutterFlags...)

				platforms, rest, err := parsePlatforms(args)
				if err != nil {
					t.Fatalf("parsePlatforms: %v", err)
				}
				if len(platforms) != len(tc.want) {
					t.Fatalf("platforms = %q, want %d of them", platforms, len(tc.want))
				}
				for _, platform := range platforms {
					got, err := build(platform, rest)
					if err != nil {
						t.Fatalf("%s lane args for %s: %v", verb, platform, err)
					}
					want := tc.want[platform]
					want["project-dir"] = projectDir
					assertLaneArgs(t, platform, got, flutterFlags, want)
				}
			})
		}
	}
}

// Without a passthrough nothing changes: the derived flags are simply appended, as before.
func TestPlatformsArgumentSplittingWithoutPassthroughIsUnchanged(t *testing.T) {
	projectDir := passthroughProject(t)
	got, err := releaseLaneArgs("android", []string{"--project-dir", projectDir, "--api", "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--project-dir", projectDir, "--api", "http://127.0.0.1:1",
		"--toolchain", "soroq-android-test", "--release-id", "canonapp-1-2-3-android"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lane args = %q, want %q", got, want)
	}
}

// A Flutter flag that happens to share a name with a Soroq flag is Flutter's: it neither satisfies the
// lane's own flag nor is it consumed as the platform list.
func TestFlutterPassthroughIsNeverReadAsSoroqFlags(t *testing.T) {
	projectDir := passthroughProject(t)
	flutterFlags := []string{"--platforms=web", "--release-id", "flutter-owned", "--toolchain-ios", "x"}
	args := append([]string{"--platforms", "ios", "--project-dir", projectDir, "--"}, flutterFlags...)
	platforms, rest, err := parsePlatforms(args)
	if err != nil || !reflect.DeepEqual(platforms, []string{"ios"}) {
		t.Fatalf("parsePlatforms = %q, %v; want [ios]", platforms, err)
	}
	got, err := releaseLaneArgs("ios", rest)
	if err != nil {
		t.Fatal(err)
	}
	assertLaneArgs(t, "ios", got, flutterFlags, map[string]string{
		"toolchain": "soroq-ios-test", "release-id": "canonapp-1-2-3-ios",
	})
}
