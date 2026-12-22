package main

// CATALOG AND ROLLBACK-PAYLOAD VERIFICATION (review 2026-12-20: CAT-01, CAT-12, CAT-13, OPS-01).
//
// A rollback payload is a signed catalog saved before an activation so the activation can be undone by
// PUTting it back. The control plane accepts a catalog signed with EITHER the production toolchain key or
// the key retired on 2026-12-19, but the released CLI pins only the production key. So a payload recorded
// before the rotation is accepted by the server, read back byte-for-byte, reported "ROLLBACK VERIFIED" --
// and then refused by every `soroq setup`. The scripts checked none of that.
//
//	soroqctl catalog verify          --route v1|v2 --document <file> --signature <file>
//	                                 [--expect-sha256 <hex>] [--api-base <url> [--full-hash]]
//	soroqctl catalog verify-rollback --route v1|v2 --payloads <dir>
//	                                 [--expect-live-sha256 <hex>] [--allow-unbound] [--api-base <url> [--full-hash]]
//	soroqctl catalog verify          --route v1|v2 --document <proposal> --unsigned --api-base <url> [--full-hash]
//	                                 [--expect-archive toolchain|frontend:<id>=<sha256> ...]
//
// --unsigned is for a catalog PROPOSAL (what `soroq catalog publish-v2 --input` takes, before signing): the
// signature is not checked and the output says so; everything else is. It is what scripts/release_gate.sh
// runs for its catalog-download gate. --expect-archive (needs --api-base) additionally requires that the
// document names that frontend or toolchain and that its signed registry manifest names exactly that
// archive sha256, so a receipt binds the bytes the registry will serve.
//
// OFFLINE (always): the document's detached signature verifies under the key the released CLI pins
// (signing.ProductionToolchainPublicKeyHex -- the CLI constant is held equal to it by a test), and the
// document is a structurally valid catalog of the route's schema. verify-rollback additionally checks that
// the files hash to what payloads.json records and that the payload is bound to the live catalog it undoes.
//
// ONLINE (--api-base): every frontend and toolchain the document names is fetched the way `soroq setup`
// fetches it -- manifest and detached signature, verified under the same pinned key -- and its archive is
// probed with a one-byte Range request and compared with the signed size. --full-hash downloads every
// archive and compares its sha256 with the signed manifest. Any missing or unverifiable reference fails.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"soroq/backend/internal/catalogv2"
	"soroq/backend/internal/signing"
)

// catalogPinnedKeyTestOverride is a BUILD-TIME test seam and is empty in every normal build. It can only be
// set by linking a dedicated binary with -ldflags "-X main.catalogPinnedKeyTestOverride=<hex>", which is
// what scripts/test_catalog_rollback.sh does to exercise the scripts with a throwaway key. No flag,
// environment variable or file can set it, and a binary that carries it says so on every run
// (catalogTestBuildNotice), which the rollback scripts refuse against anything but a loopback stub.
var catalogPinnedKeyTestOverride string

// catalogTestBuildNotice is printed by a test-key build. The rollback scripts match on it.
const catalogTestBuildNotice = "TEST BUILD OVERRIDE"

// catalogPinnedPublicKeyHex is the key a catalog must verify under: the production toolchain key that the
// released CLI pins, unless this is a test-key build.
func catalogPinnedPublicKeyHex() (keyHex string, testBuild bool) {
	if k := strings.TrimSpace(catalogPinnedKeyTestOverride); k != "" {
		return k, true
	}
	return signing.ProductionToolchainPublicKeyHex, false
}

// catalogV1Schema is the v1 catalog schema tag (held equal to the server's api.CatalogSchema by a test).
const catalogV1Schema = "soroq.catalog.v1"

// rollbackPayloadsSchema is the payloads.json schema written by scripts/catalog_rollback_record.sh.
const rollbackPayloadsSchema = "soroq.catalog_rollback_payloads.v1"

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// catalogRef is one (frontend, toolchain) pair a catalog document names.
type catalogRef struct {
	Where            string // e.g. "v2 ios entry 1 (3.50.3)"
	FrontendVersion  string
	ToolchainVersion string
}

