package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func TestDartModeDefinesFollowTheAppBuild(t *testing.T) {
	for mode, want := range map[string]string{
		"release": "-Ddart.vm.profile=false -Ddart.vm.product=true",
		"profile": "-Ddart.vm.profile=true -Ddart.vm.product=false",
	} {
		got, err := dartModeDefines(mode)
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s: %v %v", mode, got, err)
		}
	}
	if _, err := dartModeDefines("debug"); err == nil {
		t.Error("an unknown mode must be refused, not guessed")
	}
}

func TestPassthroughDartDefinesReadsEveryFlutterSpelling(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "one.json"),
		`{"URL":"https://a/?x=1","N":3,"D":1.50,"BIG":1e21,"SMALL":0.0000001,"T":true,"NIL":null,"L":[1,"a"],"M":{"k":2.0},"SAME":"first"}`)
	writeFile(t, filepath.Join(dir, "two.env"),
		"# a comment\n\nSAME=second # why\nQUOTED=\"a # b\"\nSINGLE='x y'\nBACK=`z`\nEMPTY=\nSPACED=a b\r\n")
	got, named, err := passthroughDartDefines(dir, []string{"--no-codesign", "--dart-define=A=1", "--dart-define", "B=2=3",
		"-DC=4", "-D", "E=5", "--dart-define=", "--dart-define-from-file=one.json", "--dart-define-from-file", "two.env", "--obfuscate"})
	if err != nil || !named {
		t.Fatalf("named=%v err=%v", named, err)
	}
	want := []string{"URL=https://a/?x=1", "N=3", "D=1.5", "BIG=1e+21", "SMALL=1e-7", "T=true", "NIL=null", "L=[1, a]", "M={k: 2.0}",
		"SAME=second", "QUOTED=a # b", "SINGLE=x y", "BACK=z", "EMPTY=", "SPACED=a b", "A=1", "B=2=3", "C=4", "E=5"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("defines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got, named, err := passthroughDartDefines(dir, []string{"--no-codesign"}); err != nil || named || len(got) != 0 {
		t.Fatalf("no defines: %v %v %v", got, named, err)
	}
	for _, bad := range []string{"missing.json", "bad.env"} {
		writeFile(t, filepath.Join(dir, "bad.env"), "not a define\n")
		if _, _, err := passthroughDartDefines(dir, []string{"--dart-define-from-file=" + bad}); err == nil {
			t.Errorf("%s must be an error", bad)
		}
	}
}

func TestDartDefineFileInUTF16(t *testing.T) {
	raw := []byte{0xFF, 0xFE}
	for _, u := range utf16.Encode([]rune(`{"NAME":"é"}`)) {
		raw = append(raw, byte(u), byte(u>>8))
	}
	got, err := parseDartDefineFile(raw)
	if err != nil || len(got) != 1 || got[0] != [2]string{"NAME", "é"} {
		t.Fatalf("%v %v", got, err)
	}
}

// writeFlutterBuildRecord leaves what `flutter build ios` leaves of its defines.
func writeFlutterBuildRecord(t *testing.T, dir string, defines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "ios", "Flutter"), 0o755); err != nil {
		t.Fatal(err)
	}
	var enc []string
	for _, d := range defines {
		enc = append(enc, base64.StdEncoding.EncodeToString([]byte(d)))
	}
	writeFile(t, filepath.Join(dir, "ios", "Flutter", "Generated.xcconfig"),
		"FLUTTER_TARGET=lib/main.dart\nDART_DEFINES="+strings.Join(enc, ",")+"\nTREE_SHAKE_ICONS=true\n")
	writeFile(t, filepath.Join(dir, "ios", "Flutter", "flutter_export_environment.sh"), "#!/bin/sh\n")
}

func TestReleaseRecordsTheDefinesFlutterCompiled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".soroq", "toolchains", "tc", "ios"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".soroq", "toolchains", "tc", "ios", "engine.json"), `{"build_mode":"release","tier":"production"}`)
	dir := t.TempDir()
	start := time.Now()
	writeFlutterBuildRecord(t, dir, "API=https://x", "FLUTTER_BUILD_NAME=1.2.3", "FLUTTER_VERSION=3.50.3")
	// Flutter leaves an unchanged Generated.xcconfig as it is: its age says nothing.
	old := start.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "ios", "Flutter", "Generated.xcconfig"), old, old); err != nil {
		t.Fatal(err)
	}
	app, err := freehandBuiltApp(dir, "tc", []string{"--flavor", "prod"}, start)
	if err != nil {
		t.Fatal(err)
	}
	if app.dartMode != "release" || app.flavor != "prod" ||
		strings.Join(app.dartDefines, ";") != "API=https://x;FLUTTER_BUILD_NAME=1.2.3;FLUTTER_VERSION=3.50.3;FLUTTER_APP_FLAVOR=prod" {
		t.Fatalf("%+v", app)
	}
	// Without a record of this build, the arguments.
	app, err = freehandBuiltApp(dir, "tc", []string{"--dart-define=API=y"}, start.Add(time.Hour))
	if err != nil || strings.Join(app.dartDefines, ";") != "API=y" {
		t.Fatalf("%+v %v", app, err)
	}
}

