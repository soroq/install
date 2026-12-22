package main

// soroq frontend — hosted prebuilt Soroq Flutter FRONTEND lifecycle (D1.2, Option B).
//
// The frontend is the Soroq Flutter fork's `flutter-sdk-src` tree (the canonical asset bundler for
// soroq/soroq_metadata.json + runtime_id, and the `bin/flutter` every Android/iOS build shells out to).
// Before D1.2 a developer had to set SOROQ_FLUTTER_BIN by hand or keep a ~/development checkout. Now:
//
//   - publish (operator): Ed25519-sign the EXACT (augmented) frontend manifest bytes with the SAME operator
//     TOOLCHAIN key (no new trust anchor), PUT manifest+sig to /v1/frontends/{version}, upload the ~1 GB
//     archive DIRECTLY to object storage (chunked) + finalize its metadata through the control plane.
//   - install <version> --api <base>: GET manifest + manifest.sig, VERIFY the Ed25519 signature against the
//     CLI-pinned toolchain pubkey, download the archive, VERIFY archive SHA-256 + size BEFORE extract,
//     atomically extract under ~/.soroq/frontends/<version>/, clear the macOS quarantine xattr on the
//     extracted bin, and record the active version. Idempotent re-install = verified cache hit.
//   - path / list / doctor: report + verify the installed frontend.
//
// Refusals (clear errors, no partial trust): bad signature, archive size/hash mismatch, flutter-revision
// mismatch, missing bin/flutter or soroq_metadata.dart after extract. Writes ONLY under ~/.soroq/frontends/.

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"soroq/backend/internal/signing"
)

const frontendManifestSchema = "soroq.frontend.v1"

// defaultFrontendSubdir is the top-level directory inside the frontend archive (the tar was built with
// `-C ~/development/soroq-forks flutter-sdk-src`, so every entry is under flutter-sdk-src/). bin/flutter
// therefore lives at <versionDir>/flutter-sdk-src/bin/flutter. A manifest may override via frontend_subdir.
const defaultFrontendSubdir = "flutter-sdk-src"

// frontendManifest is the CLI + operator view of the signed soroq.frontend.v1 manifest. The backend
// projects domain.FrontendVersion from the same bytes (matching json tags) for its indexed table.
type frontendManifest struct {
	Schema                 string                  `json:"schema"`
	SoroqFrontendVersion   string                  `json:"soroq_frontend_version"`
	FlutterRevision        string                  `json:"flutter_revision"`
	DartRevision           string                  `json:"dart_revision"`
	EngineRevision         string                  `json:"engine_revision"`
	PatchsetSHA256         string                  `json:"patchset_sha256"`
	Archive                frontendManifestArchive `json:"archive"`
	CreatedAt              string                  `json:"created_at"`
	SigningKeyID           string                  `json:"signing_key_id"`
	CompatibleToolchainIDs []string                `json:"compatible_toolchain_ids"`
	FrontendSubdir         string                  `json:"frontend_subdir,omitempty"`
}

type frontendManifestArchive struct {
	Path              string `json:"path,omitempty"`
	URL               string `json:"url"`
	SHA256            string `json:"sha256"`
	CompressedBytes   int64  `json:"compressed_bytes"`
	UncompressedBytes int64  `json:"uncompressed_bytes"`
}

func (m frontendManifest) subdir() string {
	if s := strings.TrimSpace(m.FrontendSubdir); s != "" {
		return s
	}
	return defaultFrontendSubdir
}

// activeFrontend is the recorded active frontend install (~/.soroq/frontends/active.json). FlutterBin is
// stored absolute so resolveSoroqFlutterBin is a trivial stat, with the version kept for reporting.
type activeFrontend struct {
	Version       string    `json:"version"`
	FlutterBin    string    `json:"flutter_bin"`
	ArchiveSHA256 string    `json:"archive_sha256"`
	InstalledAt   time.Time `json:"installed_at"`
}

// runFrontend is the `soroq frontend <subcommand>` dispatcher.
func runFrontend(args []string) error {
	if len(args) == 0 {
		frontendUsage()
		return errAlreadyPrinted
	}
	switch args[0] {
	case "use-candidate":
		return runFrontendUseCandidate(args[1:])
	case "install":
		return runFrontendInstall(args[1:])
	case "publish":
		return runFrontendPublish(args[1:])
	case "stage-archive":
		return runFrontendStageArchive(args[1:])
	case "adopt-archive":
		return runFrontendAdoptArchive(args[1:])
	case "list":
		return runFrontendList(args[1:])
	case "path":
		return runFrontendPath(args[1:])
	case "doctor":
		return runFrontendDoctor(args[1:])
	case "-h", "--help", "help":
		frontendUsage()
		return nil
	default:
		frontendUsage()
		return errAlreadyPrinted
	}
}

func frontendUsage() {
	fmt.Fprintln(os.Stderr, `usage: soroq frontend <subcommand> [flags]

subcommands:
  install  download, verify (signature + archive sha256/size), and install a Soroq Flutter frontend
  publish  operator: stage the archive (or name a staged one), verify it, then sign + PUT the manifest
  stage-archive  operator: upload an archive to its verified content-addressed registry URL (publishes nothing)
  adopt-archive  operator: have the registry copy, verified, a registered version's archive (publishes nothing)
  use-candidate  activate a LOCAL UNSIGNED candidate frontend (--restore to go back)
  list     list installed frontends under ~/.soroq/frontends/
  path     print the resolved installed frontend bin/flutter
  doctor   verify the installed frontend (revision, soroq_metadata.dart, recorded hash)`)
}

// --- paths ---

func frontendsRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".soroq", "frontends"), nil
}

func frontendVersionDir(version string) (string, error) {
	if strings.TrimSpace(version) == "" || strings.Contains(version, "/") || strings.Contains(version, "..") {
		return "", fmt.Errorf("invalid frontend version %q", version)
	}
	root, err := frontendsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, version), nil
}

func activeFrontendPath() (string, error) {
	root, err := frontendsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "active.json"), nil
}

func loadActiveFrontend() (activeFrontend, bool, error) {
	path, err := activeFrontendPath()
	if err != nil {
		return activeFrontend{}, false, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return activeFrontend{}, false, nil
	}
	if err != nil {
		return activeFrontend{}, false, err
	}
	var a activeFrontend
	if err := json.Unmarshal(b, &a); err != nil {
		return activeFrontend{}, false, err
	}
	return a, strings.TrimSpace(a.Version) != "", nil
}

