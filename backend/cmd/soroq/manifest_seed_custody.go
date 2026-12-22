package main

// manifest_seed_custody.go decides when the project signing seed may be CREATED.
//
// The seed (.soroq/manifest_signing_key.seed) is gitignored, so a fresh clone or a CI runner has the
// project's soroq.yaml but not its seed. Creating a seed there used to be silent, and it is the one
// mistake that cannot be undone after the fact: builds already in the stores pin the OLD public key,
// so every patch signed with the new seed is refused on the device, long after the command that made
// the new seed reported success. A seed is therefore created only for a project that has never had
// one. Once the project commits to a key -- a project key pinned in soroq.yaml `manifest_trust`, or a
// registered release baseline under .soroq/releases/ -- a missing or different seed is a refusal.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"soroq/backend/internal/signing"
)

// manifestSeedCommitment is what a project already promises about its signing seed.
type manifestSeedCommitment struct {
	// pinnedKeys maps the base64url public key of every project-seed entry in soroq.yaml
	// manifest_trust to its key id.
	pinnedKeys map[string]string
	// baselines counts registered iOS release baselines (.soroq/releases/<runtime-id>/baseline.json),
	// each of which was built pinning the seed that existed at the time.
	baselines int
}

func (c manifestSeedCommitment) exists() bool { return len(c.pinnedKeys) > 0 || c.baselines > 0 }

// describe names the evidence, so the refusal says why Soroq believes a seed existed.
func (c manifestSeedCommitment) describe() string {
	var parts []string
	for publicKey, id := range c.pinnedKeys {
		parts = append(parts, fmt.Sprintf("soroq.yaml manifest_trust pins the project key %q (public key %s...)", id, shortDigest(publicKey)))
	}
	sort.Strings(parts)
	if c.baselines > 0 {
		parts = append(parts, fmt.Sprintf("%d registered release baseline(s) exist under .soroq/releases/", c.baselines))
	}
	return strings.Join(parts, "; ")
}

