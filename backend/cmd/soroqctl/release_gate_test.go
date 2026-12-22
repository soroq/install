package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A receipt in the exact shape scripts/release_gate.sh writes.
const testReceipt = `{
  "schema": "soroq.release_gate_receipt.v1", "candidate_id": "t-r77", "timestamp": "2026-12-21T12:00:00Z",
  "result": "pass", "repo_commit": "",
  "toolchains": [{"id": "soroq-ios-t", "platform": "ios", "archive_sha256": "` + "1111111111111111111111111111111111111111111111111111111111111111" + `", "archive_bytes": 1, "manifest": "/m"}],
  "frontend": {"id": "fe-t", "archive_sha256": "` + "2222222222222222222222222222222222222222222222222222222222222222" + `", "archive_bytes": 1, "manifest": "/f"},
  "gates": [
    {"name": "developer-hook-scan", "kind": "automated", "result": "pass", "evidence": "/l", "checked_at": "2026-12-21T12:00:00Z", "detail": ""},
    {"name": "frontend-sdk-identity", "kind": "automated", "result": "pass", "evidence": "/l", "checked_at": "2026-12-21T12:00:00Z", "detail": ""},
    {"name": "host-suite", "kind": "automated", "result": "pass", "evidence": "/l", "checked_at": "2026-12-21T12:00:00Z", "detail": ""},
    {"name": "catalog-download", "kind": "automated", "result": "pass", "evidence": "/l", "checked_at": "2026-12-21T12:00:00Z", "detail": ""},
    {"name": "ios-lifecycle", "kind": "evidence", "result": "pass", "evidence": "/e", "checked_at": "2026-12-21T12:00:00Z", "detail": "", "evidence_sha256": "` + "3333333333333333333333333333333333333333333333333333333333333333" + `"},
    {"name": "android-lifecycle", "kind": "evidence", "result": "pass", "evidence": "/e", "checked_at": "2026-12-21T12:00:00Z", "detail": "", "evidence_sha256": "` + "3333333333333333333333333333333333333333333333333333333333333333" + `"},
    {"name": "perf-vs-stock", "kind": "evidence", "result": "pass", "evidence": "/e", "checked_at": "2026-12-21T12:00:00Z", "detail": "", "evidence_sha256": "` + "3333333333333333333333333333333333333333333333333333333333333333" + `"},
    {"name": "shorebird-4645-sample", "kind": "evidence", "result": "waived", "evidence": "", "checked_at": "2026-12-21T12:00:00Z", "detail": "WAIVED", "waiver_reason": "sample unavailable"}
  ],
  "waivers": [{"gate": "shorebird-4645-sample", "reason": "sample unavailable"}]
}`

func TestReleaseGateVerify(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t-r77.json")
	if err := os.WriteFile(path, []byte(testReceipt), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runReleaseGate([]string{"verify", "--receipt", path}, &out); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !strings.Contains(out.String(), "PASSING") || !strings.Contains(out.String(), "WAIVED gate shorebird-4645-sample: sample unavailable") {
		t.Fatalf("output:\n%s", out.String())
	}
	out.Reset()
	pair := "fe-t@" + strings.Repeat("2", 64) + ",soroq-ios-t@" + strings.Repeat("1", 64)
	if err := runReleaseGate([]string{"verify", "--receipts", dir, "--pair", pair}, &out); err != nil || !strings.Contains(out.String(), "covered by") {
		t.Fatalf("pair: %v\n%s", err, out.String())
	}
	other := "fe-t@" + strings.Repeat("2", 64) + ",soroq-ios-t@" + strings.Repeat("4", 64)
	if err := runReleaseGate([]string{"verify", "--receipts", dir, "--pair", other}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "REFUSED by the release gate") {
		t.Fatalf("other bytes must be refused: %v", err)
	}
	failing := filepath.Join(dir, "failing.json")
	if err := os.WriteFile(failing, []byte(strings.Replace(testReceipt, `"result": "pass", "repo_commit"`, `"result": "fail", "repo_commit"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runReleaseGate([]string{"verify", "--receipt", failing}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not a passing") {
		t.Fatalf("a failing receipt must be refused: %v", err)
	}
	for _, args := range [][]string{{}, {"check"}, {"verify"}, {"verify", "--receipt", path, "--pair", pair}, {"verify", "--pair", "fe@x,tc@y"}} {
		if err := runReleaseGate(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%v must be a usage error", args)
		}
	}
}
