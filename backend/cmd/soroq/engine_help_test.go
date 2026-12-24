package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `soroq patch ios --engine --help` built a patch, and `soroq release ios --engine --build --help` a release: the
// engine commands read their flags by name and never looked for this one.
func TestTheEngineCommandsAnswerHelp(t *testing.T) {
	dir := t.TempDir()
	for name, run := range map[string]func() error{
		"patch":               func() error { return runPatch([]string{"ios", "--engine", "--project-dir", dir, "--help"}) },
		"patch -h":            func() error { return runPatch([]string{"ios", "--engine", "-h", "--", "--no-codesign"}) },
		"patch by platform":   func() error { return runPatchIOSEngineScaffolded([]string{"--help"}) },
		"release":             func() error { return runRelease([]string{"ios", "--engine", "--build", "--help"}) },
		"release by platform": func() error { return runReleaseIOSEngineBuild([]string{"--project-dir", dir, "--help"}) },
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			out := captureStdout(t, func() { err = run() })
			if err != nil {
				t.Fatalf("help failed: %v", err)
			}
			want := "soroq " + strings.Fields(name)[0] + " ios --engine"
			if !strings.Contains(out, want) {
				t.Errorf("the help does not show %q:\n%s", want, out)
			}
			if left, _ := os.ReadDir(dir); len(left) > 0 {
				t.Errorf("asking for help wrote %s", filepath.Join(dir, left[0].Name()))
			}
		})
	}
	if asksForHelp([]string{"--engine", "--", "--help"}) {
		t.Error("a help flag after -- is Flutter's")
	}
}