func runCatalog(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: soroqctl catalog verify|verify-rollback [flags]")
	}
	switch args[0] {
	case "verify":
		return runCatalogVerify(args[1:], os.Stdout)
	case "verify-rollback":
		return runCatalogVerifyRollback(args[1:], os.Stdout)
	default:
		return fmt.Errorf("unknown catalog subcommand %q (verify | verify-rollback)", args[0])
	}
}

func printPinnedKey(w io.Writer) string {
	key, testBuild := catalogPinnedPublicKeyHex()
	if testBuild {
		fmt.Fprintf(w, "pinned key: %s (%s: this binary trusts a test key, NOT the production key the released CLI pins)\n", key, catalogTestBuildNotice)
	} else {
		fmt.Fprintf(w, "pinned key: %s (production toolchain key, the one the released CLI pins)\n", key)
	}
	return key
}

func runCatalogVerify(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("catalog verify", flag.ContinueOnError)
	route := fs.String("route", "", "catalog route: v1 | v2")
	document := fs.String("document", "", "path to the catalog document, exactly as served")
	signature := fs.String("signature", "", "path to the detached hex Ed25519 signature")
	expectSHA := fs.String("expect-sha256", "", "optional: the document must hash to this sha256")
	apiBase := fs.String("api-base", "", "optional: also probe every referenced manifest and archive on this control plane")
	fullHash := fs.Bool("full-hash", false, "with --api-base: download every archive and compare its sha256 with the signed manifest")
	unsigned := fs.Bool("unsigned", false, "the document is an unsigned catalog PROPOSAL: skip the signature check (and say so); needs --api-base")
	var expect expectedArchives
	fs.Var(&expect, "expect-archive", "with --api-base, repeatable: toolchain|frontend:<id>=<sha256> the document must name, whose signed manifest must name that archive sha256")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *document == "" {
		return errors.New("--document is required")
	}
	if *unsigned && *signature != "" {
		return errors.New("--unsigned and --signature exclude each other")
	}
	if !*unsigned && *signature == "" {
		return errors.New("--signature is required (or --unsigned for a catalog proposal)")
	}
	if *fullHash && strings.TrimSpace(*apiBase) == "" {
		return errors.New("--full-hash needs --api-base")
	}
	if len(expect) > 0 && strings.TrimSpace(*apiBase) == "" {
		return errors.New("--expect-archive needs --api-base")
	}
	if *unsigned && strings.TrimSpace(*apiBase) == "" {
		// An unsigned document checked offline proves only that it parses; that is not a verification.
		return errors.New("--unsigned needs --api-base: an unsigned proposal is only worth checking against the registry")
	}
	pinned := printPinnedKey(w)
	doc, err := os.ReadFile(*document)
	if err != nil {
		return fmt.Errorf("REFUSED: read the catalog document: %w", err)
	}
	docSHA := sha256Hex(doc)
	if want := strings.TrimSpace(*expectSHA); want != "" && docSHA != want {
		return fmt.Errorf("REFUSED: the catalog document hashes to %s, not the expected %s", docSHA, want)
	}
	var refs []catalogRef
	if *unsigned {
		if refs, err = parseCatalogRefs(*route, doc); err != nil {
			return err
		}
		fmt.Fprintf(w, "catalog proposal %s %s: UNSIGNED, signature NOT checked; schema valid; %d frontend/toolchain pair(s)\n", *route, docSHA, len(refs))
	} else {
		sig, err := os.ReadFile(*signature)
		if err != nil {
			return fmt.Errorf("REFUSED: read the catalog signature: %w", err)
		}
		if refs, err = verifyCatalogDocument(*route, doc, string(sig), pinned); err != nil {
			return err
		}
		fmt.Fprintf(w, "catalog %s %s: signature valid under the pinned key; schema valid; %d frontend/toolchain pair(s)\n", *route, docSHA, len(refs))
	}
	if base := strings.TrimSpace(*apiBase); base != "" {
		return probeCatalogReferencesExpecting(context.Background(), base, refs, pinned, *fullHash, expect, w)
	}
	return nil
}

// expectedArchives is the --expect-archive flag: "<kind>\x00<id>" -> archive sha256.
type expectedArchives map[string]string

func (e *expectedArchives) String() string { return fmt.Sprint(len(*e)) }

