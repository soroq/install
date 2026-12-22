package releasegate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hex64(c string) string { return strings.Repeat(c, 64) }

// goodReceipt has the shape scripts/release_gate.sh writes (scripts/test_release_gate.sh feeds real ones
// through `soroqctl release-gate verify`).
func goodReceipt() Receipt {
	r := Receipt{
		Schema: Schema, CandidateID: "3.50.3-r77", Timestamp: "2026-12-21T12:00:00Z", Result: "pass",
		Toolchains: []Archive{
			{ID: "soroq-ios-r77", Platform: "ios", ArchiveSHA256: hex64("1")},
			{ID: "soroq-android-r77", Platform: "android", ArchiveSHA256: hex64("2")},
		},
		Frontend: Archive{ID: "fe-r77", ArchiveSHA256: hex64("3")},
		Waivers:  []Waiver{},
	}
	for _, g := range AutomatedGates {
		r.Gates = append(r.Gates, Gate{Name: g, Kind: "automated", Result: "pass", Evidence: "/e/" + g + ".log", CheckedAt: r.Timestamp})
	}
	for _, g := range EvidenceGates {
		r.Gates = append(r.Gates, Gate{Name: g, Kind: "evidence", Result: "pass", Evidence: "/ev/" + g, CheckedAt: r.Timestamp, EvidenceSHA256: hex64("e")})
	}
	return r
}

func gate(r *Receipt, name string) *Gate {
	for i := range r.Gates {
		if r.Gates[i].Name == name {
			return &r.Gates[i]
		}
	}
	panic(name)
}