func recordActiveFrontend(a activeFrontend) error {
	path, err := activeFrontendPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// resolveInstalledFrontendFlutterBin returns the bin/flutter of the recorded active frontend install, or
// ("", nil) when none is installed. It re-derives the path from the version dir (robust to a moved bin) and
// falls back to the recorded absolute FlutterBin.
func resolveInstalledFrontendFlutterBin() (string, error) {
	active, ok, err := loadActiveFrontend()
	if err != nil || !ok {
		return "", err
	}
	candidates := []string{}
	if versionDir, err := frontendVersionDir(active.Version); err == nil {
		candidates = append(candidates,
			filepath.Join(versionDir, defaultFrontendSubdir, "bin", "flutter"))
	}
	if strings.TrimSpace(active.FlutterBin) != "" {
		candidates = append(candidates, active.FlutterBin)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", nil
}

// parseFrontendManifest unmarshals + sanity-checks the signed soroq.frontend.v1 manifest bytes.
func parseFrontendManifest(b []byte) (frontendManifest, error) {
	var m frontendManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("parse frontend manifest: %w", err)
	}
	if m.Schema != frontendManifestSchema {
		return m, fmt.Errorf("frontend manifest schema %q != %q", m.Schema, frontendManifestSchema)
	}
	if strings.TrimSpace(m.SoroqFrontendVersion) == "" {
		return m, fmt.Errorf("frontend manifest missing soroq_frontend_version")
	}
	return m, nil
}

// checkFrontendIdentity refuses a manifest that IDENTIFIES NOTHING. It no longer compares against a
// revision compiled into the CLI.
//
// It used to require flutter_revision == expectedFlutterRevision (3.44.2). That made the accept list one
// release wide: a correctly signed Flutter 3.44.9 frontend could not install, and every future matrix
// version needed a CLI rebuild -- the same defect that had to be fixed for toolchains.
//
// The signature over this manifest is verified against the pinned key BEFORE any field here is read, so
// the publisher has asserted this identity. What the CLI still owes is (a) that the assertion is
// well-formed, and (b) that the tree actually shipped matches it -- verifyFrontendTreeMatchesManifest,
// run after extraction and before the cache swap. Dropping (a) would let the tree check compare blanks.
func checkFrontendIdentity(m frontendManifest) error {
	// It used to require flutter_revision == expectedFlutterRevision (3.44.2). That made the accept list
	// one revision long, which is precisely what catalog v2 exists to end: the matrix pins 3.44.2 and
	// 3.44.9 for iOS simultaneously, and an equality check refuses whichever the CLI was not built
	// against. The signature over this manifest has already been checked against the pinned key, so what
	// remains to refuse is a manifest that identifies nothing or pairs with nothing.
	if err := checkRevisionWellFormed("flutter_revision", m.FlutterRevision, true); err != nil {
		return fmt.Errorf("frontend manifest: %w", err)
	}
	// dart_revision must be a commit SHA, EXCEPT for the enumerated legacy artifacts that predate that
	// convention (see dart_revision_compat.go). The exemption is keyed on this manifest's own immutable
	// version AND the exact value it declares, so it cannot widen to any other frontend.
	if err := checkRevisionWellFormed("dart_revision", m.DartRevision, true); err != nil {
		if !allowsLegacyNonSHADartRevision(m.SoroqFrontendVersion, m.DartRevision) {
			return fmt.Errorf("frontend manifest: %w", err)
		}
	}
	if strings.TrimSpace(m.EngineRevision) == "" {
		return errors.New("frontend manifest declares no engine_revision, so it identifies no engine")
	}
	if len(m.CompatibleToolchainIDs) == 0 {
		return errors.New("frontend manifest lists no compatible_toolchain_ids; a frontend that pairs with nothing cannot be built against")
	}
	seen := map[string]bool{}
	for _, id := range m.CompatibleToolchainIDs {
		t := strings.TrimSpace(id)
		if t == "" {
			return errors.New("frontend manifest lists an empty compatible toolchain id")
		}
		if seen[t] {
			return fmt.Errorf("frontend manifest lists compatible toolchain %q twice", t)
		}
		seen[t] = true
	}
	return nil
}

// assertFrontendToolchainPair refuses a frontend/toolchain pair the publisher never declared compatible,
// BEFORE Flutter is invoked.
//
// A mismatched pair does not fail cleanly: the f74781f6 frontend_server compiling against a 6b182d2c
// engine dies inside kernelForProgram with a bare "Target kernel_snapshot_program failed: Exception" and
// an EMPTY app.dill -- minutes of build for an error that names neither artifact. Refusing up front turns
// that into one sentence naming both.
func assertFrontendToolchainPair(fm frontendManifest, tm cliManifest) error {
	want := strings.TrimSpace(tm.SoroqToolchainVersion)
	if want == "" {
		return errors.New("the selected toolchain manifest carries no version, so no pair can be checked")
	}
	found := false
	for _, id := range fm.CompatibleToolchainIDs {
		if strings.EqualFold(strings.TrimSpace(id), want) {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("frontend %q does not declare toolchain %q compatible (it declares: %s); "+
			"building this pair would fail inside the kernel compiler with an empty app.dill",
			fm.SoroqFrontendVersion, want, strings.Join(fm.CompatibleToolchainIDs, ", "))
	}
	// Declared compatibility is necessary but not sufficient: the two must also AGREE about what they
	// were built from, or a stale compatible_toolchain_ids entry would re-admit the very mismatch above.
	if !strings.EqualFold(strings.TrimSpace(fm.FlutterRevision), strings.TrimSpace(tm.FlutterRevision)) {
		return fmt.Errorf("frontend/toolchain flutter revision disagreement: frontend %q says %q, toolchain %q says %q",
			fm.SoroqFrontendVersion, short(fm.FlutterRevision), want, short(tm.FlutterRevision))
	}
	// The enumerated legacy pair (dart_revision_compat.go) declares the same Dart in two forms; only that
	// exact pair, with exactly those two values, is exempt -- the same rule validatePairIdentity applies.
	if !strings.EqualFold(strings.TrimSpace(fm.DartRevision), strings.TrimSpace(tm.DartRevision)) &&
		!allowsLegacyDartRevisionMismatch(fm.SoroqFrontendVersion, tm.SoroqToolchainVersion, fm.DartRevision, tm.DartRevision) {
		return fmt.Errorf("frontend/toolchain dart revision disagreement: frontend %q says %q, toolchain %q says %q",
			fm.SoroqFrontendVersion, short(fm.DartRevision), want, short(tm.DartRevision))
	}
	return nil
}

// verifyFrontendTreeMatchesManifest is what REPLACES the hardcoded revision pin.
//
// The CLI no longer decides which Flutter a frontend may carry, so it must instead prove the tree it
// extracted is the tree the signature describes. The archive SHA-256 already binds the BYTES; this binds
// their MEANING: the SDK's own git HEAD, bin/cache/dart-sdk/revision and bin/internal/engine.version must
// each equal what the signed manifest declares. Runs before the cache swap, and again on every offline
// re-verification of an installed SIGNED frontend.
func verifyFrontendTreeMatchesManifest(m frontendManifest, sdkDir string) error {
	engineMarker := filepath.Join("bin", "internal", "engine.version")
	wantDart := m.DartRevision
	dartWhat := "dart revision (bin/cache/dart-sdk/revision)"
	// One enumerated legacy artifact keeps its markers elsewhere / in another form; every marker is still
	// read and compared (legacy_frontend_tree_compat.go).
	if l, ok := legacyTreeLayoutFor(m); ok {
		engineMarker = filepath.FromSlash(l.engineMarker)
		wantDart = l.treeDartRevision
		dartWhat = "dart revision (bin/cache/dart-sdk/revision, legacy layout)"
	}
	flutterRev, dartRev, engineRev, err := frontendTreeRevisionsAt(sdkDir, engineMarker)
	if err != nil {
		return err
	}
	for _, c := range []struct{ what, manifest, tree string }{
		{"flutter revision", m.FlutterRevision, flutterRev},
		{dartWhat, wantDart, dartRev},
		{"engine revision (" + filepath.ToSlash(engineMarker) + ")", m.EngineRevision, engineRev},
	} {
		if !strings.EqualFold(strings.TrimSpace(c.manifest), strings.TrimSpace(c.tree)) {
			return fmt.Errorf("%s mismatch: signed manifest says %q, the extracted frontend tree says %q",
				c.what, short(c.manifest), short(c.tree))
		}
	}
	return nil
}

// frontendTreeRevisions reads the three revision markers the shipped Flutter SDK tree carries.
func frontendTreeRevisions(sdkDir string) (flutterRev, dartRev, engineRev string, err error) {
	return frontendTreeRevisionsAt(sdkDir, filepath.Join("bin", "internal", "engine.version"))
}

// frontendTreeRevisionsAt is frontendTreeRevisions with the engine marker's tree-relative path supplied.
func frontendTreeRevisionsAt(sdkDir, engineMarker string) (flutterRev, dartRev, engineRev string, err error) {
	readTrim := func(rel string) (string, error) {
		b, rerr := os.ReadFile(filepath.Join(sdkDir, rel))
		if rerr != nil {
			return "", fmt.Errorf("read %s from the extracted frontend: %w", rel, rerr)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if dartRev, err = readTrim(filepath.Join("bin", "cache", "dart-sdk", "revision")); err != nil {
		return "", "", "", err
	}
	if engineRev, err = readTrim(engineMarker); err != nil {
		return "", "", "", err
	}
	// The framework revision is the tree's own git HEAD; the archive ships self-contained git metadata.
	cmd := exec.Command("git", "-C", sdkDir, "rev-parse", "HEAD")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, gerr := cmd.Output()
	if gerr != nil {
		return "", "", "", fmt.Errorf("read the extracted frontend's flutter revision: %w: %s",
			gerr, strings.TrimSpace(stderr.String()))
	}
	flutterRev = strings.TrimSpace(string(out))
	return flutterRev, dartRev, engineRev, nil
}

// --- install ---

func runFrontendInstall(args []string) error {
	fs := flag.NewFlagSet("frontend install", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	apiBase := fs.String("api", defaultAPIBase(), "control plane base URL (registry)")
	force := fs.Bool("force", false, "clean reinstall even if a verified install exists")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	fs.Usage = func() {
		fmt.Fprintln(os.Stdout, `usage: soroq frontend install <version> --api https://api.soroq.dev [--force] [--json]

Downloads + verifies (Ed25519 signature against the pinned toolchain key, archive SHA-256 + size) and
installs the Soroq Flutter frontend under ~/.soroq/frontends/<version>/, then records it active so builds
auto-detect it (no SOROQ_FLUTTER_BIN). A verified existing install short-circuits; --force reinstalls.`)
	}
	version, rest := extractToolchainVersionArg(args)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if version == "" {
		version = strings.TrimSpace(fs.Arg(0))
	}
	if version == "" {
		return errors.New("usage: soroq frontend install <version> --api <base>")
	}
	versionDir, err := frontendVersionDir(version)
	if err != nil {
		return err
	}
	if err := restoreInterruptedInstallReplace(versionDir); err != nil {
		return err
	}

	// Cache hit path: re-verify the cached manifest signature offline + confirm bin/flutter is present.
	if !*force {
		if m, ok, err := reverifyInstalledFrontend(version, versionDir); err != nil {
			return fmt.Errorf("existing frontend %s failed re-verification: %w (re-run with --force to refetch)", version, err)
		} else if ok {
			if err := ensureActiveFrontend(version, versionDir, m); err != nil {
				return err
			}
			return reportFrontendInstall(version, versionDir, m, true, *jsonOut)
		}
	}

	base := strings.TrimRight(strings.TrimSpace(*apiBase), "/")
	if base == "" {
		base = defaultControlPlaneAPI
	}

	// 1. Fetch the manifest bytes (verbatim) + the detached signature. No credentials (public read).
	manifestBytes, err := httpGetBytes(base + "/v1/frontends/" + url.PathEscape(version))
	if err != nil {
		return fmt.Errorf("fetch frontend manifest: %w", err)
	}
	sigBytes, err := httpGetBytes(base + "/v1/frontends/" + url.PathEscape(version) + "/manifest.sig")
	if err != nil {
		return fmt.Errorf("fetch frontend manifest signature: %w", err)
	}
	sigHex := strings.TrimSpace(string(sigBytes))

	// 2. VERIFY the signature against the pinned toolchain pubkey (REFUSAL: bad signature).
	if err := signing.VerifyToolchainManifestSignature(manifestBytes, sigHex, pinnedToolchainPublicKeyHex()); err != nil {
		return fmt.Errorf("REFUSED: %w", err)
	}
	manifest, err := parseFrontendManifest(manifestBytes)
	if err != nil {
		return err
	}
	if manifest.SoroqFrontendVersion != version {
		return fmt.Errorf("REFUSED: manifest version %q does not match requested %q", manifest.SoroqFrontendVersion, version)
	}
	if err := checkFrontendIdentity(manifest); err != nil {
		return fmt.Errorf("REFUSED: %w", err)
	}
	if strings.TrimSpace(manifest.Archive.URL) == "" {
		return errors.New("REFUSED: signed manifest has no archive.url to download from")
	}
	if len(manifest.Archive.SHA256) != 64 {
		return errors.New("REFUSED: signed manifest archive.sha256 is not a 64-hex digest")
	}

	// 3. Stream the archive to a temp file (no 512MB cap; bounded memory) and VERIFY size + SHA-256 BEFORE
	//    extract (REFUSAL: mismatch). The archive is ~1 GB, so it is never held whole in memory.
	root, err := frontendsRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}

	if err := requireSignedArchiveSize("frontend", manifest.Archive.CompressedBytes); err != nil {
		return err
	}

	// Preflight (STDERR): print size/dest and ABORT before downloading if the target filesystem lacks
	// the PEAK footprint (temp archive + extracted temp dir). Runs BEFORE any byte is fetched.
	if err := runInstallPreflight(preflightInfo{
		label:             "frontend",
		version:           version,
		destDir:           versionDir,
		checkDir:          root,
		compressedBytes:   manifest.Archive.CompressedBytes,
		uncompressedBytes: manifest.Archive.UncompressedBytes,
		force:             *force,
	}); err != nil {
		return err
	}

	tmpArchivePath, err := archivePartialPath(root, manifest.Archive.SHA256)
	if err != nil {
		return err
	}
	removeAbandonedArchivePartials(root, tmpArchivePath, time.Now())
	tmpArchive, err := os.OpenFile(tmpArchivePath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	// The partial file outlives this process ONLY when the transfer itself failed: then it is a good
	// prefix and the next run resumes it. Once the download has ended — verified, refused, or used —
	// it is removed.
	keepPartial := false
	defer func() {
		if !keepPartial {
			_ = os.Remove(tmpArchivePath)
		}
	}()
	// Banner + live progress go to STDERR only (never STDOUT), and progress is suppressed under --json or
	// a non-TTY so machine output on stdout is never corrupted.
	live := stderrIsTTY() && !*jsonOut
	fmt.Fprintf(os.Stderr, "Downloading frontend archive (%s, %s)…\n", manifest.SoroqFrontendVersion, humanBytes(manifest.Archive.CompressedBytes))
	prog := newProgressReporter(manifest.Archive.CompressedBytes, live)
	gotSHA, gotSize, err := streamDownloadToFile(manifest.Archive.URL, tmpArchive, prog)
	tmpArchive.Close()
	if err != nil {
		keepPartial = true
		return fmt.Errorf("download frontend archive: %w", err)
	}
	prog.finish()
	if want := manifest.Archive.CompressedBytes; gotSize != want {
		return fmt.Errorf("REFUSED: frontend archive size mismatch: manifest=%d downloaded=%d bytes (from %s)", want, gotSize, manifest.Archive.URL)
	}
	if !strings.EqualFold(gotSHA, strings.TrimSpace(manifest.Archive.SHA256)) {
		return fmt.Errorf("REFUSED: frontend archive sha256 mismatch: manifest=%s downloaded=%s", manifest.Archive.SHA256, gotSHA)
	}

	// 4. Extract atomically (temp sibling dir -> verify -> rename). untarGzReader streams from the file.
	if err := extractFrontendArchive(tmpArchivePath, versionDir, manifest, manifestBytes, sigHex); err != nil {
		return err
	}

	// 5. Clear the macOS quarantine xattr on the extracted bin so the frontend's binaries run.
	clearQuarantine(filepath.Join(versionDir, manifest.subdir(), "bin"))

	// 6. Record active so resolveSoroqFlutterBin auto-detects it (no SOROQ_FLUTTER_BIN needed).
	if err := ensureActiveFrontend(version, versionDir, manifest); err != nil {
		return err
	}
	return reportFrontendInstall(version, versionDir, manifest, false, *jsonOut)
}

// reverifyInstalledFrontend re-verifies an already-installed frontend OFFLINE: the cached manifest signature
// against the pinned key + bin/flutter present. Returns (manifest, true, nil) on a clean hit.
func reverifyInstalledFrontend(version, versionDir string) (frontendManifest, bool, error) {
	manifestPath := filepath.Join(versionDir, "manifest.json")
	if _, err := os.Stat(manifestPath); errors.Is(err, os.ErrNotExist) {
		return frontendManifest{}, false, nil
	}
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return frontendManifest{}, false, err
	}
	sigBytes, err := os.ReadFile(filepath.Join(versionDir, "manifest.sig"))
	if err != nil {
		// A CANDIDATE frontend is local and unsigned by construction (see `soroq frontend
		// use-candidate`), so there is no detached signature to verify. Requiring one here made every
		// release against a candidate fail at baseline persistence, AFTER a full successful build.
		//
		// It is still verified, just against what a candidate actually asserts: the manifest must
		// declare candidate:true and signed:false. A manifest that claims to be signed but has no
		// signature is a contradiction and stays refused, and a signed frontend missing its signature
		// is still an error -- neither is silently downgraded.
		if cm, cerr := verifyCandidateFrontend(versionDir); cerr == nil {
			manifest, perr := parseFrontendManifest(manifestBytes)
			if perr != nil {
				return frontendManifest{}, false, perr
			}
			fmt.Fprintf(os.Stderr,
				"soroq: frontend %s is an UNSIGNED CANDIDATE (patchset %s); provenance is recorded as candidate\n",
				cm.Version, short(cm.PatchsetSHA256))
			return manifest, true, nil
		}
		return frontendManifest{}, false, fmt.Errorf("read cached manifest.sig: %w", err)
	}
	if err := signing.VerifyToolchainManifestSignature(manifestBytes, strings.TrimSpace(string(sigBytes)), pinnedToolchainPublicKeyHex()); err != nil {
		return frontendManifest{}, false, err
	}
	manifest, err := parseFrontendManifest(manifestBytes)
	if err != nil {
		return frontendManifest{}, false, err
	}
	if err := checkFrontendIdentity(manifest); err != nil {
		return frontendManifest{}, false, err
	}
	// The cached tree must still agree with its cached signed manifest. A cache edited after install is
	// exactly what an offline re-verification exists to catch. Only the SIGNED path reaches here -- the
	// candidate branch above returns early, because a candidate is a deliberately modified local tree.
	if err := verifyFrontendTreeMatchesManifest(manifest, filepath.Join(versionDir, manifest.subdir())); err != nil {
		return frontendManifest{}, false, err
	}
	binPath := filepath.Join(versionDir, manifest.subdir(), "bin", "flutter")
	if info, err := os.Stat(binPath); err != nil || info.IsDir() {
		return frontendManifest{}, false, fmt.Errorf("installed frontend missing %s", binPath)
	}
	return manifest, true, nil
}

func ensureActiveFrontend(version, versionDir string, m frontendManifest) error {
	return recordActiveFrontend(activeFrontend{
		Version:       version,
		FlutterBin:    filepath.Join(versionDir, m.subdir(), "bin", "flutter"),
		ArchiveSHA256: strings.ToLower(strings.TrimSpace(m.Archive.SHA256)),
		InstalledAt:   time.Now().UTC(),
	})
}

// extractFrontendArchive streams the tar.gz file into versionDir atomically (temp sibling + rename), then
// writes the verbatim manifest.json + manifest.sig alongside. Verifies bin/flutter + soroq_metadata.dart
// landed. Writes ONLY under ~/.soroq/frontends/<version>/.
func extractFrontendArchive(archivePath, versionDir string, m frontendManifest, manifestBytes []byte, sigHex string) error {
	root, err := frontendsRoot()
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(root, ".tmp-install-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := untarGzReader(f, tmpDir); err != nil {
		return fmt.Errorf("extract frontend archive: %w", err)
	}

	subdir := m.subdir()
	binFlutter := filepath.Join(tmpDir, subdir, "bin", "flutter")
	if info, err := os.Stat(binFlutter); err != nil || info.IsDir() {
		return fmt.Errorf("extracted frontend archive is missing %s/bin/flutter", subdir)
	}
	metadataDart := filepath.Join(tmpDir, subdir, "packages", "flutter_tools", "lib", "src", "soroq_metadata.dart")
	if _, err := os.Stat(metadataDart); err != nil {
		return fmt.Errorf("extracted frontend archive is missing the Soroq asset bundler (%s/packages/flutter_tools/lib/src/soroq_metadata.dart): %w", subdir, err)
	}

	if err := os.WriteFile(filepath.Join(tmpDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "manifest.sig"), []byte(sigHex), 0o644); err != nil {
		return err
	}

	// THE EXTRACTED TREE MUST BE THE TREE THE SIGNATURE DESCRIBES. This is what replaced the hardcoded
	// flutter-revision pin, so it runs BEFORE the swap: a disagreeing tree never reaches the cache.
	if err := verifyFrontendTreeMatchesManifest(m, filepath.Join(tmpDir, subdir)); err != nil {
		return fmt.Errorf("REFUSED: %w", err)
	}

	if err := replaceInstalledDir(tmpDir, versionDir); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func reportFrontendInstall(version, versionDir string, m frontendManifest, cacheHit bool, jsonOut bool) error {
	binPath := filepath.Join(versionDir, m.subdir(), "bin", "flutter")
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"soroq_frontend_version": version,
			"install_dir":            versionDir,
			"flutter_bin":            binPath,
			"cache_hit":              cacheHit,
			"flutter_revision":       m.FlutterRevision,
			"dart_revision":          m.DartRevision,
			"engine_revision":        m.EngineRevision,
		})
	}
	if cacheHit {
		fmt.Fprintf(os.Stdout, "Frontend %s already installed (verified)\n", version)
	} else {
		fmt.Fprintf(os.Stdout, "Installed frontend %s\n", version)
	}
	fmt.Fprintf(os.Stdout, "  install:  %s\n", versionDir)
	fmt.Fprintf(os.Stdout, "  flutter:  %s\n", binPath)
	fmt.Fprintf(os.Stdout, "  revision: flutter=%s dart=%s engine=%s\n", short(m.FlutterRevision), m.DartRevision, short(m.EngineRevision))
	fmt.Fprintln(os.Stdout, "  active:   builds will auto-detect this frontend (no SOROQ_FLUTTER_BIN)")
	return nil
}

// --- path / list ---

func runFrontendPath(args []string) error {
	fs := flag.NewFlagSet("frontend path", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	fs.Usage = func() { fmt.Fprintln(os.Stdout, `usage: soroq frontend path`) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// VALIDATE BEFORE ANY SIDE EFFECT. Go's flag package stops at the first non-flag
	// argument and leaves the rest in fs.Args(). A command that never reads them accepts
	// any number of words and silently ignores them -- and, worse, every flag AFTER such a
	// word is never parsed at all.
	if err := refuseUnconsumedArguments("frontend path", fs.Args(), nil); err != nil {
		return err
	}
	bin, err := resolveInstalledFrontendFlutterBin()
	if err != nil {
		return err
	}
	if bin == "" {
		return errors.New("no frontend installed; run `soroq frontend install <version> --api <base>`")
	}
	fmt.Fprintln(os.Stdout, bin)
	return nil
}

func runFrontendList(args []string) error {
	fs := flag.NewFlagSet("frontend list", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	fs.Usage = func() { fmt.Fprintln(os.Stdout, `usage: soroq frontend list [--json]`) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// VALIDATE BEFORE ANY SIDE EFFECT. Go's flag package stops at the first non-flag
	// argument and leaves the rest in fs.Args(). A command that never reads them accepts
	// any number of words and silently ignores them -- and, worse, every flag AFTER such a
	// word is never parsed at all.
	if err := refuseUnconsumedArguments("frontend list", fs.Args(), nil); err != nil {
		return err
	}
	root, err := frontendsRoot()
	if err != nil {
		return err
	}
	active, _, _ := loadActiveFrontend()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		entries = nil
	} else if err != nil {
		return err
	}
	type listed struct {
		Version        string `json:"version"`
		Dir            string `json:"dir"`
		Active         bool   `json:"active"`
		SignatureValid bool   `json:"signature_valid"`
		Note           string `json:"note,omitempty"`
	}
	// AN EMPTY LIST IS `[]`, NOT `null`. A nil slice marshals to `null`, and a consumer that does
	// `for x in result` then fails on a machine where nothing is installed -- the exact machine a
	// first run happens on. The command declares JSON; an empty array is what "no entries" looks like.
	out := []listed{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		versionDir := filepath.Join(root, e.Name())
		l := listed{Version: e.Name(), Dir: versionDir, Active: e.Name() == active.Version}
		if _, ok, err := reverifyInstalledFrontend(e.Name(), versionDir); err != nil {
			l.Note = err.Error()
		} else if ok {
			l.SignatureValid = true
		} else {
			l.Note = "incomplete install"
		}
		out = append(out, l)
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(out) == 0 {
		fmt.Fprintf(os.Stdout, "No frontends installed under %s\n", root)
		fmt.Fprintln(os.Stdout, "  install one: soroq frontend install <version> --api <base>")
		return nil
	}
	fmt.Fprintf(os.Stdout, "Installed frontends (%s):\n", root)
	for _, l := range out {
		marker := "✓"
		if !l.SignatureValid {
			marker = "✗"
		}
		active := ""
		if l.Active {
			active = "  (active)"
		}
		fmt.Fprintf(os.Stdout, "  %s %s%s\n", marker, l.Version, active)
		if l.Note != "" {
			fmt.Fprintf(os.Stdout, "      note: %s\n", l.Note)
		}
	}
	return nil
}

// --- doctor ---

func runFrontendDoctor(args []string) error {
	fs := flag.NewFlagSet("frontend doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	fs.Usage = func() { fmt.Fprintln(os.Stdout, `usage: soroq frontend doctor [--json]`) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	// VALIDATE BEFORE ANY SIDE EFFECT. Go's flag package stops at the first non-flag
	// argument and leaves the rest in fs.Args(). A command that never reads them accepts
	// any number of words and silently ignores them -- and, worse, every flag AFTER such a
	// word is never parsed at all.
	if err := refuseUnconsumedArguments("frontend doctor", fs.Args(), nil); err != nil {
		return err
	}
	report := doctorReport{}
	report.Checks = append(report.Checks, frontendInstalledCheck())

	okCount := 0
	for _, c := range report.Checks {
		switch c.Status {
		case "warn":
			report.Warnings++
		case "error":
			report.Errors++
		case "ok":
			okCount++
		}
	}
	report.OK = report.Errors == 0

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
		if report.Errors > 0 {
			return errAlreadyPrinted
		}
		return nil
	}
	fmt.Fprintln(os.Stdout, "soroq frontend doctor")
	fmt.Fprintln(os.Stdout)
	for _, c := range report.Checks {
		fmt.Fprintf(os.Stdout, "%s %s", doctorIcon(c.Status), c.Name)
		if c.Message != "" {
			fmt.Fprintf(os.Stdout, ": %s", c.Message)
		}
		fmt.Fprintln(os.Stdout)
		if c.Fix != "" {
			fmt.Fprintf(os.Stdout, "   → %s\n", c.Fix)
		}
	}
	fmt.Fprintf(os.Stdout, "\n%d ok, %d warning(s), %d error(s)\n", okCount, report.Warnings, report.Errors)
	if report.Errors > 0 {
		return errAlreadyPrinted
	}
	return nil
}

// frontendInstalledCheck HARD-FAILS when no frontend is installed, and verifies the installed one: cached
// signature, `bin/flutter --version` revision == pinned f74781f621, soroq_metadata.dart present, and the
// recorded active archive sha matches the cached manifest.
func frontendInstalledCheck() doctorCheck {
	active, ok, err := loadActiveFrontend()
	if err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: err.Error()}
	}
	if !ok {
		return doctorCheck{
			Name:    "Soroq Flutter frontend",
			Status:  "error",
			Message: "no frontend installed",
			Fix:     "soroq frontend install <version> --api " + defaultControlPlaneAPI,
		}
	}
	versionDir, err := frontendVersionDir(active.Version)
	if err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: err.Error()}
	}
	manifest, valid, err := reverifyInstalledFrontend(active.Version, versionDir)
	if err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: "verification failed: " + err.Error(),
			Fix: "soroq frontend install " + active.Version + " --force --api " + defaultControlPlaneAPI}
	}
	if !valid {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: "install incomplete",
			Fix: "soroq frontend install " + active.Version + " --force --api " + defaultControlPlaneAPI}
	}
	if !strings.EqualFold(strings.ToLower(strings.TrimSpace(manifest.Archive.SHA256)), strings.ToLower(strings.TrimSpace(active.ArchiveSHA256))) {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error",
			Message: "recorded active archive sha does not match the cached manifest"}
	}
	binPath := filepath.Join(versionDir, manifest.subdir(), "bin", "flutter")
	metadataDart := filepath.Join(versionDir, manifest.subdir(), "packages", "flutter_tools", "lib", "src", "soroq_metadata.dart")
	if _, err := os.Stat(metadataDart); err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error",
			Message: "missing the Soroq asset bundler soroq_metadata.dart"}
	}
	rev, err := flutterRevisionOf(binPath)
	if err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: "bin/flutter --version failed: " + err.Error()}
	}
	// Compared against THIS FRONTEND'S OWN SIGNED MANIFEST, not a revision compiled into the CLI. The
	// constant was 3.44.2, so doctor reported a correctly signed 3.44.9 frontend as broken.
	if !strings.HasPrefix(strings.TrimSpace(rev), strings.TrimSpace(short(manifest.FlutterRevision))) {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error",
			Message: fmt.Sprintf("bin/flutter revision %s != the signed manifest's %s", short(rev), short(manifest.FlutterRevision))}
	}
	if err := verifyFrontendTreeMatchesManifest(manifest, filepath.Join(versionDir, manifest.subdir())); err != nil {
		return doctorCheck{Name: "Soroq Flutter frontend", Status: "error", Message: err.Error(),
			Fix: "soroq frontend install " + active.Version + " --force --api " + defaultControlPlaneAPI}
	}
	return doctorCheck{Name: "Soroq Flutter frontend", Status: "ok",
		Message: fmt.Sprintf("%s installed + signature-valid + revision %s (%s)", active.Version, short(rev), binPath)}
}