func (e *expectedArchives) Set(v string) error {
	kindID, sha, ok := strings.Cut(v, "=")
	kind, id, ok2 := strings.Cut(kindID, ":")
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !ok || !ok2 || (kind != "toolchain" && kind != "frontend") || strings.TrimSpace(id) == "" || !sha256HexPattern.MatchString(sha) {
		return fmt.Errorf("want toolchain|frontend:<id>=<64 hex sha256>, got %q", v)
	}
	if *e == nil {
		*e = expectedArchives{}
	}
	key := kind + "\x00" + id
	if prev, dup := (*e)[key]; dup && prev != sha {
		return fmt.Errorf("%s %s is expected with two different sha256s", kind, id)
	}
	(*e)[key] = sha
	return nil
}

func runCatalogVerifyRollback(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("catalog verify-rollback", flag.ContinueOnError)
	route := fs.String("route", "", "catalog route: v1 | v2")
	payloads := fs.String("payloads", "", "rollback payload directory (payloads.json + the recorded document and signature)")
	expectLive := fs.String("expect-live-sha256", "", "the payload must be bound to exactly this live catalog sha256")
	allowUnbound := fs.Bool("allow-unbound", false, "accept a payload that is not bound yet (the state between --snapshot and --bind); a bound payload is still checked")
	apiBase := fs.String("api-base", "", "optional: also probe every referenced manifest and archive on this control plane")
	fullHash := fs.Bool("full-hash", false, "with --api-base: download every archive and compare its sha256 with the signed manifest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *payloads == "" {
		return errors.New("--payloads is required")
	}
	if *fullHash && strings.TrimSpace(*apiBase) == "" {
		return errors.New("--full-hash needs --api-base")
	}
	pinned := printPinnedKey(w)
	rep, err := verifyRollbackPayload(*payloads, *route, strings.TrimSpace(*expectLive), *allowUnbound, pinned)
	if err != nil {
		return err
	}
	binding := "bound to live catalog " + rep.UndoesLiveSHA256
	if rep.UndoesLiveSHA256 == "" {
		binding = "NOT BOUND yet (bind it right after the activation; catalog_rollback.sh refuses an unbound payload)"
	}
	fmt.Fprintf(w, "rollback payload %s %s: files match payloads.json; signature valid under the pinned key; schema valid; %d frontend/toolchain pair(s); %s\n",
		*route, rep.DocumentSHA256, len(rep.Refs), binding)
	if base := strings.TrimSpace(*apiBase); base != "" {
		return probeCatalogReferences(context.Background(), base, rep.Refs, pinned, *fullHash, w)
	}
	return nil
}

// verifyCatalogSignature verifies the detached signature over the EXACT document bytes under pinned, and
// names the retired key when that is what signed the document.
func verifyCatalogSignature(doc []byte, signatureHex, pinned string) error {
	err := signing.VerifyToolchainManifestSignature(doc, signatureHex, pinned)
	if err == nil {
		return nil
	}
	legacy := signing.LegacyToolchainPublicKeyHex
	if pinned != legacy && signing.VerifyToolchainManifestSignature(doc, signatureHex, legacy) == nil {
		return fmt.Errorf("REFUSED: the catalog is signed with the toolchain key retired on 2026-12-19 (%s...), not the key the released CLI pins (%s...). "+
			"The control plane would still store it, but every `soroq setup` would refuse it with \"REFUSED: catalog signature\". "+
			"The retired key's seed no longer exists, so this document can never be re-signed: it is not a usable catalog or rollback payload. "+
			"Publish a new catalog signed with the production key instead", legacy[:8], pinned[:8])
	}
	return fmt.Errorf("REFUSED: the catalog signature does not verify under the key the released CLI pins (%s...): %w", pinned[:8], err)
}

// verifyCatalogDocument is the offline check of one catalog document: signature under pinned FIRST (as the
// CLI does), then the route's schema. It returns the frontend/toolchain pairs the document names.
func verifyCatalogDocument(route string, doc []byte, signatureHex, pinned string) ([]catalogRef, error) {
	if route != "v1" && route != "v2" {
		return nil, fmt.Errorf("--route must be v1 or v2, got %q", route)
	}
	if err := verifyCatalogSignature(doc, signatureHex, pinned); err != nil {
		return nil, err
	}
	return parseCatalogRefs(route, doc)
}