// readManifestSeedCommitment reads the project's commitment without writing anything. A project with
// no soroq.yaml and no baselines has none, which is what lets a first `soroq init` create the seed.
//
// Only the entries Soroq itself writes for the local seed count as pins: `<app_id>-project-signing`
// (soroq init) and `<app_id>-signing` (the scaffold for a soroq.yaml without manifest_trust). Hosted
// keys share the block but their private half lives on the control plane, so they say nothing about
// the local seed.
func readManifestSeedCommitment(projectDir string) (manifestSeedCommitment, error) {
	commitment := manifestSeedCommitment{pinnedKeys: map[string]string{}}
	configBytes, err := os.ReadFile(filepath.Join(projectDir, "soroq.yaml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return commitment, err
	}
	if err == nil {
		// A malformed block is reported by ensureManifestTrust with the exact field; here it only
		// means no pin can be read from it.
		if trust, perr := parseSoroqManifestTrust(configBytes); perr == nil && trust != nil {
			appID := strings.TrimSpace(parseTopLevelYaml(configBytes)["app_id"])
			if appID == "" {
				appID = "primary"
			}
			for _, key := range trust.Keys {
				if key.ID == nil {
					continue
				}
				id := strings.TrimSpace(*key.ID)
				publicKey := strings.TrimSpace(key.PublicKey)
				if publicKey == "" {
					continue
				}
				if id == appID+"-project-signing" || id == appID+"-signing" {
					commitment.pinnedKeys[publicKey] = id
				}
			}
		}
	}
	baselines, err := filepath.Glob(filepath.Join(projectDir, ".soroq", "releases", "*", "baseline.json"))
	if err != nil {
		return commitment, err
	}
	commitment.baselines = len(baselines)
	return commitment, nil
}

// manifestSeedRefusal is the one message for a seed that is missing or is not the pinned one. It says
// what is wrong, why it matters, how to restore it, and what is left when it cannot be restored.
func manifestSeedRefusal(seedPath, problem string, commitment manifestSeedCommitment) error {
	return fmt.Errorf(
		"%s\n"+
			"  This project already has a signing key: %s.\n"+
			"  Why it matters: builds already installed accept a patch or a rollback only when it is signed with that\n"+
			"  exact key. Soroq will not create or use another seed here, because devices would refuse everything it signs.\n"+
			"  To restore: copy %s from the machine, backup or CI secret that holds it to\n"+
			"    %s   (mode 0600; `.soroq/` is gitignored, so a fresh clone or CI runner never has it).\n"+
			"  If the seed is lost for good: builds already shipped can no longer be patched or rolled back. The only way\n"+
			"  forward is a new store release with a new key: remove the project key entry from manifest_trust in\n"+
			"  soroq.yaml, move .soroq/releases/ aside, run `soroq init`, back up the new seed, and release again.",
		problem, commitment.describe(), manifestSigningSeedRelPath, seedPath)
}

// inspectProjectManifestSeed applies the custody rules without ever creating a seed. It returns the
// seed's public key (base64url), or present=false when there is no seed and the project has never
// committed to one.
//
//   - seed present: it must be one of the pinned project keys when any is pinned.
//   - seed missing, project committed to a key: refused.
//
// `soroq init` runs it before it rewrites soroq.yaml: `init --force` replaces the manifest_trust
// block, and with it the pin that proves a seed existed.
func inspectProjectManifestSeed(projectDir string) (publicKeyBase64 string, present bool, err error) {
	seedPath := filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath))
	commitment, err := readManifestSeedCommitment(projectDir)
	if err != nil {
		return "", false, err
	}
	existing, rerr := os.ReadFile(seedPath)
	if errors.Is(rerr, os.ErrNotExist) {
		if commitment.exists() {
			return "", false, manifestSeedRefusal(seedPath,
				fmt.Sprintf("the project signing seed is missing: %s", seedPath), commitment)
		}
		return "", false, nil
	}
	if rerr != nil {
		return "", false, rerr
	}
	signer, serr := signing.NewManifestSignerFromSeedBase64(strings.TrimSpace(string(existing)), "")
	if serr != nil {
		if commitment.exists() {
			return "", false, manifestSeedRefusal(seedPath,
				fmt.Sprintf("the project signing seed at %s is not a valid seed (%v)", seedPath, serr), commitment)
		}
		return "", false, fmt.Errorf("existing manifest signing seed at %s is invalid (%w); delete it to regenerate", seedPath, serr)
	}
	publicKeyBase64 = signer.PublicKeyBase64()
	if _, pinned := commitment.pinnedKeys[publicKeyBase64]; len(commitment.pinnedKeys) > 0 && !pinned {
		return "", false, manifestSeedRefusal(seedPath,
			fmt.Sprintf("the project signing seed at %s is not the key this project pins (its public key is %s...)",
				seedPath, shortDigest(publicKeyBase64)), commitment)
	}
	return publicKeyBase64, true, nil
}

// resolveProjectManifestSeed returns the public key (base64url) of the project signing seed and
// whether this call created it. It is the only place a seed is created, and it creates one only for a
// project inspectProjectManifestSeed found to have no seed and no commitment to one. The caller is
// told, so it can say that the new file must be backed up.
func resolveProjectManifestSeed(projectDir string) (publicKeyBase64 string, created bool, err error) {
	publicKeyBase64, present, err := inspectProjectManifestSeed(projectDir)
	if err != nil || present {
		return publicKeyBase64, false, err
	}
	publicKeyBase64, err = generateManifestSeed(filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath)))
	if err != nil {
		return "", false, err
	}
	return publicKeyBase64, true, nil
}

// announceNewManifestSeed tells the developer, once and where it cannot be missed, that a seed was just
// created and that losing it is permanent. Stderr only, so `--json` output stays parseable; the seed
// value itself is never printed.
func announceNewManifestSeed(projectDir string) {
	seedPath := filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath))
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "soroq: ================= BACK UP THIS FILE NOW =================")
	fmt.Fprintf(os.Stderr, "soroq: created this project's signing seed: %s\n", seedPath)
	fmt.Fprintln(os.Stderr, "soroq: every patch and rollback for the builds you ship is signed with it. It is gitignored,")
	fmt.Fprintln(os.Stderr, "soroq: so git does not keep it: store a copy in a password manager or your CI secret store.")
	fmt.Fprintln(os.Stderr, "soroq: if it is lost, builds already in the stores can never be patched again.")
	fmt.Fprintln(os.Stderr, "soroq: ===========================================================")
	fmt.Fprintln(os.Stderr, "")
}
