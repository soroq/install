package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every id the CLI mints must be one the control plane accepts for a new release or patch.
func TestGeneratedIDsAlwaysSatisfyTheServerRule(t *testing.T) {
	appIDs := []string{
		"com.example.app",
		"com.exämple.app",
		"com.例え.アプリ",
		"日本語",
		"😀",
		"com.example.my app",
		"_leading.underscore",
		strings.Repeat("a", 200),
		strings.Repeat("é", 200),
		"",
	}
	now := time.Unix(1797800000, 0)
	for _, appID := range appIDs {
		ids := map[string]string{
			"android release":          defaultAndroidReleaseID(appID, "1.2.3+45", "arm64", ""),
			"flavored android release": defaultAndroidReleaseID(appID, "1.2.3+45", "arm64", "Prodüction"),
			"ios config release":       defaultReleaseID(appID, "1.2.3+45", "ios-arm64"),
			"patch":                    defaultPatchIDAt(appID, "stable", now),
			"platforms release":        generatedID(appID+"-1-2-3-ios", appID+"-1-2-3-ios"),
		}
		for kind, id := range ids {
			if !serverIDPattern.MatchString(id) {
				t.Errorf("%s id %q for app id %q is outside the server rule %s", kind, id, appID, serverIDRule)
			}
		}
	}
}

// Ids for plain ASCII projects are exactly what CLI v0.16.0 generated, so nothing already registered
// is renamed.
func TestGeneratedIDsForASCIIProjectsAreUnchanged(t *testing.T) {
	if got, want := defaultReleaseID("com.example.app", "1.2.3+45", "arm64"), "com-example-app-1-2-3-45-arm64"; got != want {
		t.Fatalf("defaultReleaseID = %q, want %q", got, want)
	}
	if got, want := defaultAndroidReleaseID("com.example.app", "1.2.3+45", "arm64", "Prod"), "com-example-app-1-2-3-45-prod-arm64"; got != want {
		t.Fatalf("defaultAndroidReleaseID = %q, want %q", got, want)
	}
	if got, want := defaultPatchIDAt("com.example.app", "stable", time.Unix(1797800000, 0)), "com-example-app-stable-patch-1797800000"; got != want {
		t.Fatalf("defaultPatchIDAt = %q, want %q", got, want)
	}
	dir := projectWithIdentity(t, "dev.soroq.canonapp", "1.0.0+1")
	out, err := withDerivedFlags("ios", dir, pinnedToolchain())
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := flagValue(out, "release-id"); id != "canonapp-1-0-0-ios" {
		t.Fatalf("derived release id = %q, want canonapp-1-0-0-ios", id)
	}
}

// Names that differ only in the characters the rule does not allow must not collapse into one id, and
// the same name must always give the same id.
func TestGeneratedIDsStayDistinctAndDeterministic(t *testing.T) {
	names := []string{"com.exämple.app", "com.exömple.app", "com.ex😀mple.app", "com.ex🎉mple.app", "com.ex-mple.app", "ä", "ö", "😀", "🎉"}
	seen := map[string]string{}
	for _, name := range names {
		id := defaultReleaseID(name, "1.0.0", "arm64")
		if again := defaultReleaseID(name, "1.0.0", "arm64"); again != id {
			t.Fatalf("id for %q is not deterministic: %q then %q", name, id, again)
		}
		if other, dup := seen[id]; dup {
			t.Fatalf("%q and %q both got the id %q", name, other, id)
		}
		seen[id] = name
	}
	long := strings.Repeat("a", 150)
	if a, b := defaultReleaseID(long+"x", "1.0.0", "arm64"), defaultReleaseID(long+"y", "1.0.0", "arm64"); a == b || len(a) > 128 {
		t.Fatalf("over-long names must be shortened without colliding: %q (%d) vs %q", a, len(a), b)
	}
}