// parseCatalogRefs checks the route's schema and returns the frontend/toolchain pairs the document names.
// It does not look at any signature: callers decide whether one is required.
func parseCatalogRefs(route string, doc []byte) ([]catalogRef, error) {
	if route != "v1" && route != "v2" {
		return nil, fmt.Errorf("--route must be v1 or v2, got %q", route)
	}
	var refs []catalogRef
	switch route {
	case "v1":
		var d struct {
			Schema    string `json:"schema"`
			Platforms map[string]struct {
				FrontendVersion  string `json:"frontend_version"`
				ToolchainVersion string `json:"toolchain_version"`
			} `json:"platforms"`
		}
		if err := json.Unmarshal(doc, &d); err != nil {
			return nil, fmt.Errorf("REFUSED: parse the v1 catalog: %w", err)
		}
		if d.Schema != catalogV1Schema {
			return nil, fmt.Errorf("REFUSED: catalog schema %q != %q (not a v1 catalog)", d.Schema, catalogV1Schema)
		}
		if len(d.Platforms) == 0 {
			return nil, errors.New("REFUSED: the v1 catalog has no platform entries")
		}
		platforms := make([]string, 0, len(d.Platforms))
		for p := range d.Platforms {
			platforms = append(platforms, p)
		}
		sort.Strings(platforms)
		for _, p := range platforms {
			e := d.Platforms[p]
			if strings.TrimSpace(e.FrontendVersion) == "" || strings.TrimSpace(e.ToolchainVersion) == "" {
				return nil, fmt.Errorf("REFUSED: the v1 catalog entry for %q is missing frontend_version or toolchain_version", p)
			}
			refs = append(refs, catalogRef{Where: "v1 " + p, FrontendVersion: e.FrontendVersion, ToolchainVersion: e.ToolchainVersion})
		}
	case "v2":
		var d catalogv2.Doc
		if err := json.Unmarshal(doc, &d); err != nil {
			return nil, fmt.Errorf("REFUSED: parse the v2 catalog: %w", err)
		}
		if err := d.Validate(); err != nil {
			return nil, err
		}
		platforms := make([]string, 0, len(d.Platforms))
		for p := range d.Platforms {
			platforms = append(platforms, p)
		}
		sort.Strings(platforms)
		for _, p := range platforms {
			for i, e := range d.Platforms[p].Entries {
				refs = append(refs, catalogRef{
					Where:            fmt.Sprintf("v2 %s entry %d (%s)", p, i, e.FlutterVersion),
					FrontendVersion:  e.FrontendVersion,
					ToolchainVersion: e.ToolchainVersion,
				})
			}
		}
	}
	return refs, nil
}

// rollbackPayloadReport is what verifyRollbackPayload established.
type rollbackPayloadReport struct {
	DocumentSHA256   string
	UndoesLiveSHA256 string // "" when unbound (only with allowUnbound)
	Refs             []catalogRef
}

