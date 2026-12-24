package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Writes the translated files of a real obfuscated base: SOROQ_TEST_OBF_BASE=<release dir> SOROQ_TEST_OBF_OUT=<dir>.
func TestTranslateRealObfuscatedBase(t *testing.T) {
	base, out := os.Getenv("SOROQ_TEST_OBF_BASE"), os.Getenv("SOROQ_TEST_OBF_OUT")
	if base == "" || out == "" {
		t.Skip("no obfuscated base given")
	}
	names, err := loadFreehandSourceNames(filepath.Join(base, freehandBaseObfuscationMapFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{freehandDependencyMapFile, freehandCodeFingerprintsFile, freehandFieldLayoutFile, freehandCallGraphFile} {
		raw, err := os.ReadFile(filepath.Join(base, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, f), names.table(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(base, freehandObjectGraphName))
	if err != nil {
		t.Fatal(err)
	}
	graph := filepath.Join(out, freehandObjectGraphName)
	if err := os.WriteFile(graph, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := names.objectGraph(graph); err != nil {
		t.Fatal(err)
	}
}
