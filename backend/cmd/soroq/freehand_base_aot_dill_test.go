package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The analyzer's --base-aot-dill decides whether a torn-off private function may be delivered (it is refused only
// where the base's compiled code kept a fact about the tear-off). Only the exact kernel the baseline recorded may
// be handed over; anything else keeps the conservative refusal.
func TestBaseAOTDillForDiff_OnlyTheRecordedKernel(t *testing.T) {
	relDir := t.TempDir()
	p := filepath.Join(relDir, "app.dill")
	if err := os.WriteFile(p, []byte("aot kernel bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := sha256OfPath(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{AppDillSHA256: sum}, relDir); got != p {
		t.Fatalf("recorded kernel: got %q, want %q", got, p)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{AppDillSHA256: strings.ToUpper(sum)}, relDir); got != p {
		t.Fatalf("recorded kernel (upper-case digest): got %q, want %q", got, p)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{AppDillSHA256: strings.Repeat("0", 64)}, relDir); got != "" {
		t.Fatalf("kernel that is not the recorded one must not be used, got %q", got)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{}, relDir); got != "" {
		t.Fatalf("baseline without a recorded app.dill digest must not use it, got %q", got)
	}
	if got := freehandBaseAOTDillForDiff(nil, relDir); got != "" {
		t.Fatalf("no baseline: got %q", got)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{AppDillSHA256: sum}, t.TempDir()); got != "" {
		t.Fatalf("missing app.dill: got %q", got)
	}
	linkDir := t.TempDir()
	if err := os.Symlink(p, filepath.Join(linkDir, "app.dill")); err != nil {
		t.Fatal(err)
	}
	if got := freehandBaseAOTDillForDiff(&FreehandBaselineMeta{AppDillSHA256: sum}, linkDir); got != "" {
		t.Fatalf("a symlinked app.dill must not be used, got %q", got)
	}
}

// The diff stage hands the base's AOT kernel to the analyzer exactly when one is given.
func TestAnalyzerDiff_PassesBaseAOTDillOnlyWhenGiven(t *testing.T) {
	root := t.TempDir()
	argsLog := filepath.Join(root, "args.txt")
	dart := filepath.Join(root, "bin", "cache", "dart-sdk", "bin", "dart")
	if err := os.MkdirAll(filepath.Dir(dart), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stand-in dart: record the arguments and write an empty, supported report into --out.
	script := `#!/bin/sh
echo "$@" >> ` + argsLog + `
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--out" ]; then out="$a"; fi
  prev="$a"
done
printf '{"supported":true,"blockers":[]}' > "$out/freehand_diff.json"
`
	if err := os.WriteFile(dart, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	analyzer := filepath.Join(root, "analyzer.dill")
	inputs := map[string]string{}
	for _, n := range []string{"source_app.dill", "cand.dill", "package_config.json", "app.dill"} {
		inputs[n] = filepath.Join(root, n)
		if err := os.WriteFile(inputs[n], []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(analyzer, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOROQ_FREEHAND_PATCH_ANALYZER", analyzer)
	run := func(base string) string {
		_ = os.Remove(argsLog)
		if _, err := runFreehandAnalyzerDiffOverDependencyMap(root, inputs["source_app.dill"], inputs["cand.dill"],
			inputs["package_config.json"], t.TempDir(), "", "", base); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := run(inputs["app.dill"]); !strings.Contains(got, "--base-aot-dill "+inputs["app.dill"]) {
		t.Fatalf("base AOT kernel not passed: %s", got)
	}
	if got := run(inputs["app.dill"]); strings.Contains(got, "--r12-follows") {
		t.Fatalf("a base without a call graph gets no R12 plan, but the diff was told of one: %s", got)
	}
	defer resetFreehandR12()
	freehandR12.CallGraphPath = "callgraph.tsv"
	if got := run(inputs["app.dill"]); !strings.Contains(got, "--r12-follows") {
		t.Fatalf("the diff was not told that the R12 plan follows: %s", got)
	}
	if got := run(""); strings.Contains(got, "--base-aot-dill") {
		t.Fatalf("no base AOT kernel, but the flag was passed: %s", got)
	}
}