// verifyRollbackPayload is the offline check of one route's recorded rollback payload.
func verifyRollbackPayload(dir, route, expectLive string, allowUnbound bool, pinned string) (*rollbackPayloadReport, error) {
	if route != "v1" && route != "v2" {
		return nil, fmt.Errorf("--route must be v1 or v2, got %q", route)
	}
	if expectLive != "" && !sha256HexPattern.MatchString(expectLive) {
		return nil, errors.New("--expect-live-sha256 must be 64 lower-case hex characters")
	}
	indexPath := filepath.Join(dir, "payloads.json")
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		return nil, fmt.Errorf("REFUSED: read %s: %w", indexPath, err)
	}
	var index map[string]json.RawMessage
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, fmt.Errorf("REFUSED: parse %s: %w", indexPath, err)
	}
	var schema string
	_ = json.Unmarshal(index["schema"], &schema)
	if schema != rollbackPayloadsSchema {
		return nil, fmt.Errorf("REFUSED: %s has schema %q, not %q", indexPath, schema, rollbackPayloadsSchema)
	}
	entryRaw, ok := index[route]
	if !ok || string(entryRaw) == "null" {
		return nil, fmt.Errorf("REFUSED: no %s payload is recorded in %s; snapshot it before the activation", route, indexPath)
	}
	var entry struct {
		Document         string  `json:"document"`
		DocumentSHA256   string  `json:"document_sha256"`
		Signature        string  `json:"signature"`
		SignatureSHA256  string  `json:"signature_sha256"`
		UndoesLiveSHA256 *string `json:"undoes_live_sha256"`
	}
	if err := json.Unmarshal(entryRaw, &entry); err != nil {
		return nil, fmt.Errorf("REFUSED: parse the %s entry of %s: %w", route, indexPath, err)
	}
	for _, name := range []string{entry.Document, entry.Signature} {
		if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
			return nil, fmt.Errorf("REFUSED: %s names the payload file %q; it must be a plain file name inside the payload directory", indexPath, name)
		}
	}
	doc, err := os.ReadFile(filepath.Join(dir, entry.Document))
	if err != nil {
		return nil, fmt.Errorf("REFUSED: read the %s payload document: %w", route, err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, entry.Signature))
	if err != nil {
		return nil, fmt.Errorf("REFUSED: read the %s payload signature: %w", route, err)
	}
	if got := sha256Hex(doc); got != entry.DocumentSHA256 {
		return nil, fmt.Errorf("REFUSED: %s hashes to %s, not the recorded payload %s", entry.Document, got, entry.DocumentSHA256)
	}
	if got := sha256Hex(sig); got != entry.SignatureSHA256 {
		return nil, fmt.Errorf("REFUSED: %s hashes to %s, not the recorded signature %s", entry.Signature, got, entry.SignatureSHA256)
	}
	refs, err := verifyCatalogDocument(route, doc, string(sig), pinned)
	if err != nil {
		return nil, fmt.Errorf("the %s rollback payload %s cannot work: %w", route, entry.DocumentSHA256, err)
	}
	rep := &rollbackPayloadReport{DocumentSHA256: entry.DocumentSHA256, Refs: refs}
	if entry.UndoesLiveSHA256 == nil || *entry.UndoesLiveSHA256 == "" {
		if !allowUnbound {
			return nil, fmt.Errorf("REFUSED: the %s payload is not bound to any activation, so nothing says which live catalog it undoes; bind it with catalog_rollback_record.sh --bind", route)
		}
		if expectLive != "" {
			return nil, fmt.Errorf("REFUSED: the %s payload is not bound, so it does not undo %s", route, expectLive)
		}
		return rep, nil
	}
	bound := *entry.UndoesLiveSHA256
	if !sha256HexPattern.MatchString(bound) {
		return nil, fmt.Errorf("REFUSED: the %s payload's undoes_live_sha256 %q is not 64 lower-case hex characters", route, bound)
	}
	if bound == entry.DocumentSHA256 {
		return nil, fmt.Errorf("REFUSED: the %s payload is bound to its own sha256 %s; a rollback to the catalog that is already live undoes nothing", route, bound)
	}
	if expectLive != "" && bound != expectLive {
		return nil, fmt.Errorf("REFUSED: the %s payload was recorded to undo %s, not %s; it is the catalog from before a different activation", route, bound, expectLive)
	}
	rep.UndoesLiveSHA256 = bound
	return rep, nil
}

// manifestArchiveIdentity is the part of a signed toolchain/frontend manifest the probe needs.
type manifestArchiveIdentity struct {
	SoroqToolchainVersion string `json:"soroq_toolchain_version"`
	SoroqFrontendVersion  string `json:"soroq_frontend_version"`
	Archive               struct {
		URL             string `json:"url"`
		SHA256          string `json:"sha256"`
		CompressedBytes int64  `json:"compressed_bytes"`
	} `json:"archive"`
}

// catalogProbeManifestTimeout bounds one manifest or signature fetch and one Range probe.
const catalogProbeManifestTimeout = 60 * time.Second

// catalogProbeArchiveTimeout bounds one full archive download (--full-hash).
const catalogProbeArchiveTimeout = 45 * time.Minute

// probeCatalogReferences fetches and verifies, exactly once each, every frontend and toolchain manifest
// the refs name, and probes each archive. It checks ALL of them and reports every failure, because an
// operator deciding whether a rollback can work needs the whole list, not the first hole.
func probeCatalogReferences(ctx context.Context, apiBase string, refs []catalogRef, pinned string, fullHash bool, w io.Writer) error {
	return probeCatalogReferencesExpecting(ctx, apiBase, refs, pinned, fullHash, nil, w)
}