// flutterRevisionOf runs `<binPath> --version --machine` and returns the frameworkRevision. Falls back to
// parsing the plain `--version` output. Never mutates any Flutter install.
func flutterRevisionOf(binPath string) (string, error) {
	cmd := exec.Command(binPath, "--version", "--machine")
	out, err := cmd.Output()
	if err == nil {
		var parsed struct {
			FrameworkRevision string `json:"frameworkRevision"`
		}
		if json.Unmarshal(out, &parsed) == nil && strings.TrimSpace(parsed.FrameworkRevision) != "" {
			return parsed.FrameworkRevision, nil
		}
	}
	// The installed frontend ships its .git, so the FULL revision is authoritative from git. Prefer it
	// over the plain `flutter --version` text below, which prints a SHORTENED revision (e.g. f74781f621)
	// and caused a one-time first-run false negative in `frontend doctor` right after install.
	if root := filepath.Dir(filepath.Dir(binPath)); strings.TrimSpace(root) != "" {
		if gitOut, gerr := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output(); gerr == nil {
			if rev := strings.TrimSpace(string(gitOut)); rev != "" {
				return rev, nil
			}
		}
	}
	cmd = exec.Command(binPath, "--version")
	out, err2 := cmd.CombinedOutput()
	if err2 != nil {
		if err != nil {
			return "", fmt.Errorf("%v; %v", err, err2)
		}
		return "", err2
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Framework") && strings.Contains(line, "revision") {
			fields := strings.Fields(line)
			for i, f := range fields {
				if f == "revision" && i+1 < len(fields) {
					return fields[i+1], nil
				}
			}
		}
	}
	return "", errors.New("could not parse flutter revision from --version output")
}

