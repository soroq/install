package main

// iOS ENGINE lane wiring for the top-level `soroq` product CLI (Phase 9 / T009 Slice C).
//
// The engine lane (hot-patching Dart CODE via the soroq interpreter-in-engine) is DISTINCT from the
// config_ota_only iOS lane (`soroq release/patch ios`). Its safety-critical compile/sign/verify logic
// lives in `soroqctl` (cmd/soroqctl/ios_engine_patch.go) and operates on local operator inputs — a
// verified engine bundle, the deployed app.dill, dart2bytecode — that the API-oriented `soroq` project
// flow does not manage. Rather than duplicate that logic here (a maintenance + drift hazard) or invent
// a shared package (outside this task's allowed files), the top-level commands DELEGATE to soroqctl so
// `soroq <verb> ios-engine ...` is genuinely runnable and discoverable from the product CLI.
//
// Scope/claims boundary: EXPERIMENTAL operator lane. NO parity / arbitrary-Dart / App-Store /
// production-readiness claim. Never silently falls back to the config lane.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// patchIOSEngineRequested reports whether `soroq patch ios ...` asked for the iOS ENGINE (hard-OTA
// Dart-code) lane rather than the default config/data lane. The config lane is `--config-file ...`;
// an explicit `--engine` OR a `--toolchain <ver>` (which the config lane never takes) routes to the
// hard engine lane. Explicit split so the two lanes never silently mix.
func patchIOSEngineRequested(args []string) bool {
	for _, a := range args {
		switch {
		case a == "--engine" || a == "-engine":
			return true
		case a == "--toolchain" || a == "-toolchain":
			return true
		case strings.HasPrefix(a, "--toolchain=") || strings.HasPrefix(a, "-toolchain="):
			return true
		}
	}
	return false
}

// releaseIOSEngineRequested reports whether `soroq release ios ...` asked for the ENGINE baseline
// (hard-OTA) delegate. Only an explicit `--engine` routes here: `--toolchain` on `release ios` is
// already claimed by the existing `--build --toolchain` app-build leg, so it must NOT also trigger
// the engine delegate.
func releaseIOSEngineRequested(args []string) bool {
	for _, a := range args {
		if a == "--engine" || a == "-engine" {
			return true
		}
	}
	return false
}

// stripEngineRoutingFlag removes the routing-only `--engine` flag; the delegated `soroqctl <verb>
// ios-engine` subcommand does not accept it. `--toolchain` and every other flag pass through.
func stripEngineRoutingFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a == "--engine" || a == "-engine" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// hasFlag reports whether args contains the given boolean flag (`--name` / `-name` / `--name=...`).
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name || a == "-"+name ||
			strings.HasPrefix(a, "--"+name+"=") || strings.HasPrefix(a, "-"+name+"=") {
			return true
		}
	}
	return false
}

// flagValue extracts the value of a `--name value` / `--name=value` flag from args. Returns ("", false)
// when absent.
func flagValue(args []string, name string) (string, bool) {
	for i, a := range args {
		if a == "--"+name || a == "-"+name {
			if i+1 < len(args) {
				return strings.TrimSpace(args[i+1]), true
			}
			return "", true
		}
		for _, pfx := range []string{"--" + name + "=", "-" + name + "="} {
			if strings.HasPrefix(a, pfx) {
				return strings.TrimSpace(strings.TrimPrefix(a, pfx)), true
			}
		}
	}
	return "", false
}