// probeCatalogReferencesExpecting is probeCatalogReferences plus expectations: every "<kind>\x00<id>" in
// expect must be named by refs, and its signed manifest must name exactly that archive sha256.
func probeCatalogReferencesExpecting(ctx context.Context, apiBase string, refs []catalogRef, pinned string, fullHash bool, expect map[string]string, w io.Writer) error {
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("--api-base %q is not an http(s) URL", apiBase)
	}
	type target struct{ kind, version, where string }
	var targets []target
	seen := map[string]bool{}
	for _, r := range refs {
		for _, t := range []target{{"frontend", r.FrontendVersion, r.Where}, {"toolchain", r.ToolchainVersion, r.Where}} {
			if key := t.kind + "\x00" + t.version; !seen[key] {
				seen[key] = true
				targets = append(targets, t)
			}
		}
	}
	failures := 0
	expectKeys := make([]string, 0, len(expect))
	for k := range expect {
		expectKeys = append(expectKeys, k)
	}
	sort.Strings(expectKeys)
	for _, k := range expectKeys {
		if !seen[k] {
			failures++
			kind, id, _ := strings.Cut(k, "\x00")
			fmt.Fprintf(w, "  NOT NAMED %s %s: expected (archive sha256 %s) but the document does not reference it\n", kind, id, expect[k])
		}
	}
	for _, t := range targets {
		size, gotSHA, err := probeOneReference(ctx, base, t.kind, t.version, pinned, fullHash)
		if err != nil {
			failures++
			fmt.Fprintf(w, "  MISSING  %s %s (%s): %v\n", t.kind, t.version, t.where, err)
			continue
		}
		if want, ok := expect[t.kind+"\x00"+t.version]; ok && want != gotSHA {
			failures++
			fmt.Fprintf(w, "  MISMATCH %s %s (%s): the registry's signed manifest names archive sha256 %s, expected %s\n", t.kind, t.version, t.where, gotSHA, want)
			continue
		}
		how := "archive reachable, size matches the signed manifest"
		if fullHash {
			how = "archive downloaded, sha256 and size match the signed manifest"
		}
		fmt.Fprintf(w, "  ok       %s %s: manifest signed by the pinned key; %s (%d bytes)\n", t.kind, t.version, how, size)
	}
	if failures > 0 {
		if failures > len(targets) || len(expect) > 0 {
			return fmt.Errorf("REFUSED: %d problem(s) with %d referenced manifests/archives and %d expected archive(s) on %s (missing, unusable, not named or not the expected bytes)", failures, len(targets), len(expect), base)
		}
		return fmt.Errorf("REFUSED: %d of %d referenced manifests/archives on %s are missing or unusable; a `soroq setup` against this catalog would fail", failures, len(targets), base)
	}
	fmt.Fprintf(w, "reference probe PASSED: %d manifest(s) and archive(s) on %s\n", len(targets), base)
	return nil
}

// probeOneReference probes one reference and returns its signed archive size and sha256.
func probeOneReference(ctx context.Context, base, kind, version, pinned string, fullHash bool) (int64, string, error) {
	manifestURL := base + "/v1/" + kind + "s/" + url.PathEscape(version)
	manifestBytes, err := httpGetLimited(ctx, manifestURL, 4<<20)
	if err != nil {
		return 0, "", fmt.Errorf("manifest: %w", err)
	}
	sigBytes, err := httpGetLimited(ctx, manifestURL+"/manifest.sig", 4096)
	if err != nil {
		return 0, "", fmt.Errorf("manifest signature: %w", err)
	}
	if err := signing.VerifyToolchainManifestSignature(manifestBytes, strings.TrimSpace(string(sigBytes)), pinned); err != nil {
		if pinned != signing.LegacyToolchainPublicKeyHex &&
			signing.VerifyToolchainManifestSignature(manifestBytes, strings.TrimSpace(string(sigBytes)), signing.LegacyToolchainPublicKeyHex) == nil {
			return 0, "", errors.New("manifest is signed with the toolchain key retired on 2026-12-19; the released CLI refuses to install it")
		}
		return 0, "", fmt.Errorf("manifest signature does not verify under the pinned key: %w", err)
	}
	var m manifestArchiveIdentity
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return 0, "", fmt.Errorf("parse manifest: %w", err)
	}
	got := m.SoroqToolchainVersion
	if kind == "frontend" {
		got = m.SoroqFrontendVersion
	}
	if got != version {
		return 0, "", fmt.Errorf("manifest version %q does not match the catalog's %q", got, version)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(m.Archive.SHA256))
	if strings.TrimSpace(m.Archive.URL) == "" || !sha256HexPattern.MatchString(wantSHA) || m.Archive.CompressedBytes <= 0 {
		return 0, "", errors.New("signed manifest has an incomplete archive identity (url, sha256 and compressed_bytes are all required)")
	}
	archiveURL, err := url.Parse(strings.TrimSpace(m.Archive.URL))
	if err != nil || archiveURL.Host == "" || (archiveURL.Scheme != "https" && archiveURL.Scheme != "http") {
		return 0, "", errors.New("signed manifest names an archive URL that is not an absolute http(s) URL")
	}
	if fullHash {
		return m.Archive.CompressedBytes, wantSHA, downloadAndHashArchive(ctx, archiveURL, wantSHA, m.Archive.CompressedBytes)
	}
	return m.Archive.CompressedBytes, wantSHA, rangeProbeArchive(ctx, archiveURL, m.Archive.CompressedBytes)
}