// --- low-level helpers ---

// streamDownloadToFile streams rawURL into dst (following redirects, no size cap), returning the sha256
// (hex) + byte count. Bytes are never buffered whole in memory. An optional progress sink (a
// *progressReporter, or nil) is added to the MultiWriter so callers can report live download progress to
// STDERR; it never affects the hash or the returned byte count.
//
// RESUMING. Frontends are 0.6-1.8 GB and a long download over a slow link drops. Instead of starting
// over, a failed attempt is retried with `Range: bytes=<written>-` and the new bytes are appended; the
// running sha256 continues over them, so the result is still the hash of the whole file and the caller's
// check against the signed manifest is unchanged. A server that ignores the range (200) or answers with
// a range starting anywhere else is not trusted to line up: the file is truncated and the download starts
// again from byte 0.
//
// ACROSS PROCESSES. Whatever dst already holds is treated the same way: the caller opens a file named
// after the archive's sha256 (archivePartialPath), so its contents are an earlier run's prefix of this
// very archive. They are hashed and the download continues from their end. A prefix that is wrong is
// caught where every other corruption is, by the caller's sha256 check, which then deletes the file.
//
// STALLS. A socket that stops delivering is not an error the kernel reports for hours. Every phase has
// its own deadline (archiveDownloadTimeouts) and the body has an IDLE deadline rather than a total one:
// a 700 MB download at 100 KB/s is slow, progressing and fine; sixty seconds without a single byte is
// a dead connection, and is retried like any other drop.
func streamDownloadToFile(rawURL string, dst *os.File, progress io.Writer) (string, int64, error) {
	h := sha256.New()
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	resumed := []io.Writer{h}
	if progress != nil {
		resumed = append(resumed, progress)
	}
	written, err := io.Copy(io.MultiWriter(resumed...), dst)
	if err != nil {
		return "", 0, err
	}
	if written > 0 {
		fmt.Fprintf(os.Stderr, "resuming an earlier download at %s\n", humanBytes(written))
	}
	var lastErr error
	restart := func() error {
		if err := dst.Truncate(0); err != nil {
			return err
		}
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h = sha256.New()
		written = 0
		if p, ok := progress.(*progressReporter); ok {
			p.reset()
		}
		return nil
	}
	client := newArchiveDownloadClient()
	defer client.CloseIdleConnections()
	// attempt counts consecutive attempts that got the file NO FURTHER than it had already been. One
	// that did puts it back to 1: a link that drops every hundred megabytes is making progress and
	// will finish, and must not be abandoned for having dropped six times along the way. Progress is
	// measured against the furthest point reached, not against bytes received, so a server that keeps
	// restarting from byte 0 and failing at the same place still runs out of attempts.
	furthest := written
	for attempt := 1; attempt <= archiveDownloadAttempts; {
		if lastErr != nil {
			fmt.Fprintf(os.Stderr, "download interrupted (%v); resuming at %s (attempt %d of %d)\n",
				lastErr, humanBytes(written), attempt, archiveDownloadAttempts)
			time.Sleep(archiveDownloadBackoff(attempt))
		}
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			return "", 0, err
		}
		if written > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", written))
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			attempt++
			continue
		}
		switch {
		case resp.StatusCode == http.StatusPartialContent && written > 0 &&
			strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", written)):
			// Resumed exactly where we stopped.
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			if written > 0 {
				if err := restart(); err != nil {
					resp.Body.Close()
					cancel()
					return "", 0, err
				}
			}
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			cancel()
			msg := strings.TrimSpace(string(body))
			if msg == "" {
				msg = resp.Status
			}
			lastErr = fmt.Errorf("GET %s: %s", rawURL, msg)
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				return "", 0, lastErr // a 4xx will not fix itself
			}
			if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				// Nothing lies past what is already on disk when the file on disk is the whole
				// archive: an earlier run finished the download and died before using it.
				if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok && written > 0 && total == written {
					return hex.EncodeToString(h.Sum(nil)), written, nil
				}
				if err := restart(); err != nil {
					return "", 0, err
				}
			}
			attempt++
			continue
		}
		writers := []io.Writer{dst, h}
		if progress != nil {
			writers = append(writers, progress)
		}
		body := newIdleTimeoutReader(resp.Body, archiveDownloadTimeouts.IdleRead, cancel)
		n, err := io.Copy(io.MultiWriter(writers...), body)
		stalled := body.stop()
		resp.Body.Close()
		cancel()
		written += n
		if err == nil {
			return hex.EncodeToString(h.Sum(nil)), written, nil
		}
		if stalled {
			err = fmt.Errorf("the server sent nothing for %s", archiveDownloadTimeouts.IdleRead)
		}
		lastErr = err
		if written > furthest {
			furthest = written
			attempt = 1
		} else {
			attempt++
		}
	}
	return "", written, fmt.Errorf("download failed after %d attempts: %w", archiveDownloadAttempts, lastErr)
}

