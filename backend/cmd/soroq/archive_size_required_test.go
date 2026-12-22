package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"soroq/backend/internal/signing"
)

// CAT-07: a signed frontend manifest without compressed_bytes used to skip the length check after the
// download. It is now refused before a single archive byte is fetched.
func TestFrontendInstallRefusesManifestWithoutArchiveSize(t *testing.T) {
	seedB64 := usePinnedToolchainKey(t)
	seed, err := signing.DecodeToolchainSeed(seedB64)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signing.NewToolchainSignerFromSeed(seed, toolchainPinnedKeyID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SOROQ_FLUTTER_BIN", "")

	const version = "soroq-flutter-frontend-fixture-nosize"
	archive := buildFixtureFrontendArchive(t)
	sum := sha256.Sum256(archive)
	var archiveHits atomic.Int64
	var srv *httptest.Server
	manifest := func() ([]byte, string) {
		mb, _ := json.MarshalIndent(frontendManifest{
			Schema:                 frontendManifestSchema,
			SoroqFrontendVersion:   version,
			FlutterRevision:        fixtureFrontendFlutterRev,
			DartRevision:           fixtureFrontendDartRev,
			EngineRevision:         fixtureFrontendEngineRev,
			CompatibleToolchainIDs: []string{"soroq-ios-3.44.2-production"},
			SigningKeyID:           toolchainPinnedKeyID,
			Archive:                frontendManifestArchive{URL: srv.URL + "/archive", SHA256: hex.EncodeToString(sum[:])},
		}, "", "  ")
		sig, err := signer.SignToolchainManifest(mb)
		if err != nil {
			t.Fatal(err)
		}
		return mb, sig
	}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest.sig"):
			_, sig := manifest()
			fmt.Fprint(w, sig)
		case strings.HasSuffix(r.URL.Path, "/archive"):
			archiveHits.Add(1)
			_, _ = w.Write(archive)
		default:
			mb, _ := manifest()
			_, _ = w.Write(mb)
		}
	}))
	defer srv.Close()

	err = runFrontendInstall([]string{version, "--api", srv.URL, "--force"})
	if err == nil || !strings.Contains(err.Error(), "no archive compressed_bytes") {
		t.Fatalf("expected a refusal for the missing size, got: %v", err)
	}
	if archiveHits.Load() != 0 {
		t.Fatalf("the archive was downloaded %d time(s) before the refusal", archiveHits.Load())
	}
}

func TestRequireSignedArchiveSize(t *testing.T) {
	for _, n := range []int64{0, -1} {
		if err := requireSignedArchiveSize("frontend", n); err == nil {
			t.Fatalf("compressed_bytes %d was accepted", n)
		}
	}
	if err := requireSignedArchiveSize("frontend", 1); err != nil {
		t.Fatalf("a stated size was refused: %v", err)
	}
}