func TestValidate(t *testing.T) {
	if err := goodReceipt().Validate(); err != nil {
		t.Fatalf("good receipt: %v", err)
	}
	waived := goodReceipt()
	g := gate(&waived, "shorebird-4645-sample")
	g.Result, g.EvidenceSHA256, g.Evidence, g.WaiverReason = "waived", "", "", "sample unavailable; owner accepted"
	waived.Waivers = []Waiver{{Gate: g.Name, Reason: g.WaiverReason}}
	if err := waived.Validate(); err != nil {
		t.Fatalf("waived evidence gate with a reason: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(r *Receipt)
		want   string
	}{
		{"schema", func(r *Receipt) { r.Schema = "x" }, "schema"},
		{"top-level fail", func(r *Receipt) { r.Result = "fail" }, `result is "fail"`},
		{"timestamp", func(r *Receipt) { r.Timestamp = "2026-12-21" }, "RFC 3339"},
		{"no toolchain", func(r *Receipt) { r.Toolchains = nil }, "no toolchain"},
		{"bad sha", func(r *Receipt) { r.Frontend.ArchiveSHA256 = strings.ToUpper(hex64("a")) }, "archive_sha256"},
		{"automated gate failed but result says pass", func(r *Receipt) { gate(r, "host-suite").Result = "fail" }, "host-suite"},
		{"automated gate waived", func(r *Receipt) {
			g := gate(r, "developer-hook-scan")
			g.Result, g.WaiverReason = "waived", "please"
			r.Waivers = []Waiver{{Gate: g.Name, Reason: "please"}}
		}, "developer-hook-scan"},
		{"evidence gate missing", func(r *Receipt) { gate(r, "ios-lifecycle").Result = "missing" }, `"missing"`},
		{"evidence gate unpinned", func(r *Receipt) { gate(r, "perf-vs-stock").EvidenceSHA256 = "" }, "pinned"},
		{"waiver without reason", func(r *Receipt) {
			g := gate(r, "perf-vs-stock")
			g.Result = "waived"
			r.Waivers = []Waiver{{Gate: g.Name}}
		}, "without a reason"},
		{"waived gate not listed", func(r *Receipt) {
			g := gate(r, "perf-vs-stock")
			g.Result, g.WaiverReason = "waived", "a reason that is long"
		}, "waivers list"},
		{"gate absent", func(r *Receipt) { r.Gates = r.Gates[1:] }, "absent"},
		{"gate twice", func(r *Receipt) { r.Gates = append(r.Gates, r.Gates[0]) }, "twice"},
		{"unknown gate", func(r *Receipt) { r.Gates = append(r.Gates, Gate{Name: "vibes", Kind: "evidence", Result: "pass"}) }, "unknown gate"},
	} {
		r := goodReceipt()
		tc.mutate(&r)
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestDecodeIsStrict(t *testing.T) {
	raw, _ := json.Marshal(goodReceipt())
	if _, err := Decode(raw); err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(append(append([]byte{}, raw[:len(raw)-1]...), []byte(`,"extra":1}`)...)); err == nil {
		t.Error("an unknown field must be refused")
	}
	if _, err := Decode(append(append([]byte{}, raw...), []byte(`{}`)...)); err == nil {
		t.Error("trailing data must be refused")
	}
}

func writeReceipt(t *testing.T, dir, name string, r Receipt) {
	t.Helper()
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRequire(t *testing.T) {
	dir := t.TempDir()
	writeReceipt(t, dir, "3.50.3-r77.json", goodReceipt())
	ios := Pair{Where: "v2 ios entry 0", FrontendID: "fe-r77", FrontendSHA256: hex64("3"), ToolchainID: "soroq-ios-r77", ToolchainSHA256: hex64("1")}
	android := Pair{Where: "v2 android entry 0", FrontendID: "fe-r77", FrontendSHA256: hex64("3"), ToolchainID: "soroq-android-r77", ToolchainSHA256: hex64("2")}

	m, err := Require(dir, []Pair{ios, android})
	if err != nil || len(m) != 2 || filepath.Base(m[0].Path) != "3.50.3-r77.json" {
		t.Fatalf("covered pairs: %v %+v", err, m)
	}

	other := ios
	other.ToolchainSHA256 = hex64("9")
	_, err = Require(dir, []Pair{android, other})
	if err == nil || !strings.Contains(err.Error(), "v2 ios entry 0") || !strings.Contains(err.Error(), "judged other bytes") ||
		strings.Contains(err.Error(), "v2 android entry 0") {
		t.Fatalf("a different toolchain sha256 must be refused and explained, only for that entry: %v", err)
	}

	// A toolchain from one receipt and a frontend from another do not make a pair.
	split := t.TempDir()
	a := goodReceipt()
	a.Frontend = Archive{ID: "fe-other", ArchiveSHA256: hex64("4")}
	writeReceipt(t, split, "a.json", a)
	b := goodReceipt()
	b.Toolchains = []Archive{{ID: "soroq-other", ArchiveSHA256: hex64("5")}}
	writeReceipt(t, split, "b.json", b)
	if _, err := Require(split, []Pair{ios}); err == nil {
		t.Fatal("a pair covered only by two different receipts must be refused")
	}

	// A failing receipt for the exact bytes covers nothing, and says why.
	failing := t.TempDir()
	f := goodReceipt()
	f.Result = "fail"
	gate(&f, "host-suite").Result = "fail"
	writeReceipt(t, failing, "r77.json", f)
	if _, err := Require(failing, []Pair{ios}); err == nil || !strings.Contains(err.Error(), "does not count") {
		t.Fatalf("a failing receipt must not cover: %v", err)
	}

	// An empty manifest sha256 never matches.
	noSHA := ios
	noSHA.ToolchainSHA256 = ""
	if _, err := Require(dir, []Pair{noSHA}); err == nil || !strings.Contains(err.Error(), "<none in its manifest>") {
		t.Fatalf("a pair without a sha256 must be refused: %v", err)
	}
	if _, err := Require(filepath.Join(dir, "absent"), []Pair{ios}); err == nil {
		t.Fatal("a missing receipts directory must be refused")
	}
	if _, err := Require(dir, nil); err == nil {
		t.Fatal("no pairs must be refused")
	}
}

func TestResolveDir(t *testing.T) {
	root := t.TempDir()
	receipts := filepath.Join(root, DefaultReceiptsDir)
	if err := os.MkdirAll(receipts, 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "backend", "cmd")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	t.Setenv(EnvReceiptsDir, "")
	got, err := ResolveDir("")
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(receipts); func() string { g, _ := filepath.EvalSymlinks(got); return g }() != want {
		t.Errorf("walk-up: got %s, want %s", got, receipts)
	}
	t.Setenv(EnvReceiptsDir, "/env/dir")
	if got, _ := ResolveDir(""); got != "/env/dir" {
		t.Errorf("env: got %s", got)
	}
	if got, _ := ResolveDir("/flag/dir"); got != "/flag/dir" {
		t.Errorf("flag: got %s", got)
	}
	t.Setenv(EnvReceiptsDir, "")
	t.Chdir(t.TempDir())
	if _, err := ResolveDir(""); err == nil {
		t.Error("no receipts directory anywhere must be an error")
	}
}

func TestCheckBypassReason(t *testing.T) {
	if err := CheckBypassReason("   x  "); err == nil {
		t.Error("a blank-ish reason must be refused")
	}
	if err := CheckBypassReason("emergency fix for the 12-22 outage, owner approved"); err != nil {
		t.Error(err)
	}
}