// archiveDownloadAttempts bounds retries that make no progress: enough to ride out a flaky link, few
// enough that a download that cannot succeed fails in minutes rather than hours.
const archiveDownloadAttempts = 6

// archiveDownloadTimeouts are the deadlines of one download attempt. There is deliberately no deadline
// on the whole transfer. A variable so tests can make a stall take milliseconds.
var archiveDownloadTimeouts = struct {
	Dial, TLSHandshake, ResponseHeader, IdleRead time.Duration
}{
	Dial:           30 * time.Second,
	TLSHandshake:   30 * time.Second,
	ResponseHeader: 60 * time.Second,
	IdleRead:       60 * time.Second,
}

func newArchiveDownloadClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: archiveDownloadTimeouts.Dial, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   archiveDownloadTimeouts.TLSHandshake,
		ResponseHeaderTimeout: archiveDownloadTimeouts.ResponseHeader,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
}

// idleTimeoutReader aborts a response body that delivers nothing for timeout. Every byte that arrives
// pushes the deadline out again, so the limit is on silence, never on the length of the download.
type idleTimeoutReader struct {
	body    io.Reader
	timeout time.Duration
	timer   *time.Timer
	stalled atomic.Bool
}

// newIdleTimeoutReader arms the deadline; abort must make a blocked Read on body return (it cancels
// the request's context).
func newIdleTimeoutReader(body io.Reader, timeout time.Duration, abort func()) *idleTimeoutReader {
	r := &idleTimeoutReader{body: body, timeout: timeout}
	r.timer = time.AfterFunc(timeout, func() {
		r.stalled.Store(true)
		abort()
	})
	return r
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

// stop disarms the deadline and reports whether it fired.
func (r *idleTimeoutReader) stop() bool {
	r.timer.Stop()
	return r.stalled.Load()
}

// contentRangeTotal reads the total length from an unsatisfied-range header, `bytes */<total>`.
func contentRangeTotal(header string) (int64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes */")
	if !ok {
		return 0, false
	}
	total, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

// archivePartialPath is where a download of the archive with this sha256 is kept while incomplete:
// <root>/<sha256>.part. The name is the archive's identity, so a later run — of any version being
// installed — resumes exactly the bytes it needs and never another archive's. It is a regular file,
// which every listing of the cache root already skips.
func archivePartialPath(root, archiveSHA256 string) (string, error) {
	sum := strings.ToLower(strings.TrimSpace(archiveSHA256))
	if decoded, err := hex.DecodeString(sum); err != nil || len(decoded) != sha256.Size {
		return "", fmt.Errorf("REFUSED: manifest archive sha256 %q is not a sha256", archiveSHA256)
	}
	return filepath.Join(root, sum+".part"), nil
}

// archivePartialMaxAge is how long an untouched partial download is worth keeping. A partial is only
// ever resumed by installing the same archive again; one nobody came back for in a week belongs to a
// version the catalog has moved past, and would otherwise hold up to 1.8 GB for ever.
const archivePartialMaxAge = 7 * 24 * time.Hour

// removeAbandonedArchivePartials deletes partial downloads in root, other than keep, that have not
// been written to for archivePartialMaxAge. Only files this CLI names (<sha256>.part) are touched.
func removeAbandonedArchivePartials(root, keep string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		sum, isPartial := strings.CutSuffix(entry.Name(), ".part")
		if !isPartial || path == keep || !entry.Type().IsRegular() {
			continue
		}
		if decoded, err := hex.DecodeString(sum); err != nil || len(decoded) != sha256.Size {
			continue
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > archivePartialMaxAge {
			_ = os.Remove(path)
		}
	}
}

// installReplacedDirPrefix marks the previous install while its replacement is being moved into place.
// Dot-prefixed, like .tmp-install-*, so no listing of the cache root reports it as a version.
const installReplacedDirPrefix = ".replaced-"

func installReplacedDir(versionDir string) string {
	return filepath.Join(filepath.Dir(versionDir), installReplacedDirPrefix+filepath.Base(versionDir))
}

// renameInstallDir is os.Rename; a variable so a test can fail the second rename of a replace.
var renameInstallDir = os.Rename

// replaceInstalledDir moves a verified newDir into place at versionDir. The previous install is renamed
// aside first and deleted only after the new one is in place, so at every instant one complete install
// exists on disk: remove-then-rename left a window, minutes long on a 1.8 GB tree, in which a crash or
// Ctrl-C left the developer with nothing installed and a build that could not run.
func replaceInstalledDir(newDir, versionDir string) error {
	if err := restoreInterruptedInstallReplace(versionDir); err != nil {
		return err
	}
	aside := installReplacedDir(versionDir)
	// With versionDir present, anything still aside is the remains of a replace that finished its
	// renames and died before cleaning up.
	if err := os.RemoveAll(aside); err != nil {
		return err
	}
	hadPrevious := true
	if err := os.Rename(versionDir, aside); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		hadPrevious = false
	}
	if err := renameInstallDir(newDir, versionDir); err != nil {
		if hadPrevious {
			if restoreErr := os.Rename(aside, versionDir); restoreErr != nil {
				return fmt.Errorf("%w (the previous install could not be put back and is at %s: %v)", err, aside, restoreErr)
			}
		}
		return err
	}
	if hadPrevious {
		return os.RemoveAll(aside)
	}
	return nil
}

// restoreInterruptedInstallReplace puts back an install that a replace renamed aside and never
// replaced (the process died between the two renames). Callers run it before asking whether a version
// is installed, so the interrupted install is found again instead of being downloaded again.
func restoreInterruptedInstallReplace(versionDir string) error {
	if _, err := os.Lstat(versionDir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	aside := installReplacedDir(versionDir)
	if _, err := os.Lstat(aside); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return os.Rename(aside, versionDir)
}

// archiveDownloadBackoff is the pause before attempt n (n >= 2): 2 s, 4 s, 8 s, ... capped at 30 s.
// A variable so tests can make it instant.
var archiveDownloadBackoff = func(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// untarGzReader extracts gzip'd tar bytes from r into dst, refusing any entry that would write outside
// dst. Streaming, so a ~1 GB archive is never held whole in memory. Shared by the frontend and toolchain
// installs: two extractors disagreeing about what a tar entry means is how a symlink ends up written as a
// regular file containing its own target path.
//
// Symlinks are REAL entries here, not an edge case. Flutter 3.44.9 ships engine/src, whose web_ui tests
// are symlinked; refusing type 2 outright rejected a correctly signed frontend after its full download.
// They are also the one entry type that can escape dst without a ".." in its own name -- a link to
// ../../.. followed by an entry writing through it -- so every link is required to resolve inside dst.
//
// That check is on the link's TEXT, and text is not enough: `l1 -> .` and `l1/l2 -> ..` each resolve
// inside dst lexically, yet an entry named `l2/x` is then written to dst's parent. So nothing is ever
// created THROUGH a link: every existing directory on the way to an entry must be a real directory
// (archivePathHasNoLinks), and a file entry replaces whatever is at its path rather than opening it,
// which would write into the target of a symlink or into every other name of a hardlinked file.
//
// The total written is capped (maxExtractedArchiveBytes): the compressed size is verified before
// extraction, but nothing else bounds what those bytes expand to.
func untarGzReader(r io.Reader, dst string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	// escapes reports whether a cleaned, dst-relative path leaves dst.
	escapes := func(p string) bool {
		return filepath.IsAbs(p) || p == ".." || strings.HasPrefix(p, ".."+string(filepath.Separator))
	}

	remaining := maxExtractedArchiveBytes
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// Archive-level PAX metadata describes the stream, not a file to create.
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		clean := filepath.Clean(hdr.Name)
		if escapes(clean) {
			return fmt.Errorf("refusing unsafe archive entry %q", hdr.Name)
		}
		if err := archivePathHasNoLinks(dst, filepath.Dir(clean)); err != nil {
			return fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
		}
		// Skip macOS AppleDouble sidecars (._name). A frontend archive tarred on macOS without
		// COPYFILE_DISABLE carries a `._foo` metadata file next to every `foo`; git in particular chokes
		// on `.git/objects/pack/._pack-*.idx` (it parses the AppleDouble blob as a pack index and aborts),
		// which breaks git-dependent flutter operations (e.g. `flutter build ios`). These files are never
		// wanted, so drop them on extract — the frontend runs from a clean tree regardless of how it was packed.
		if strings.HasPrefix(filepath.Base(clean), "._") {
			continue
		}
		target := filepath.Join(dst, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			// Replace, never open: O_TRUNC on an existing symlink writes into its target, and on a
			// hardlinked file it rewrites every other name the file has. O_EXCL then guarantees the
			// bytes go to a file this entry created.
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			// One byte past the allowance is enough to know the cap was crossed.
			written, err := io.Copy(out, io.LimitReader(tr, remaining+1))
			if err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			if remaining -= written; remaining < 0 {
				return fmt.Errorf("refusing archive: it expands to more than %d bytes (reached at %q)",
					maxExtractedArchiveBytes, hdr.Name)
			}
		case tar.TypeSymlink:
			// A symlink target is relative to the link's OWN directory, so that is where containment is
			// judged from. An absolute target escapes by definition.
			if filepath.IsAbs(hdr.Linkname) || escapes(filepath.Join(filepath.Dir(clean), hdr.Linkname)) {
				return fmt.Errorf("refusing archive symlink %q -> %q: it resolves outside the extraction root",
					hdr.Name, hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			// A re-extraction over a partial tree would otherwise fail on an existing link.
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			// A hardlink target is relative to the archive ROOT, not to the link's directory.
			linkClean := filepath.Clean(hdr.Linkname)
			if escapes(linkClean) {
				return fmt.Errorf("refusing archive hardlink %q -> %q: it resolves outside the extraction root",
					hdr.Name, hdr.Linkname)
			}
			// The source is reached without following a link, and must itself be a regular file: a
			// hardlink to a symlink, or to a file reached through one, names something outside dst.
			if err := archivePathHasNoLinks(dst, filepath.Dir(linkClean)); err != nil {
				return fmt.Errorf("refusing archive hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			source := filepath.Join(dst, linkClean)
			if info, err := os.Lstat(source); err != nil {
				return fmt.Errorf("refusing archive hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			} else if !info.Mode().IsRegular() {
				return fmt.Errorf("refusing archive hardlink %q -> %q: the target is not a regular file", hdr.Name, hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Link(source, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("refusing unsupported archive entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
}

// requireSignedArchiveSize refuses a signed manifest that does not state its archive's size (CAT-07).
// The size check after the download used to be skipped when compressed_bytes was 0, so a manifest
// without it got no length check at all. Every manifest Soroq has published states it, and both
// publish paths refuse one that does not, so a missing size is a malformed manifest, not an old one.
func requireSignedArchiveSize(label string, compressedBytes int64) error {
	if compressedBytes <= 0 {
		return fmt.Errorf("REFUSED: the signed %s manifest has no archive compressed_bytes (got %d); the download "+
			"could not be length-checked, so nothing was downloaded", label, compressedBytes)
	}
	return nil
}

// maxExtractedArchiveBytes caps what one archive may write. The largest archive Soroq ships, the
// frontend, expands to about 2.4 GB; the cap leaves room for that to grow several times over while
// still stopping an archive that would fill the disk. A variable so a test can reach it.
var maxExtractedArchiveBytes int64 = 32 << 30

// archivePathHasNoLinks checks that every EXISTING component of rel under root is a real directory.
// It uses Lstat, so a symlink is seen as a symlink rather than as what it points to. Components that
// do not exist yet are fine: MkdirAll creates them as real directories. root itself is not examined;
// it is the caller's own directory (and on macOS a temp root legitimately sits behind /var -> /private/var).
func archivePathHasNoLinks(root, rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%q is a symlink, and nothing is extracted through a link", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a directory", current)
		}
	}
	return nil
}

// clearQuarantine best-effort removes the macOS com.apple.quarantine xattr recursively so extracted binaries
// run without a Gatekeeper prompt/SIGKILL. No-op on non-darwin.
func clearQuarantine(dir string) {
	if runtime.GOOS != "darwin" {
		return
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return
	}
	_ = exec.Command("xattr", "-dr", "com.apple.quarantine", dir).Run()
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "unknown size"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
