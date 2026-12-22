package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCodeFingerprints_ParseRenderCanonical(t *testing.T) {
	raw := "# soroq.code_fingerprints.v1\npackage:a/a.dart::B::m\t0123456789abcdef0123456789abcdef\npackage:a/a.dart::::f\tffffffffffffffffffffffffffffffff\n# written=2 unhashable=0\n"
	m, err := parseFreehandCodeFingerprints([]byte(raw))
	if err != nil || len(m) != 2 {
		t.Fatalf("parse: %v %v", m, err)
	}
	want := "# soroq.code_fingerprints.v1\npackage:a/a.dart::::f\tffffffffffffffffffffffffffffffff\npackage:a/a.dart::B::m\t0123456789abcdef0123456789abcdef\n"
	if got := string(renderFreehandCodeFingerprints(m)); got != want {
		t.Fatalf("render:\n%s\nwant:\n%s", got, want)
	}
	for name, bad := range map[string]string{
		"short hash": "x::y::z\tabc\n",
		"no tab":     "x::y::z 0123456789abcdef0123456789abcdef\n",
		"duplicate":  "x::y::z\t0123456789abcdef0123456789abcdef\nx::y::z\t0123456789abcdef0123456789abcdef\n",
		"upper hex":  "x::y::z\t0123456789ABCDEF0123456789abcdef\n",
	} {
		if _, err := parseFreehandCodeFingerprints([]byte(bad)); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
}

func TestCodeFingerprints_PruneOnlyWhatIsEqualOnBothSides(t *testing.T) {
	h := func(c string) string { return strings.Repeat(c, 32) }
	base := map[string]string{"L::::loop": h("a"), "L::Rect::area": h("b"), "L::Circle::area": h("c"), "L::Vec::plus": h("d")}
	cand := map[string]string{"L::::loop": h("a"), "L::Rect::area": h("b"), "L::Circle::area": h("e")}
	got := freehandSameMachineCode([]string{"L::::loop", "L::Rect::area", "L::Circle::area", "L::Vec::plus", "L::New::f"}, base, cand)
	if len(got) != 2 || !got["L::::loop"] || !got["L::Rect::area"] {
		t.Fatalf("pruned %v; want only the loop and Rect.area (Circle differs, Vec.plus unhashable on the candidate, New absent)", got)
	}
}

func TestCodeFingerprints_CandidateBuildDropsObfuscation(t *testing.T) {
	got := stripObfuscationArgs([]string{"--obfuscate", "--split-debug-info=build/sym", "--dart-define=A=1",
		"--extra-gen-snapshot-options=--save-obfuscation-map=x", "--flavor", "prod"})
	if strings.Join(got, " ") != "--dart-define=A=1 --flavor prod" {
		t.Fatalf("stripObfuscationArgs = %v", got)
	}
}

// VM2-01: a v1 fingerprint does not see the value of an unboxed constant, so an equal fingerprint proves
// nothing for a declaration whose numbers changed, nor for anything that absorbed it (inline or result
// edge, transitively). Everything else stays prunable.
func TestCodeFingerprints_NumbersTheFingerprintCannotSee(t *testing.T) {
	edges := depEdges(t,
		"inline\t1\tL::::total\tL::::tax",
		"result\t1\tL::::main\tL::::total",
		"inline\t1\tL::::other\tL::::fmt",
		"inline\t0\tL::::_private@1\tL::::tax",
	)
	changed := []map[string]any{
		{"manifestLine": "L::::tax", "numericConstantChanged": true},
		{"manifestLine": "L::::fmt"},
		{"manifestLine": "L::::total", "dependencyMapCaller": true},
		{"manifestLine": "L::::main", "dependencyMapCaller": true},
		{"manifestLine": "L::::other", "dependencyMapCaller": true},
	}
	blind := freehandFingerprintBlindIdentities(&FreehandDiffReport{NumericConstantScan: 1, Changed: changed}, edges)
	for _, id := range []string{"L::::tax", "L::::total", "L::::main"} {
		if !blind[id] {
			t.Fatalf("%s holds (a copy of) the changed number and must never be pruned by fingerprint: %v", id, blind)
		}
	}
	for _, id := range []string{"L::::fmt", "L::::other"} {
		if blind[id] {
			t.Fatalf("%s changed no number and absorbed none; it must stay prunable: %v", id, blind)
		}
	}
	// A diff from an analyzer that did not look for changed numbers: every source change counts, and so
	// does what absorbed it.
	blind = freehandFingerprintBlindIdentities(&FreehandDiffReport{Changed: changed}, edges)
	for _, id := range []string{"L::::tax", "L::::fmt", "L::::total", "L::::main", "L::::other"} {
		if !blind[id] {
			t.Fatalf("without the analyzer's scan %s must be kept: %v", id, blind)
		}
	}
}

// An engine that declares soroq_code_fingerprints_v2 hashes the values itself: nothing is exempt, and
// nothing is read to decide it. A v1 base keeps the exemption.
func TestCodeFingerprints_V2EngineNeedsNoExemption(t *testing.T) {
	rep := &FreehandDiffReport{NumericConstantScan: 1, Changed: []map[string]any{
		{"manifestLine": "L::::tax", "numericConstantChanged": true}}}
	base := func(caps ...string) *FreehandBaselineMeta {
		c := legacyDefaultRedirectCapabilities("rev", "test")
		c.IdentityCapabilities = caps
		return &FreehandBaselineMeta{EngineRev: "rev", RedirectCapabilities: c}
	}
	missing := filepath.Join(t.TempDir(), "no-such-release")
	blind, err := freehandFingerprintBlindForBase(missing, base(freehandCodeFingerprintsCapability, freehandCodeFingerprintsV2Capability), rep)
	if err != nil || len(blind) != 0 {
		t.Fatalf("a v2 base exempts nothing: %v %v", blind, err)
	}
	blind, err = freehandFingerprintBlindForBase(missing, base(freehandCodeFingerprintsCapability), rep)
	if err != nil || !blind["L::::tax"] {
		t.Fatalf("a v1 base keeps the changed number redirected: %v %v", blind, err)
	}
	if !freehandKnownIdentityCapabilities[freehandCodeFingerprintsV2Capability] {
		t.Fatal("soroq_code_fingerprints_v2 must be a known capability, or a base declaring it is refused")
	}
}