func TestUserSuppliedNewIDsAreCheckedAgainstTheRuleAndTheMessageShowsIt(t *testing.T) {
	for _, good := range []string{"a", "My.release_1-2", "1.0.0", strings.Repeat("a", 128)} {
		if err := validateNewID("release-id", good); err != nil {
			t.Errorf("validateNewID(%q) = %v, want accepted", good, err)
		}
	}
	for _, bad := range []string{"-leading", ".leading", "with space", "slash/id", "exämple", strings.Repeat("a", 129)} {
		err := validateNewID("patch-id", bad)
		if err == nil {
			t.Errorf("validateNewID(%q) accepted an id the server refuses", bad)
			continue
		}
		for _, want := range []string{serverIDRule, "--patch-id", "Nothing has been built"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal for %q is missing %q:\n%v", bad, want, err)
			}
		}
	}
}

// Through the commands: a bad --release-id / --patch-id is refused before the project is even
// inspected, so before any build.
func TestCommandsRefuseABadIDBeforeAnyBuild(t *testing.T) {
	emptyDir := t.TempDir() // not a Flutter project: reaching the build would fail differently
	commands := map[string]func() error{
		"release android --release-id": func() error {
			return runReleaseAndroid([]string{"--project-dir", emptyDir, "--release-id", "bad id"})
		},
		"release ios --release-id": func() error {
			return runReleaseIOS([]string{"--project-dir", emptyDir, "--release-id", "bad id"})
		},
		"release ios --engine --build --release-id": func() error {
			return runReleaseIOSEngineBuild([]string{"--project-dir", emptyDir, "--toolchain", "soroq-ios-test", "--release-id", "bad id"})
		},
		"patch android --patch-id": func() error {
			return runPatchAndroid([]string{"--project-dir", emptyDir, "--patch-id", "bad id"})
		},
		"patch ios --patch-id": func() error {
			return runPatchIOS([]string{"--project-dir", emptyDir, "--config-file", "c.json", "--patch-id", "bad id"})
		},
		"patch config --patch-id": func() error {
			return runPatchConfig([]string{"--project-dir", emptyDir, "--config-file", "c.json", "--release-id", "r1", "--patch-id", "bad id"})
		},
	}
	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			var err error
			captureStdoutStderr(t, func() { err = run() })
			if err == nil || !strings.Contains(err.Error(), serverIDRule) {
				t.Fatalf("want a refusal that shows the rule, got: %v", err)
			}
		})
	}
}

// A release registered before the rule keeps its id: re-running the release under the recorded id is
// not refused, and the --platforms path keeps deriving the recorded spelling so the patch finds it.
func TestReleaseIDsRecordedBeforeTheRuleAreStillFound(t *testing.T) {
	dir := projectWithIdentity(t, "dev.soroq.exämple", "1.0.0+1")
	legacy := "exämple-1-0-0-ios"
	if got := deriveReleaseIDForPlatform(dir, "ios"); got != legacy {
		t.Fatalf("composed id = %q, want the v0.16.0 spelling %q", got, legacy)
	}

	// No record: a NEW release gets an id inside the rule.
	out, err := withDerivedFlags("ios", dir, pinnedToolchain())
	if err != nil {
		t.Fatal(err)
	}
	fresh, _ := flagValue(out, "release-id")
	if fresh == legacy || !serverIDPattern.MatchString(fresh) {
		t.Fatalf("a new release must get an id inside the rule, got %q", fresh)
	}
	if err := validateNewReleaseID(dir, "ios", legacy); err == nil {
		t.Fatal("an unrecorded id outside the rule must be refused as a new release id")
	}

	// The release was registered by an older CLI under the legacy spelling.
	if err := os.MkdirAll(filepath.Join(dir, ".soroq"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, projectStatePath(dir),
		`{"schema_version":1,"last_ios_release":{"api_base":"http://127.0.0.1:1","app_id":"dev.soroq.exämple","channel":"stable","release_id":"`+legacy+`"}}`)
	out, err = withDerivedFlags("ios", dir, pinnedToolchain())
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := flagValue(out, "release-id"); id != legacy {
		t.Fatalf("the recorded release must still be found under %q, derived %q", legacy, id)
	}
	if err := validateNewReleaseID(dir, "ios", legacy); err != nil {
		t.Fatalf("the recorded release id must not be refused: %v", err)
	}
	// Another platform has no such record and gets a safe id.
	out, err = withDerivedFlags("android", dir, pinnedToolchain())
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := flagValue(out, "release-id"); !serverIDPattern.MatchString(id) {
		t.Fatalf("android id %q is outside the rule", id)
	}
}
