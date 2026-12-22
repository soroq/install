package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedCustodyProject is a project the way a first `soroq init` leaves it: soroq.yaml pinning the
// project key, and the seed that key belongs to.
func seedCustodyProject(t *testing.T) (projectDir, seedPath string) {
	t.Helper()
	projectDir = t.TempDir()
	writeFile(t, filepath.Join(projectDir, "soroq.yaml"),
		"app_id: com.example.app\nchannel: stable\nruntime_id_strategy: manifest_trust_v1\n"+
			"manifest_trust:\n  keyset_version: 1\n  keys:\n    - id: hosted-key\n      public_key: aG9zdGVkLWtleQ\n")
	_, stderr := captureStdoutStderr(t, func() {
		if err := ensureProjectSigningKey(projectDir); err != nil {
			t.Fatalf("first ensureProjectSigningKey: %v", err)
		}
	})
	if !strings.Contains(stderr, "BACK UP THIS FILE NOW") {
		t.Fatalf("creating the seed must say that it has to be backed up, got stderr:\n%s", stderr)
	}
	seedPath = filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath))
	if info, err := os.Stat(seedPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the first init must create the seed 0600: info=%v err=%v", info, err)
	}
	yaml := readFileString(t, filepath.Join(projectDir, "soroq.yaml"))
	if !strings.Contains(yaml, "id: com.example.app-project-signing") || !strings.Contains(yaml, "id: hosted-key") {
		t.Fatalf("the first init must pin the project key beside the hosted key:\n%s", yaml)
	}
	return projectDir, seedPath
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// assertSeedRefusal checks the refusal says what is missing, why it matters and both ways out, and
// that nothing was created or rewritten.
func assertSeedRefusal(t *testing.T, err error, projectDir, wantProblem, yamlBefore string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the seed to be refused, got no error")
	}
	for _, want := range []string{
		wantProblem,
		manifestSigningSeedRelPath,
		"devices would refuse",
		"To restore: copy",
		"can no longer be patched",
		"new store release with a new key",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal is missing %q:\n%v", want, err)
		}
	}
	if got := readFileString(t, filepath.Join(projectDir, "soroq.yaml")); got != yamlBefore {
		t.Fatalf("a refused seed must leave soroq.yaml untouched:\n%s", got)
	}
}

// A fresh clone or CI runner has soroq.yaml (with the pin) but not the gitignored seed. Every path
// that used to mint a new seed there must refuse instead.
func TestMissingSeedIsNeverRegeneratedOnceTheProjectPinsAKey(t *testing.T) {
	paths := map[string]func(projectDir string) error{
		"soroq init":             ensureProjectSigningKey,
		"soroq init pre-check":   func(d string) error { _, _, err := inspectProjectManifestSeed(d); return err },
		"iOS release and patch":  func(d string) error { _, err := ensureProjectManifestSigningKey(d); return err },
		"resolve (single entry)": func(d string) error { _, _, err := resolveProjectManifestSeed(d); return err },
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			projectDir, seedPath := seedCustodyProject(t)
			if err := os.Remove(seedPath); err != nil {
				t.Fatal(err)
			}
			yamlBefore := readFileString(t, filepath.Join(projectDir, "soroq.yaml"))
			assertSeedRefusal(t, run(projectDir), projectDir, "the project signing seed is missing", yamlBefore)
			if fileExists(seedPath) {
				t.Fatal("a new seed was created for a project that already pins a key")
			}
		})
	}
}

// The scaffold path (soroq.yaml without manifest_trust: `soroq doctor --fix`, the iOS release) has no
// pin to read, so a registered release baseline is what proves a seed existed.
func TestMissingSeedIsRefusedWhenAReleaseBaselineExists(t *testing.T) {
	paths := map[string]func(projectDir string) error{
		"manifest_trust scaffold": func(d string) error { _, err := ensureManifestTrust(d); return err },
		"iOS release and patch":   func(d string) error { _, err := ensureProjectManifestSigningKey(d); return err },
		"soroq init":              ensureProjectSigningKey,
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			projectDir := t.TempDir()
			yaml := "app_id: com.example.app\nchannel: stable\n"
			writeFile(t, filepath.Join(projectDir, "soroq.yaml"), yaml)
			baselineDir := filepath.Join(projectDir, ".soroq", "releases", "rt-1")
			if err := os.MkdirAll(baselineDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(baselineDir, "baseline.json"), "{}\n")
			assertSeedRefusal(t, run(projectDir), projectDir, "the project signing seed is missing", yaml)
			if fileExists(filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath))) {
				t.Fatal("a new seed was created for a project that already has a release baseline")
			}
		})
	}
}

