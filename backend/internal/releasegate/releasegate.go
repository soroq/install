// Package releasegate reads the receipts scripts/release_gate.sh writes (review 2026-12-20, OPS-05) and
// answers one question for the catalog publishers: is every (frontend, toolchain) pair a catalog is about
// to name covered by a PASSING receipt for those exact archive sha256s?
//
// A receipt is trusted only after it is re-validated here: the top-level "result" is not taken on its
// word. Every required gate must be present exactly once; automated gates must have passed; an evidence
// gate must have passed with its evidence pinned, or have been waived with a reason that the receipt also
// lists under "waivers". A receipt that fails any of that covers nothing.
package releasegate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Schema is the receipt schema tag written by scripts/release_gate.sh.
const Schema = "soroq.release_gate_receipt.v1"

// DefaultReceiptsDir is where release_gate.sh writes receipts, relative to the repository root.
const DefaultReceiptsDir = "ops/release-gates/receipts"

// EnvReceiptsDir overrides the receipts directory when no flag is given.
const EnvReceiptsDir = "SOROQ_RELEASE_GATE_RECEIPTS"

// AutomatedGates may never be waived.
var AutomatedGates = []string{"developer-hook-scan", "frontend-sdk-identity", "host-suite", "catalog-download"}

// EvidenceGates are people/device gates: passed with pinned evidence, or waived with a reason.
var EvidenceGates = []string{"ios-lifecycle", "android-lifecycle", "perf-vs-stock", "shorebird-4645-sample"}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Archive is one packed artifact the receipt judged.
type Archive struct {
	ID            string `json:"id"`
	Platform      string `json:"platform,omitempty"`
	ArchiveSHA256 string `json:"archive_sha256"`
	ArchiveBytes  int64  `json:"archive_bytes"`
	Manifest      string `json:"manifest,omitempty"`
}

// Gate is one gate's outcome.
type Gate struct {
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	Result         string `json:"result"`
	Evidence       string `json:"evidence"`
	CheckedAt      string `json:"checked_at"`
	Detail         string `json:"detail"`
	WaiverReason   string `json:"waiver_reason,omitempty"`
	EvidenceSHA256 string `json:"evidence_sha256,omitempty"`
}

// Waiver is an evidence gate the operator waived, and why.
type Waiver struct {
	Gate   string `json:"gate"`
	Reason string `json:"reason"`
}

// Receipt is the document release_gate.sh writes.
type Receipt struct {
	Schema      string    `json:"schema"`
	CandidateID string    `json:"candidate_id"`
	Timestamp   string    `json:"timestamp"`
	Result      string    `json:"result"`
	RepoCommit  string    `json:"repo_commit"`
	Toolchains  []Archive `json:"toolchains"`
	Frontend    Archive   `json:"frontend"`
	Gates       []Gate    `json:"gates"`
	Waivers     []Waiver  `json:"waivers"`
}

// Decode parses a receipt strictly: unknown fields and trailing data are refused.
func Decode(raw []byte) (Receipt, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Receipt
	if err := dec.Decode(&r); err != nil {
		return Receipt{}, fmt.Errorf("parse receipt: %w", err)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Receipt{}, errors.New("parse receipt: trailing data after the document")
	}
	return r, nil
}

// Load reads, decodes and validates one receipt file.
func Load(path string) (Receipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Receipt{}, err
	}
	r, err := Decode(raw)
	if err != nil {
		return Receipt{}, err
	}
	return r, r.Validate()
}