// stripFlag removes a flag (and its separate value token, when valued) from args. When bool=true the
// flag takes no value token.
func stripFlag(args []string, name string, boolFlag bool) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--"+name || a == "-"+name {
			if !boolFlag && i+1 < len(args) {
				i++ // skip the value token too
			}
			continue
		}
		if strings.HasPrefix(a, "--"+name+"=") || strings.HasPrefix(a, "-"+name+"=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// splitFlutterPassthrough splits args at a lone `--` separator into (soroq/delegate args, flutter build
// passthrough args). When no `--` is present the second slice is empty.
func splitFlutterPassthrough(args []string) (head []string, passthrough []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

// runReleaseIOSEngineBuild implements the UNIFIED `soroq release ios --engine --build`: generate the
// engine-lane scaffold, build app.dill from the cached toolchain with the patchable manifest, then
// register the immutable engine-lane baseline through the soroqctl delegate (passing the built app.dill
// + the generated patchable manifest, so the baseline persists the manifest sha). Fresh-developer path:
// no repo checkout, no dependency_overrides, no hand-paths.
// Production boundaries, indirected so tests can COUNT them.
//
// A refusal test that only snapshots the filesystem proves nothing about a network call, a delegate
// invocation or an analyzer install that leaves no trace in the project. Each boundary below is
// therefore a variable a test can replace with a counter, and the refusal tests assert every counter
// is zero.
var (
	engineLaneEnsureManifestTrustFn = ensureManifestTrust
	engineLanePrepareResolutionFn   = prepareSoroqBuildResolution
	engineLaneGenerateScaffoldFn    = generateIOSEngineScaffold
	engineLaneBuildAppDillFn        = buildIOSAppDill
	engineLaneDelegateFn            = runEngineLaneDelegate
	engineLaneFreehandFn            = runReleaseIOSEngineBuildFreehand
	// The PATCH route reaches the same boundaries and needs the same treatment: until it went through
	// these variables its refusal tests could only assert counters nothing on that route could ever
	// increment, which is a passing test that proves nothing. Resolution/scaffold/delegate are shared
	// with the release route (same functions); only the freehand entry differs.
	engineLanePatchFreehandFn = runPatchIOSEngineFreehand
)

func runReleaseIOSEngineBuild(args []string) error {
	if asksForHelp(args) {
		return runReleaseIOS([]string{"--help"})
	}
	args = withDefaultIOSReleaseToolchain(args)
	projectDirForFrontend, _ := flagValue(args, "project-dir")
	pinFrontendForPlatform(projectDirForFrontend, "ios")
	head, passthrough := splitFlutterPassthrough(args)
	projectDir, _ := flagValue(head, "project-dir")
	if strings.TrimSpace(projectDir) == "" {
		projectDir = "."
	}
	toolchain, _ := flagValue(head, "toolchain")
	if strings.TrimSpace(toolchain) == "" {
		return errors.New("`soroq release ios --engine --build` found no installed iOS toolchain to use by default: run `soroq setup --platforms=ios`, or pass --toolchain <version> (`soroq toolchain list` shows the installed ones)")
	}
	if releaseID, ok := flagValue(head, "release-id"); ok {
		if err := validateNewReleaseID(projectDir, "ios", releaseID); err != nil {
			return err
		}
	}
	if _, ok := flagValue(head, "app-dill"); ok {
		return errors.New("with --build, app.dill is produced by the build; do not also pass --app-dill")
	}
	if _, ok := flagValue(head, "patchable-manifest"); ok {
		return errors.New("with --engine --build, the patchable manifest is generated from soroq.yaml; do not also pass --patchable-manifest")
	}
	// Opt-in signed IPA: check identity + profiles BEFORE the (long) build, so a missing identity or an
	// expired/mismatched profile is reported in seconds rather than after a full engine build. The
	// bundle-id checks need the built app and run at registration time (registerIOSEngineBaseline).
	ipaRequest, err := parseIOSIPARequest(head)
	if err != nil {
		return err
	}
	if _, err := prepareIOSSigningPlan(ipaRequest); err != nil {
		return err
	}

	// SHAPE GUARDS FOR THE REAL HARD-OTA ROUTE.
	//
	// These sit here, not deeper, because everything below mutates something: requireIOSEngineEnabled
	// reads project config, ensureManifestTrust can WRITE a signing key into soroq.yaml,
	// prepareSoroqBuildResolution rewrites dependency resolution, the scaffold generators emit files
	// into the project, and the freehand branch installs an analyzer and builds. A guard placed after
	// any of those would refuse a shape only after having already changed the developer's project.
	//
	// Both branches below (freehand and scaffolded) are covered because this precedes the split.
	// Obfuscation authorization comes from the TOOLCHAIN THAT WILL BUILD, resolved from its engine
	// bundle's own capability declaration -- never from the command line. An unresolvable toolchain
	// yields no authorization, and the guard then refuses exactly as it did before R6.
	obfAuth, err := authorizeObfuscationForToolchain(toolchain)
	if err != nil {
		return err
	}
	if err := guardUnverifiedBuildFlags(passthrough, obfAuth); err != nil {
		return err
	}
	iosFlavor, err := resolveIOSEngineFlavorRoute("the iOS engine release lane", projectDir, head, passthrough)
	if err != nil {
		return err
	}
	head, passthrough = iosFlavor.head, iosFlavor.passthrough
	head = withProjectReleaseChannel(head, projectDir)
	if err := guardSupportedIOSApplicationShape(projectDir); err != nil {
		return err
	}

	if err := requireIOSEngineEnabled(projectDir); err != nil {
		return err
	}
	// [soroq] freehand: engine enabled but NO ios_engine.patchable list -> automatic discovery via the
	// patched frontend's build-DAG target (no lib/ scaffold, no hand-listed functions). Indexed/manual
	// bases (with a patchable list) fall through to the existing scaffolded flow below.
	if freehand, ferr := isFreehandIOSBuild(projectDir); ferr != nil {
		return ferr
	} else if freehand {
		return runWithFlavorChannel(projectDir, iosFlavor.channel, func() error {
			return engineLaneFreehandFn(head, passthrough, projectDir, toolchain)
		})
	}
	// Self-heal a missing manifest_trust before scaffolding/building so a fresh iOS engine-lane build
	// never fails with the fork's `Expected soroq.yaml to define "manifest_trust"`. Idempotent: a valid
	// existing block is preserved untouched; an invalid one surfaces an actionable error.
	if _, err := engineLaneEnsureManifestTrustFn(projectDir); err != nil {
		return err
	}
	// Resolve Soroq's own packages in an isolated workspace. The customer's pubspec.yaml and
	// pubspec.lock are never touched; only .dart_tool/package_config.json (build output) is written.
	if _, err := engineLanePrepareResolutionFn(projectDir); err != nil {
		return fmt.Errorf("prepare Soroq build resolution: %w", err)
	}
	manifestPath, err := engineLaneGenerateScaffoldFn(projectDir)
	if err != nil {
		return fmt.Errorf("generate iOS engine scaffold: %w", err)
	}
	dynamicInterfacePath, err := generateIOSEngineDynamicInterface(projectDir)
	if err != nil {
		return fmt.Errorf("generate iOS engine dynamic interface: %w", err)
	}
	fmt.Fprintf(os.Stderr, "soroq release ios --engine --build: generated %s + lib/soroq_patch_table.g.dart + lib/soroq_activator.dart + %s\n", manifestPath, dynamicInterfacePath)
	passthrough = iosEngineBuildPassthrough(dynamicInterfacePath, passthrough)

	appDill, buildErr := engineLaneBuildAppDillFn(projectDir, toolchain, passthrough)
	if appDill == "" {
		return buildErr
	}
	if buildErr != nil && ipaRequest != nil {
		return fmt.Errorf("--ipa: the iOS build did not complete (%w); no signed IPA can be produced and no release was registered", buildErr)
	}
	if buildErr != nil {
		// app.dill was produced before a tail (Xcode/codesign) failure; it is valid for baseline
		// registration. Surface the tail failure as a note and proceed — a signed IPA is owner-gated.
		fmt.Fprintf(os.Stderr, "note: %v — registering the baseline against the produced app.dill anyway (signing is owner-gated).\n", buildErr)
	}

	// Build the delegate args: forward the original head EXCEPT the routing/build-only flags, then add
	// the built app.dill + generated patchable manifest. --project-dir is not a soroqctl flag.
	delegateArgs := stripFlag(head, "engine", true)
	delegateArgs = stripFlag(delegateArgs, "build", true)
	delegateArgs = stripFlag(delegateArgs, "project-dir", false)
	absDill, err := filepath.Abs(appDill)
	if err != nil {
		return err
	}
	delegateArgs = append(delegateArgs, "--app-dill", absDill, "--patchable-manifest", manifestPath)
	return registerIOSEngineBaseline(projectDir, engineLaneDelegateFn, "release", delegateArgs, false)
}

// iosEngineBuildPassthrough puts Soroq's base-retention contract before any
// developer-supplied Flutter options. Returning a fresh slice avoids mutating
// the caller's arguments and makes the exact public-CLI wiring testable.
func iosEngineBuildPassthrough(dynamicInterfacePath string, developerArgs []string) []string {
	out := make([]string, 0, len(developerArgs)+1)
	out = append(out, "--extra-front-end-options=--dynamic-interface="+dynamicInterfacePath)
	return append(out, developerArgs...)
}

// runPatchIOSEngineScaffolded implements `soroq patch ios --engine`: regenerate the patchable manifest
// from the CURRENT soroq.yaml, REQUIRE it byte-matches the base release's manifest (recorded as
// patchable_manifest_sha256 in the baseline), then delegate to soroqctl forwarding the regenerated
// manifest. A changed/reordered patchable set fails clearly here (a new base release is required).
func runPatchIOSEngineScaffolded(args []string) error {
	if asksForHelp(args) {
		return runPatchIOS([]string{"--help"})
	}
	args = withDefaultIOSPatchToolchain(args)
	projectDirForFrontend, _ := flagValue(args, "project-dir")
	pinFrontendForPlatform(projectDirForFrontend, "ios")
	head, passthrough := splitFlutterPassthrough(args)
	projectDir, _ := flagValue(head, "project-dir")
	if strings.TrimSpace(projectDir) == "" {
		projectDir = "."
	}
	// SHAPE GUARDS FOR THE PATCH SIDE OF THE REAL HARD-OTA ROUTE.
	//
	// Same placement rationale as the release route above, and the same list: a shape Soroq refuses to
	// RELEASE is not a shape it can honestly PATCH. Until these were here, an add-to-app project, a
	// flavored build or an obfuscated build was refused at release time and accepted at patch time —
	// and by the time anything noticed, prepareSoroqBuildResolution had already rewritten
	// .dart_tool/package_config.json in the developer's project.
	//
	// This precedes requireIOSEngineEnabled (which reads project config), prepareSoroqBuildResolution
	// (which writes) and the freehand/scaffolded split, so both branches are covered and a refusal
	// costs the project nothing.
	if err := guardUnverifiedBuildFlags(passthrough, nil); err != nil {
		return err
	}
	iosFlavor, err := resolveIOSEngineFlavorRoute("the iOS engine patch lane", projectDir, head, passthrough)
	if err != nil {
		return err
	}
	head, passthrough = iosFlavor.head, iosFlavor.passthrough
	if err := guardSupportedIOSApplicationShape(projectDir); err != nil {
		return err
	}

	if err := requireIOSEngineEnabled(projectDir); err != nil {
		return err
	}
	// Resolve Soroq's own packages in an isolated workspace BEFORE dispatching, because both flows
	// compile against the result. The customer's pubspec.yaml and pubspec.lock are never touched; only
	// .dart_tool/package_config.json and Soroq's own pinned lock (under .soroq/) are written.
	//
	// The freehand branch used to return before reaching this, so a freehand patch compiled against
	// whatever package_config happened to be in the project. After a developer ran `flutter pub get` --
	// which repoints package_config at THEIR Flutter -- the candidate was compiled with their framework
	// sources against the toolchain's dart:ui, and the patch failed with a wall of errors from inside
	// Flutter's own semantics.dart ("SemanticsFlags has no getter hasCheckedState"). Nothing in that
	// output pointed at the real cause, and re-running the release could not fix it because the baseline
	// is immutable.
	if _, err := engineLanePrepareResolutionFn(projectDir); err != nil {
		return fmt.Errorf("prepare Soroq build resolution: %w", err)
	}
	// [soroq] freehand: engine enabled but NO ios_engine.patchable list -> automatic kernel-diff patch
	// flow (no scaffold, no lib/ files). Indexed/manual bases fall through to the existing scaffolded flow.
	if freehand, ferr := isFreehandIOSBuild(projectDir); ferr != nil {
		return ferr
	} else if freehand {
		return runWithFlavorChannel(projectDir, iosFlavor.channel, func() error {
			return engineLanePatchFreehandFn(head, passthrough, projectDir)
		})
	}
	manifestPath, err := engineLaneGenerateScaffoldFn(projectDir)
	if err != nil {
		return fmt.Errorf("generate iOS engine scaffold: %w", err)
	}

	// Guard: the regenerated manifest MUST byte-match the base release's manifest. The baseline json
	// (soroqctl --baseline) records patchable_manifest_sha256; compare against the regenerated sha.
	if baselinePath, ok := flagValue(head, "baseline"); ok && strings.TrimSpace(baselinePath) != "" {
		if err := assertManifestMatchesBaseline(manifestPath, baselinePath); err != nil {
			return err
		}
	}

	// Forward everything except routing/project-dir; inject the regenerated manifest when the caller did
	// not already pass one (ours is authoritative).
	delegateArgs := stripFlag(head, "engine", true)
	delegateArgs = stripFlag(delegateArgs, "project-dir", false)
	if _, ok := flagValue(delegateArgs, "patchable-manifest"); !ok {
		delegateArgs = append(delegateArgs, "--patchable-manifest", manifestPath)
	}
	if len(passthrough) > 0 {
		delegateArgs = append(delegateArgs, append([]string{"--"}, passthrough...)...)
	}
	return engineLaneDelegateFn("patch", delegateArgs)
}

// requireIOSEngineEnabled fails unless soroq.yaml at projectDir enables ios_engine.
func requireIOSEngineEnabled(projectDir string) error {
	soroqPath := filepath.Join(projectDir, "soroq.yaml")
	b, err := os.ReadFile(soroqPath)
	if err != nil {
		return fmt.Errorf("read soroq.yaml at %s (run `soroq init` first): %w", soroqPath, err)
	}
	enabled, _, err := parseIOSEnginePatchable(b)
	if err != nil {
		return err
	}
	if !enabled {
		return fmt.Errorf("soroq.yaml at %s does not enable the iOS engine lane; set ios_engine.enabled: true and list ios_engine.patchable entries", soroqPath)
	}
	return nil
}

// assertManifestMatchesBaseline fails CLEARLY when the regenerated manifest's sha differs from the base
// release's recorded patchable_manifest_sha256 — i.e. the patchable set changed or was reordered.
func assertManifestMatchesBaseline(manifestPath, baselinePath string) error {
	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		return fmt.Errorf("read engine-lane baseline %s: %w", baselinePath, err)
	}
	var base struct {
		ReleaseID       string `json:"release_id"`
		PatchableSHA256 string `json:"patchable_manifest_sha256"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return fmt.Errorf("parse engine-lane baseline %s: %w", baselinePath, err)
	}
	if strings.TrimSpace(base.PatchableSHA256) == "" {
		// Base did not record a patchable manifest; nothing to enforce here (soroqctl still verifies).
		return nil
	}
	got, err := manifestSHA256(manifestPath)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, base.PatchableSHA256) {
		return fmt.Errorf("patchable set changed vs base release %q (regenerated manifest sha %s != baseline %s); a new base release is required — run `soroq release ios --engine --build` with the updated soroq.yaml",
			base.ReleaseID, got[:12], base.PatchableSHA256[:12])
	}
	return nil
}

// runEngineLaneDelegate runs `soroqctl <verb> ios-engine <args...>`, streaming its output. verb is one
// of release/patch/rollback. It resolves the soroqctl binary next to the running `soroq` executable
// first, then on PATH; if neither is found it returns a precise, actionable error (never a silent
// no-op or a fallback to the config lane).
// engineLaneDelegateEnv builds the child soroqctl environment, injecting the operator credential that
// `soroq login` stored (a per-user cli_token or the operator token) so the delegated soroqctl
// authenticates WITHOUT a manual SOROQ_CONTROL_PLANE_OPERATOR_TOKEN export. An explicit env token (set
// by the caller) always wins — this only fills the gap when nothing is exported.
func engineLaneDelegateEnv(args []string) ([]string, error) {
	env := os.Environ()
	if firstNonEmptyEnv("SOROQ_CONTROL_PLANE_OPERATOR_TOKEN", "SOROQ_OPERATOR_TOKEN") != "" {
		return env, nil
	}
	target := apiFlagFromArgs(args)
	creds, err := currentOperatorCredentialsForRequest("", target)
	// A cross-origin refusal must stay LOUD. "No credential" legitimately means "carry on
	// unauthenticated", but "you have a credential for somewhere else" is a refusal the developer needs
	// to read -- and swallowing it here is how a loud guard becomes a silent one.
	if isCredentialOriginMismatch(err) {
		return nil, err
	}
	if err != nil || strings.TrimSpace(creds.Token) == "" {
		return env, nil
	}
	// A STORED credential names the control plane it was issued for and must not travel anywhere else.
	// requireOperatorCredentials enforces exactly this on the in-process path; without the same check
	// here, delegating merely stepped around it. I hit this for real: a cli_token issued for
	// api.soroq.dev was forwarded to a different control plane, which then reported a confusing
	// "Decoding Firebase ID token failed" — the credential had already left the host it belonged to by
	// the time anything complained.
	if creds.Source == "config" && strings.TrimSpace(creds.APIBase) != "" &&
		!apiTargetMatchesCredential(target, creds.APIBase) {
		return nil, fmt.Errorf(
			"stored credentials were issued for %s but this command targets %s; refusing to send them "+
				"to a different control plane. Pass --api %s, or run `soroq login` against %s.",
			creds.APIBase, target, creds.APIBase, target)
	}
	env = append(env, "SOROQ_CONTROL_PLANE_OPERATOR_TOKEN="+strings.TrimSpace(creds.Token))
	// Only the static operator_token uses the email header; a cli_token's email is bound to the token
	// server-side, so we never forward a (possibly mismatched) email for it.
	if creds.Email != "" && normalizeCredentialKind(creds.CredentialKind, creds.Token) == credentialKindOperatorToken {
		env = append(env, "SOROQ_OPERATOR_EMAIL="+strings.TrimSpace(creds.Email))
	}
	return env, nil
}

// apiFlagFromArgs extracts --api <val> / --api=<val> from the delegate args (default: the standard
// control-plane base) so the correct per-api stored credential is resolved.
func apiFlagFromArgs(args []string) string {
	for i, a := range args {
		if a == "--api" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
		if strings.HasPrefix(a, "--api=") {
			return strings.TrimSpace(strings.TrimPrefix(a, "--api="))
		}
	}
	return defaultControlPlaneAPI
}

func runEngineLaneDelegate(verb string, args []string) error {
	bin, err := resolveSoroqctl()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "soroq %s ios-engine: experimental engine lane (Dart-code OTA via the soroq interpreter-in-engine), delegating to soroqctl.\n", verb)
	fmt.Fprintln(os.Stderr, "  product path: pass --toolchain <version> to resolve the cached engine bundle from `soroq toolchain install` (no hand-path / repo checkout).")
	fmt.Fprintln(os.Stderr, "  advanced mode: `soroqctl "+verb+" ios-engine --engine-bundle <dir> ...` runs the same lane against a hand-specified bundle.")
	fullArgs := append([]string{verb, "ios-engine"}, args...)
	cmd := exec.Command(bin, fullArgs...)
	delegateEnv, err := engineLaneDelegateEnv(args)
	if err != nil {
		return err
	}
	cmd.Env = delegateEnv
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// soroqctl already printed the diagnostic; surface a non-zero exit without double-printing.
			return errAlreadyPrinted
		}
		return fmt.Errorf("invoke soroqctl: %w", err)
	}
	return nil
}

// runEngineLaneDelegateWithEnv is runEngineLaneDelegate plus extra environment entries, so a secret can
// reach the delegate WITHOUT passing through argv. argv is world-readable via `ps` and lands in shell
// history; a child's environment is not listed by default. Used by the canonical rollback to hand over
// the project signing seed.
//
// `args` here already begins with "ios-engine", matching how callers construct the delegated command.
func runEngineLaneDelegateWithEnv(verb string, args []string, extraEnv []string) error {
	bin, err := resolveSoroqctl()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, append([]string{verb}, args...)...)
	// Strip "ios-engine" before deriving the base env, so it sees the same flag list as the plain path.
	flagArgs := args
	if len(flagArgs) > 0 && flagArgs[0] == "ios-engine" {
		flagArgs = flagArgs[1:]
	}
	baseEnv, err := engineLaneDelegateEnv(flagArgs)
	if err != nil {
		return err
	}
	cmd.Env = append(baseEnv, extraEnv...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return errAlreadyPrinted
		}
		return fmt.Errorf("invoke soroqctl: %w", err)
	}
	return nil
}

// resolveSoroqctl finds the soroqctl binary next to the running soroq executable, else on PATH.
func resolveSoroqctl() (string, error) {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "soroqctl")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	if path, err := exec.LookPath("soroqctl"); err == nil {
		return path, nil
	}
	return "", errors.New("engine lane requires the soroqctl binary (not found next to soroq or on PATH); " +
		"build it (go build ./backend/cmd/soroqctl) and run `soroqctl <release|patch|rollback> ios-engine ...` directly, " +
		"or place soroqctl alongside the soroq executable")
}

// withProjectReleaseChannel registers an UNFLAVORED iOS engine release on soroq.yaml's channel.
//
// A declared flavor already passes its own channel (resolveIOSEngineFlavorRoute), and an explicit
// --channel wins. Without either, the delegate's default ("stable") was used whatever soroq.yaml said,
// while the app and every patch use soroq.yaml's channel -- so an app on any other channel got a
// release its patches were refused against ("patch channel does not match release channel").
func withProjectReleaseChannel(head []string, projectDir string) []string {
	if hasFlag(head, "channel") {
		return head
	}
	status, err := inspectProject(projectDir)
	if err != nil {
		return head
	}
	if ch := strings.TrimSpace(status.Channel); ch != "" {
		return append(append([]string{}, head...), "--channel", ch)
	}
	return head
}