// Copying the wrong project's seed into place is the same mistake as generating one.
func TestSeedThatIsNotThePinnedKeyIsRefused(t *testing.T) {
	paths := map[string]func(projectDir string) error{
		"soroq init":            ensureProjectSigningKey,
		"soroq init pre-check":  func(d string) error { _, _, err := inspectProjectManifestSeed(d); return err },
		"iOS release and patch": func(d string) error { _, err := ensureProjectManifestSigningKey(d); return err },
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			projectDir, seedPath := seedCustodyProject(t)
			if err := os.Remove(seedPath); err != nil {
				t.Fatal(err)
			}
			if _, err := generateManifestSeed(seedPath); err != nil {
				t.Fatal(err)
			}
			otherSeed := readFileString(t, seedPath)
			yamlBefore := readFileString(t, filepath.Join(projectDir, "soroq.yaml"))
			err := run(projectDir)
			assertSeedRefusal(t, err, projectDir, "is not the key this project pins", yamlBefore)
			if strings.Contains(err.Error(), strings.TrimSpace(otherSeed)) {
				t.Fatal("the refusal printed the private seed")
			}
			if readFileString(t, seedPath) != otherSeed {
				t.Fatal("a refused seed file must be left as it was found")
			}
		})
	}
}

// The seed the project pins keeps working on every path, silently and without touching soroq.yaml.
func TestPinnedSeedIsReusedWithoutABackupNoticeOrRewrite(t *testing.T) {
	projectDir, seedPath := seedCustodyProject(t)
	seedBefore := readFileString(t, seedPath)
	yamlBefore := readFileString(t, filepath.Join(projectDir, "soroq.yaml"))
	_, stderr := captureStdoutStderr(t, func() {
		if err := ensureProjectSigningKey(projectDir); err != nil {
			t.Fatalf("ensureProjectSigningKey on a healthy project: %v", err)
		}
		if _, err := ensureProjectManifestSigningKey(projectDir); err != nil {
			t.Fatalf("ensureProjectManifestSigningKey on a healthy project: %v", err)
		}
		if _, err := ensureManifestTrust(projectDir); err != nil {
			t.Fatalf("ensureManifestTrust on a healthy project: %v", err)
		}
	})
	if strings.Contains(stderr, "BACK UP") {
		t.Fatalf("an existing seed must not be announced as new:\n%s", stderr)
	}
	if readFileString(t, seedPath) != seedBefore || readFileString(t, filepath.Join(projectDir, "soroq.yaml")) != yamlBefore {
		t.Fatal("a healthy project's seed and soroq.yaml must be left byte-for-byte unchanged")
	}
}

// Projects from CLI v0.16.0 and older may hold only hosted keys in soroq.yaml and no baseline: their
// first iOS build still gets a seed, and is told to back it up.
func TestProjectThatNeverHadASeedStillGetsOneOnTheFirstIOSBuild(t *testing.T) {
	projectDir := t.TempDir()
	writeFile(t, filepath.Join(projectDir, "soroq.yaml"),
		"app_id: com.example.app\nchannel: stable\nruntime_id_strategy: manifest_trust_v1\n"+
			"manifest_trust:\n  keyset_version: 1\n  keys:\n    - id: hosted-signing\n      public_key: aG9zdGVkLWtleQ\n")
	var keyHex string
	_, stderr := captureStdoutStderr(t, func() {
		var err error
		if keyHex, err = ensureProjectManifestSigningKey(projectDir); err != nil {
			t.Fatalf("ensureProjectManifestSigningKey: %v", err)
		}
	})
	if len(keyHex) != 64 || !strings.Contains(stderr, "BACK UP THIS FILE NOW") {
		t.Fatalf("want a new 32-byte key and a backup notice, got key %q and stderr:\n%s", keyHex, stderr)
	}
}

// Through the command: `soroq init` on a fresh clone, with and without --force. --force rewrites the
// manifest_trust block, so it must be refused BEFORE soroq.yaml loses the pin.
func TestRunInitOnAFreshCloneRefusesInsteadOfMintingASecondKey(t *testing.T) {
	projectDir := t.TempDir()
	writeFile(t, filepath.Join(projectDir, "pubspec.yaml"), "name: demo\n")
	server := newInitTestServer(t, nil)
	defer server.Close()
	initArgs := []string{"--project-dir", projectDir, "--api", server.URL, "--app-id", "com.example.demo", "--add-dependency=false"}

	_, stderr := captureStdoutStderr(t, func() {
		if err := runInit(initArgs); err != nil {
			t.Fatalf("first runInit: %v", err)
		}
	})
	if !strings.Contains(stderr, "BACK UP THIS FILE NOW") {
		t.Fatalf("the first init must say the seed has to be backed up, got stderr:\n%s", stderr)
	}
	seedPath := filepath.Join(projectDir, filepath.FromSlash(manifestSigningSeedRelPath))
	if err := os.Remove(seedPath); err != nil {
		t.Fatalf("the first init must have created the seed: %v", err)
	}
	yamlBefore := readFileString(t, filepath.Join(projectDir, "soroq.yaml"))

	for _, extra := range [][]string{nil, {"--force"}} {
		var err error
		captureStdoutStderr(t, func() { err = runInit(append(append([]string{}, initArgs...), extra...)) })
		assertSeedRefusal(t, err, projectDir, "the project signing seed is missing", yamlBefore)
		if fileExists(seedPath) {
			t.Fatalf("runInit %v created a second seed", extra)
		}
	}
}