func isIn(s string, list []string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Validate reports why a receipt is not a passing receipt, or nil if it is one.
func (r Receipt) Validate() error {
	if r.Schema != Schema {
		return fmt.Errorf("schema %q is not %q", r.Schema, Schema)
	}
	if strings.TrimSpace(r.CandidateID) == "" {
		return errors.New("no candidate_id")
	}
	if _, err := time.Parse(time.RFC3339, r.Timestamp); err != nil {
		return fmt.Errorf("timestamp %q is not RFC 3339", r.Timestamp)
	}
	if r.Result != "pass" {
		return fmt.Errorf("result is %q, not \"pass\"", r.Result)
	}
	if len(r.Toolchains) == 0 {
		return errors.New("names no toolchain")
	}
	for _, a := range append(append([]Archive{}, r.Toolchains...), r.Frontend) {
		if strings.TrimSpace(a.ID) == "" || !sha256Hex.MatchString(a.ArchiveSHA256) {
			return fmt.Errorf("archive entry %q needs an id and a lowercase 64-hex archive_sha256", a.ID)
		}
	}
	seen := map[string]bool{}
	waived := map[string]string{}
	for _, g := range r.Gates {
		if seen[g.Name] {
			return fmt.Errorf("gate %q appears twice", g.Name)
		}
		seen[g.Name] = true
		switch {
		case isIn(g.Name, AutomatedGates):
			if g.Kind != "automated" || g.Result != "pass" {
				return fmt.Errorf("automated gate %q is %s/%s, not automated/pass", g.Name, g.Kind, g.Result)
			}
		case isIn(g.Name, EvidenceGates):
			if g.Kind != "evidence" {
				return fmt.Errorf("gate %q has kind %q, not evidence", g.Name, g.Kind)
			}
			switch g.Result {
			case "pass":
				if strings.TrimSpace(g.Evidence) == "" || !sha256Hex.MatchString(g.EvidenceSHA256) {
					return fmt.Errorf("evidence gate %q passed without a pinned evidence directory (evidence, evidence_sha256)", g.Name)
				}
			case "waived":
				if strings.TrimSpace(g.WaiverReason) == "" {
					return fmt.Errorf("evidence gate %q is waived without a reason", g.Name)
				}
				waived[g.Name] = g.WaiverReason
			default:
				return fmt.Errorf("evidence gate %q is %q", g.Name, g.Result)
			}
		default:
			return fmt.Errorf("unknown gate %q", g.Name)
		}
	}
	for _, name := range append(append([]string{}, AutomatedGates...), EvidenceGates...) {
		if !seen[name] {
			return fmt.Errorf("required gate %q is absent", name)
		}
	}
	if len(r.Waivers) != len(waived) {
		return fmt.Errorf("the waivers list (%d) does not match the waived gates (%d)", len(r.Waivers), len(waived))
	}
	for _, w := range r.Waivers {
		if reason, ok := waived[w.Gate]; !ok || reason != w.Reason {
			return fmt.Errorf("waiver for %q does not match its gate", w.Gate)
		}
	}
	return nil
}

// covers reports whether the receipt judged exactly this toolchain and frontend archive.
func (r Receipt) covers(p Pair) bool {
	if r.Frontend.ID != p.FrontendID || r.Frontend.ArchiveSHA256 != p.FrontendSHA256 {
		return false
	}
	for _, t := range r.Toolchains {
		if t.ID == p.ToolchainID && t.ArchiveSHA256 == p.ToolchainSHA256 {
			return true
		}
	}
	return false
}

// Pair is one catalog entry: the frontend and toolchain it names and the archive sha256s their signed
// registry manifests carry.
type Pair struct {
	Where           string
	FrontendID      string
	FrontendSHA256  string
	ToolchainID     string
	ToolchainSHA256 string
}

// Match is the receipt that covers a pair.
type Match struct {
	Pair    Pair
	Path    string
	Receipt Receipt
}

// Require returns, for every pair, a passing receipt in dir that covers it, or an error naming every pair
// that has none (and why the receipts that came close do not count).
func Require(dir string, pairs []Pair) ([]Match, error) {
	if len(pairs) == 0 {
		return nil, errors.New("release gate: the catalog names no pair")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("release gate: read receipts directory %s: %w", dir, err)
	}
	type loaded struct {
		path string
		r    Receipt
		err  error
	}
	var receipts []loaded
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			receipts = append(receipts, loaded{path: path, err: rerr})
			continue
		}
		r, derr := Decode(raw)
		if derr == nil {
			derr = r.Validate()
		}
		receipts = append(receipts, loaded{path: path, r: r, err: derr})
	}
	sort.Slice(receipts, func(i, j int) bool { return receipts[i].path < receipts[j].path })

	var matches []Match
	var problems []string
	for _, p := range pairs {
		p.FrontendSHA256 = strings.ToLower(strings.TrimSpace(p.FrontendSHA256))
		p.ToolchainSHA256 = strings.ToLower(strings.TrimSpace(p.ToolchainSHA256))
		found := false
		var near []string
		for _, l := range receipts {
			if l.err == nil && l.r.covers(p) {
				matches = append(matches, Match{Pair: p, Path: l.path, Receipt: l.r})
				found = true
				break
			}
			// Explain receipts that name the same ids: a different sha256 or a failing receipt is the
			// usual reason, and the operator needs to see which.
			namesIDs := l.r.Frontend.ID == p.FrontendID
			for _, t := range l.r.Toolchains {
				namesIDs = namesIDs || t.ID == p.ToolchainID
			}
			switch {
			case l.err != nil && namesIDs:
				near = append(near, fmt.Sprintf("%s does not count: %v", filepath.Base(l.path), l.err))
			case l.err == nil && namesIDs:
				near = append(near, fmt.Sprintf("%s judged other bytes (frontend %s %s; toolchains %s)",
					filepath.Base(l.path), l.r.Frontend.ID, short(l.r.Frontend.ArchiveSHA256), describe(l.r.Toolchains)))
			}
		}
		if !found {
			msg := fmt.Sprintf("%s: no passing receipt for frontend %s (archive %s) with toolchain %s (archive %s)",
				p.Where, p.FrontendID, shaOrNone(p.FrontendSHA256), p.ToolchainID, shaOrNone(p.ToolchainSHA256))
			if len(near) > 0 {
				msg += "; " + strings.Join(near, "; ")
			}
			problems = append(problems, msg)
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("REFUSED by the release gate (receipts in %s; run scripts/release_gate.sh for this candidate):\n  %s",
			dir, strings.Join(problems, "\n  "))
	}
	return matches, nil
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func shaOrNone(s string) string {
	if s == "" {
		return "<none in its manifest>"
	}
	return s
}

func describe(ts []Archive) string {
	parts := make([]string, 0, len(ts))
	for _, t := range ts {
		parts = append(parts, t.ID+" "+short(t.ArchiveSHA256))
	}
	return strings.Join(parts, ", ")
}

// ResolveDir picks the receipts directory: the flag value, else $SOROQ_RELEASE_GATE_RECEIPTS, else
// ops/release-gates/receipts in the current directory or the nearest parent that has one.
func ResolveDir(flagValue string) (string, error) {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv(EnvReceiptsDir)); v != "" {
		return v, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := wd; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, DefaultReceiptsDir)
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			return candidate, nil
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return "", fmt.Errorf("release gate: no receipts directory: pass --release-gate-receipts DIR, set %s, or run from the repository (which has %s)", EnvReceiptsDir, DefaultReceiptsDir)
}

// MinBypassReasonChars is the shortest bypass reason accepted, counted without whitespace.
const MinBypassReasonChars = 10

// CheckBypassReason refuses a bypass without a real reason.
func CheckBypassReason(reason string) error {
	n := 0
	for _, r := range reason {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			n++
		}
	}
	if n < MinBypassReasonChars {
		return fmt.Errorf("--no-release-gate needs the reason for publishing without a receipt (at least %d characters)", MinBypassReasonChars)
	}
	return nil
}
