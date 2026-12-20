package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"soroq/backend/internal/signing"
)

// The toolchain signing seed lives in backend/docker.env (owner decision, 2026-12-19). This pins it to the
// key the CLI and the control plane trust, so a rotation that updates one but not the other fails here
// instead of at publish time. The seed is read in-process only and never printed.
func TestDockerEnvToolchainSeedMatchesPinnedKey(t *testing.T) {
	f, err := os.Open(filepath.Join("..", "..", "docker.env"))
	if err != nil {
		t.Skipf("no backend/docker.env: %v", err)
	}
	defer f.Close()
	var raw string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "SOROQ_TOOLCHAIN_SIGNING_SEED="); ok {
			raw = v
		}
	}
	if raw == "" {
		t.Skip("backend/docker.env carries no SOROQ_TOOLCHAIN_SIGNING_SEED")
	}
	seed, err := signing.DecodeToolchainSeed(raw)
	if err != nil {
		t.Fatalf("docker.env SOROQ_TOOLCHAIN_SIGNING_SEED does not decode: %v", err)
	}
	signer, err := signing.NewToolchainSignerFromSeed(seed, toolchainPinnedKeyID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(signer.PublicKeyHex(), toolchainPinnedPublicKeyHex) {
		t.Fatalf("docker.env seed's public key %s is not the CLI-pinned %s", signer.PublicKeyHex(), toolchainPinnedPublicKeyHex)
	}
	if !strings.EqualFold(signer.PublicKeyHex(), signing.ProductionToolchainPublicKeyHex) {
		t.Fatalf("docker.env seed's public key %s is not the control plane's %s", signer.PublicKeyHex(), signing.ProductionToolchainPublicKeyHex)
	}
}