func TestPatchDartDefines(t *testing.T) {
	base := FreehandSourceKernelRecipe{BuildMode: "release",
		DartDefines: []string{"API=https://prod", "KEY=s3cret", "FLUTTER_BUILD_NAME=1.0.0", "FLUTTER_APP_FLAVOR=prod"}}
	t.Run("none given: the release's", func(t *testing.T) {
		defines, args, note, err := patchDartDefines(t.TempDir(), base, []string{"--no-codesign"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(defines, ";") != strings.Join(base.DartDefines, ";") {
			t.Fatalf("defines %v", defines)
		}
		if strings.Join(args, " ") != "--no-codesign --dart-define=API=https://prod --dart-define=KEY=s3cret" {
			t.Fatalf("the candidate build must be given the developer's defines and not Flutter's own: %v", args)
		}
		if !strings.Contains(note, "API, KEY") || strings.Contains(note, "s3cret") {
			t.Fatalf("note %q", note)
		}
	})
	t.Run("the same", func(t *testing.T) {
		_, args, note, err := patchDartDefines(t.TempDir(), base, []string{"--dart-define=KEY=s3cret", "--dart-define=API=https://prod"})
		if err != nil || note != "" || len(args) != 2 {
			t.Fatalf("%v %q %v", args, note, err)
		}
	})
	t.Run("changed: the patch's", func(t *testing.T) {
		defines, _, note, err := patchDartDefines(t.TempDir(), base, []string{"--dart-define=API=https://new"})
		if err != nil || strings.Join(defines, ";") != "API=https://new;FLUTTER_BUILD_NAME=1.0.0;FLUTTER_APP_FLAVOR=prod" {
			t.Fatalf("%v %v", defines, err)
		}
		if !strings.HasSuffix(note, ": API, KEY") || strings.Contains(note, "s3cret") || strings.Contains(note, "https") {
			t.Fatalf("note %q", note)
		}
	})
	t.Run("a base of an older CLI names none", func(t *testing.T) {
		old := FreehandSourceKernelRecipe{BuildMode: "profile", DartDefines: []string{"FLUTTER_APP_FLAVOR=prod"}}
		defines, _, note, err := patchDartDefines(t.TempDir(), old, []string{"--dart-define=API=x"})
		if err != nil || note != "" || strings.Join(defines, ";") != "API=x;FLUTTER_APP_FLAVOR=prod" {
			t.Fatalf("%v %q %v", defines, note, err)
		}
	})
}

func TestAssertBuiltWithDartDefines(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	if err := assertBuiltWithDartDefines(dir, start, []string{"A=1"}); err != nil {
		t.Fatalf("no build ran: %v", err)
	}
	writeFlutterBuildRecord(t, dir, "A=1", "FLUTTER_BUILD_NUMBER=9")
	if err := assertBuiltWithDartDefines(dir, start, []string{"A=1", "FLUTTER_BUILD_NUMBER=8"}); err != nil {
		t.Fatalf("Flutter's own are the release's: %v", err)
	}
	err := assertBuiltWithDartDefines(dir, start, []string{"A=hidden"})
	if err == nil || !strings.HasSuffix(err.Error(), ": A") || strings.Contains(err.Error(), "hidden") {
		t.Fatalf("%v", err)
	}
}

func TestAndroidPatchIsBuiltWithItsReleasesDartDefines(t *testing.T) {
	dir := newFlavorReleaseProject(t)
	plane := newFakeReleasePlane(t)
	aab := filepath.Join(dir, "build", "app", "outputs", "bundle", "release", "app-release.aab")
	stubAndroidReleaseBuild(t, func([]string) error {
		writeFlavorTestArtifact(t, aab, "runtime-a")
		return nil
	})
	if err := runReleaseAndroid([]string{"--project-dir", dir, "--api", plane.server.URL, "--arch", "arm64-v8a", "--",
		"--dart-define=API=https://prod", "--dart-define", "KEY=s3cret"}); err != nil {
		t.Fatal(err)
	}
	id := plane.registered[0].ID
	st, err := os.Stat(filepath.Join(dir, ".soroq", "releases", id, androidDartDefinesFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the record must be private: %v %v", st, err)
	}
	built := func(extra ...string) string {
		t.Helper()
		var got []string
		prev := androidPatchBuildFn
		androidPatchBuildFn = func(_, _, _ string, args []string) error { got = args; return os.ErrInvalid } // (the build is all this looks at)
		defer func() { androidPatchBuildFn = prev }()
		if err := runPatchAndroid(append([]string{"--project-dir", dir, "--api", plane.server.URL, "--release-id", id}, extra...)); err == nil || got == nil {
			t.Fatalf("the candidate build did not run: %v", err)
		}
		return strings.Join(got, " ")
	}
	if got := built(); !strings.HasSuffix(got, "--dart-define=API=https://prod --dart-define=KEY=s3cret") {
		t.Fatalf("a patch that names no defines: %s", got)
	}
	if got := built("--", "--dart-define=API=https://new"); !strings.Contains(got, "--dart-define=API=https://new") || strings.Contains(got, "s3cret") {
		t.Fatalf("a patch that names its own: %s", got)
	}
}