// urlForLog drops the query and userinfo: an archive URL may be presigned, and a presigned query is a
// credential that must not reach a log or a receipt.
func urlForLog(u *url.URL) string {
	return u.Scheme + "://" + u.Host + u.EscapedPath()
}

func httpGetLimited(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, catalogProbeManifestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", urlForLog(u), scrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned %s", urlForLog(u), resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", urlForLog(u), err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("GET %s returned more than %d bytes", urlForLog(u), limit)
	}
	return body, nil
}

// scrubURLError removes the request URL from a net/http error, which otherwise embeds it with its query.
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// rangeProbeArchive asks for the first byte of the archive and compares the total size the server reports
// with the signed size. It is the same probe `soroq catalog publish-v2` preflights with.
func rangeProbeArchive(ctx context.Context, u *url.URL, wantBytes int64) error {
	ctx, cancel := context.WithTimeout(ctx, catalogProbeManifestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("archive GET %s: %w", urlForLog(u), scrubURLError(err))
	}
	defer resp.Body.Close()
	var total int64
	switch resp.StatusCode {
	case http.StatusPartialContent:
		contentRange := strings.TrimSpace(resp.Header.Get("Content-Range"))
		slash := strings.LastIndexByte(contentRange, '/')
		if slash < 0 {
			return fmt.Errorf("archive GET %s: 206 without a usable Content-Range", urlForLog(u))
		}
		total, err = strconv.ParseInt(contentRange[slash+1:], 10, 64)
		if err != nil {
			return fmt.Errorf("archive GET %s: 206 with Content-Range %q that does not state the total size", urlForLog(u), contentRange)
		}
	case http.StatusOK:
		if resp.ContentLength < 0 {
			return fmt.Errorf("archive GET %s: 200 without a Content-Length", urlForLog(u))
		}
		total = resp.ContentLength
	default:
		return fmt.Errorf("archive GET %s returned %s", urlForLog(u), resp.Status)
	}
	if total != wantBytes {
		return fmt.Errorf("archive at %s is %d bytes, but the signed manifest says %d", urlForLog(u), total, wantBytes)
	}
	var one [1]byte
	if n, readErr := io.ReadFull(resp.Body, one[:]); n != 1 {
		return fmt.Errorf("archive GET %s returned no bytes (%v)", urlForLog(u), readErr)
	}
	return nil
}

// downloadAndHashArchive streams the whole archive through sha256 (nothing is written to disk) and compares
// both the digest and the byte count with the signed manifest.
func downloadAndHashArchive(ctx context.Context, u *url.URL, wantSHA string, wantBytes int64) error {
	ctx, cancel := context.WithTimeout(ctx, catalogProbeArchiveTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("archive GET %s: %w", urlForLog(u), scrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("archive GET %s returned %s", urlForLog(u), resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	if err != nil {
		return fmt.Errorf("archive GET %s: download failed after %d bytes: %w", urlForLog(u), n, err)
	}
	if n != wantBytes {
		return fmt.Errorf("archive at %s is %d bytes, but the signed manifest says %d", urlForLog(u), n, wantBytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		return fmt.Errorf("archive at %s hashes to %s, but the signed manifest says %s", urlForLog(u), got, wantSHA)
	}
	return nil
}
