package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	androidrelease "soroq/backend/internal/androidrelease"
)

const defaultControlPlaneAPI = "https://api.soroq.dev"
const defaultHostedSurfaceURL = "https://soroq.dev"

type projectCLIState struct {
	SchemaVersion      int                  `json:"schema_version"`
	LastAndroidRelease *androidReleaseState `json:"last_android_release,omitempty"`
	LastIOSRelease     *iosReleaseState     `json:"last_ios_release,omitempty"`
}

type androidReleaseState struct {
	UpdatedAt            time.Time `json:"updated_at"`
	APIBase              string    `json:"api_base"`
	AppID                string    `json:"app_id"`
	Channel              string    `json:"channel"`
	ReleaseID            string    `json:"release_id"`
	RuntimeID            string    `json:"runtime_id"`
	Version              string    `json:"version"`
	Arch                 string    `json:"arch"`
	ArtifactPath         string    `json:"artifact_path"`
	ManifestSigningKeyID string    `json:"manifest_signing_key_id,omitempty"`
	// Flavor is the Flutter build flavor of this release. nil = not recorded (a state written before
	// flavor support); a pointer to "" = recorded as unflavored.
	Flavor *string `json:"flavor,omitempty"`
}

type iosReleaseState struct {
	UpdatedAt            time.Time `json:"updated_at"`
	APIBase              string    `json:"api_base"`
	AppID                string    `json:"app_id"`
	Channel              string    `json:"channel"`
	ReleaseID            string    `json:"release_id"`
	RuntimeID            string    `json:"runtime_id"`
	Version              string    `json:"version"`
	Arch                 string    `json:"arch"`
	ManifestSigningKeyID string    `json:"manifest_signing_key_id,omitempty"`
}

type discoveredArtifact struct {
	Path    string
	ModTime time.Time
	Size    int64
}

func defaultAPIBase() string {
	value := strings.TrimSpace(os.Getenv("SOROQ_API"))
	if value != "" {
		return value
	}
	if creds, err := currentOperatorCredentials(""); err == nil && strings.TrimSpace(creds.APIBase) != "" {
		return strings.TrimRight(strings.TrimSpace(creds.APIBase), "/")
	}
	return defaultControlPlaneAPI
}

func runFlutterAndroidReleaseBuild(projectDir string, artifactType string, toolchainVersion string, extraArgs []string) error {
	target, err := normalizeAndroidBuildArtifactType(artifactType)
	if err != nil {
		return err
	}
	if err := releaseSoroqIsolatedResolution(projectDir); err != nil {
		return err
	}
	// A committed project build script is itself an explicit developer-authored opt-in: run it (and let
	// --toolchain prefer a cached toolchain over the legacy LOCAL_ENGINE/SOROQ_REPO_ROOT repo discovery).
	if ok, err := runProjectSoroqAndroidBuildScript(projectDir, target, toolchainVersion, extraArgs); ok || err != nil {
		return err
	}
	// No project build script. Resolve the engine source EXPLICITLY before any Flutter-bin lookup, so a
	// clean project (no cache, no --local-engine) BLOCKS with the exact missing-artifact list instead of
	// silently injecting --local-engine android_release_arm64 (the old repo-checkout hard-require) or a
	// cryptic "Soroq Flutter not found". This is the silent-default removal at the single choke point.
	source, err := resolveAndroidEngineSource(toolchainVersion, extraArgs)
	if err != nil {
		return err
	}
	flutterBin, err := resolveSoroqFlutterBin()
	if err != nil {
		return err
	}
	// Regenerate the bundled Soroq metadata asset from soroq.yaml (offline, no network) so the shipped
	// APK/AAB always carries a fresh, deterministic soroq/soroq_metadata.json — identical between the
	// base build and later candidate/patch builds. Runs only after the engine source + Flutter bin are
	// resolved, so a clean project still blocks first with the missing-artifact list. Best-effort on a
	// non-init'd project (no soroq.yaml). (The committed-build-script path is a legacy developer opt-in
	// that supplies its own metadata; the fresh-user flow goes through this fallback path.)
	if err := regenerateSoroqBundledMetadataForBuild(projectDir); err != nil {
		return err
	}
	// Cached toolchain: complete the minimal cached `out/` layout with the version-matched STOCK host
	// tooling + Gradle embedding from the resolved Soroq frontend, so `--local-engine` has a fully
	// Flutter-buildable engine-source tree. The SOROQ engine bytes (libflutter.so + gen_snapshot) are
	// NEVER replaced — they are the artifacts under test.
	if source.Kind == androidEngineSourceCachedToolchain {
		if err := completeAndroidLocalEngineLayout(source.BundleDir, flutterBin); err != nil {
			return fmt.Errorf("prepare cached Android toolchain local-engine layout: %w", err)
		}
	}
	// Make the build's ABIs explicit: every ABI a multi-ABI stack has, or a refusal for one it lacks.
	extraArgs, err = resolveAndroidTargetPlatformArgs(extraArgs, source, flutterBin)
	if err != nil {
		return err
	}
	effectiveExtraArgs := soroqAndroidBuildExtraArgsForSource(extraArgs, flutterBin, source)
	args := append([]string{"build", target, "--release"}, effectiveExtraArgs...)
	cmd := exec.Command(flutterBin, args...)
	cmd.Dir = projectDir
	cmd.Stdin = os.Stdin
	cmd.Env = soroqFlutterBuildEnv(os.Environ())
	cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_BUILD_RUST_JNI", "1")
	if androidABIs := soroqAndroidABIsForTargetPlatforms(effectiveExtraArgs); androidABIs != "" {
		cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_ANDROID_ABIS", androidABIs)
	}
	err = runSoroqBuildCommand(cmd, projectDir, "Building "+androidBuildTargetLabel(target)+" with Soroq Flutter", "android")
	if retryArgs, retry := iconTreeShakeFallbackArgs(err, effectiveExtraArgs); retry {
		args = append([]string{"build", target, "--release"}, retryArgs...)
		retryCmd := exec.Command(flutterBin, args...)
		retryCmd.Dir, retryCmd.Stdin, retryCmd.Env = cmd.Dir, cmd.Stdin, cmd.Env
		err = runSoroqBuildCommand(retryCmd, projectDir, "Building "+androidBuildTargetLabel(target)+" with Soroq Flutter (full icon font)", "android")
	}
	if err != nil {
		return errors.New("flutter " + strings.Join(args, " ") + " failed: " + err.Error())
	}
	return nil
}

// soroqFrontendChoice is the frontend the CLI will build with, and WHERE it came from.
//
// The provenance is not decoration. A build silently using a frontend the developer did not select
// produces artifacts whose identity nobody can account for afterwards, and the only trace is an
// absolute path buried in a build log. Every caller prints this.
type soroqFrontendChoice struct {
	Bin string
	// Provenance is one short human sentence: what selected this frontend.
	Provenance string
}

// resolveSoroqFlutterFrontend resolves the Soroq Flutter frontend's bin/flutter.
//
// TWO SOURCES, AND ONLY TWO:
//
//  1. $SOROQ_FLUTTER_BIN — the explicit override. Anything outside this user's own frontend store may
//     be used ONLY through this, because naming it is the developer's decision and it is auditable.
//  2. the frontend installed for THIS home: `~/.soroq/frontends/<active>/...`, resolved from
//     `os.UserHomeDir()` and verified to live under that root.
//
// WHAT WAS REMOVED, AND WHY. Two silent fallbacks used to sit between them:
//
//   - `exec.LookPath("soroq-flutter")`. PATH is not home-relative and is not the developer's frontend
//     selection. A stale shim left on PATH by an old install would win over the frontend the user
//     just installed and activated, with nothing said.
//   - `~/development/soroq-forks/...`. A dev-machine checkout that outranked the recorded install.
//
// Both could select a frontend from outside the active store without a word in the output. That is
// the class of defect this function now refuses: an external frontend is reachable, but only by name.
//
// NOTE ON WHAT PROMPTED THIS. An audit of a hosted-only acceptance lane reported that a build run
// with an isolated HOME had used the developer's real-home frontend. On investigation that did NOT
// reproduce — a fresh isolated-HOME build resolves the isolated frontend and its log contains zero
// references to the real home. The original observation was a reading error in the diagnostic, not in
// the resolver. The hardening below stands on its own merits: the two fallbacks really could select
// an external frontend silently, whether or not they did on that occasion.
func resolveSoroqFlutterFrontend() (soroqFrontendChoice, error) {
	if flutterBin := strings.TrimSpace(os.Getenv("SOROQ_FLUTTER_BIN")); flutterBin != "" {
		return soroqFrontendChoice{
			Bin:        flutterBin,
			Provenance: "explicit SOROQ_FLUTTER_BIN",
		}, nil
	}
	if platformFrontendPin.Bin != "" {
		return platformFrontendPin, nil
	}
	root, rootErr := frontendsRoot()
	flutterBin, err := resolveInstalledFrontendFlutterBin()
	if err == nil && strings.TrimSpace(flutterBin) != "" {
		if rootErr == nil && !pathIsWithin(root, flutterBin) {
			// The active record named a binary outside this home's store. Refuse rather than use it:
			// a record that points elsewhere is exactly the silent cross-home selection this guards.
			return soroqFrontendChoice{}, fmt.Errorf(
				"the active frontend record points outside this user's frontend store\n"+
					"  record: %s\n  store:  %s\n"+
					"Re-run `soroq frontend install`, or name it deliberately with SOROQ_FLUTTER_BIN",
				flutterBin, root)
		}
		version := "installed frontend"
		if active, ok, aerr := loadActiveFrontend(); aerr == nil && ok && strings.TrimSpace(active.Version) != "" {
			version = "installed frontend " + active.Version
		}
		return soroqFrontendChoice{
			Bin:        flutterBin,
			Provenance: version + " (" + root + ")",
		}, nil
	}
	return soroqFrontendChoice{}, errors.New(
		"no Soroq Flutter frontend is installed for this user; run `soroq frontend install <version> --api <base>`, " +
			"or set SOROQ_FLUTTER_BIN to a Soroq Flutter fork's bin/flutter to use one from elsewhere")
}

// pathIsWithin reports whether path is root or sits under it, after resolving symlinks on both sides
// so a link out of the store cannot pass as a member of it.
func pathIsWithin(root, path string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	if r, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = r
	}
	if p, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = p
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveSoroqFlutterBin keeps the old signature for the nine call sites that only need the path.
// It PRINTS the provenance, so no build can select a frontend without saying which one.
func resolveSoroqFlutterBin() (string, error) {
	choice, err := resolveSoroqFlutterFrontend()
	if err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "soroq frontend: %s\n  %s\n", choice.Bin, choice.Provenance)
	return choice.Bin, nil
}

func soroqFlutterBuildEnv(env []string) []string {
	if strings.TrimSpace(envValue(env, "JAVA_HOME")) == "" {
		androidStudioJava := "/Applications/Android Studio.app/Contents/jbr/Contents/Home"
		if info, err := os.Stat(androidStudioJava); err == nil && info.IsDir() {
			env = appendDefaultEnv(env, "JAVA_HOME", androidStudioJava)
			env = prependPath(env, filepath.Join(androidStudioJava, "bin"))
		}
	}
	if strings.TrimSpace(envValue(env, "ANDROID_HOME")) == "" {
		if home, _ := os.UserHomeDir(); home != "" {
			androidHome := filepath.Join(home, "Library", "Android", "sdk")
			if info, err := os.Stat(androidHome); err == nil && info.IsDir() {
				env = appendDefaultEnv(env, "ANDROID_HOME", androidHome)
			}
		}
	}
	return env
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

func prependPath(env []string, dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return env
	}
	for index, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			env[index] = "PATH=" + dir + string(os.PathListSeparator) + strings.TrimPrefix(entry, "PATH=")
			return env
		}
	}
	return append(env, "PATH="+dir)
}

func runProjectSoroqAndroidBuildScript(projectDir string, target string, toolchainVersion string, extraArgs []string) (bool, error) {
	var buildScriptName string
	switch target {
	case "appbundle":
		buildScriptName = "build_soroq_local_engine_aab.sh"
	case "apk":
		buildScriptName = "build_soroq_local_engine_apk.sh"
	default:
		return false, nil
	}

	buildScriptPath := filepath.Join(projectDir, "scripts", buildScriptName)
	info, err := os.Stat(buildScriptPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if info.IsDir() {
		return true, fmt.Errorf("Soroq Android build helper is a directory: %s", buildScriptPath)
	}

	effectiveExtraArgs := soroqAndroidBuildHelperExtraArgs(extraArgs)
	cmd := exec.Command("bash", buildScriptPath)
	cmd.Dir = projectDir
	cmd.Stdin = os.Stdin
	cmd.Env = append(os.Environ(),
		"APP_DIR="+projectDir,
		"BUILD_MODE=release",
		"FLUTTER_EXTRA_ARGS="+strings.Join(effectiveExtraArgs, " "),
	)
	cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_BUILD_RUST_JNI", "1")
	if androidABIs := soroqAndroidABIsForTargetPlatforms(effectiveExtraArgs); androidABIs != "" {
		cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_ANDROID_ABIS", androidABIs)
	}
	cmd.Env = appendDefaultEnv(cmd.Env, "LOCAL_ENGINE", "android_release_arm64")
	cmd.Env = appendDefaultEnv(cmd.Env, "LOCAL_ENGINE_HOST", "host_release_arm64")
	// Engine-source preference (T006): when a cached Android toolchain is selected (--toolchain),
	// point the build script at the cached bundle dir instead of discovering a local repo checkout via
	// SOROQ_REPO_ROOT. With no --toolchain the script keeps its existing developer-opt-in behavior
	// (its own SOROQ_REPO_ROOT discovery / committed engine). GATED here: no Android engine artifacts
	// exist in this checkout, so the cached-toolchain branch is wired but not empirically buildable.
	if version := strings.TrimSpace(toolchainVersion); version != "" {
		if dir, err := androidCachedToolchainBundleDir(version); err == nil {
			if _, statErr := os.Stat(filepath.Join(dir, "engine.json")); statErr != nil {
				return true, fmt.Errorf("android toolchain %q is not installed (no engine.json under %s); run `soroq toolchain install %s --api <base>` first: %w", version, dir, version, statErr)
			}
			cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_ANDROID_TOOLCHAIN_DIR", dir)
			cmd.Env = appendDefaultEnv(cmd.Env, "SOROQ_TOOLCHAIN_VERSION", version)
		}
	} else if repoRoot := discoverSoroqRepoRoot(projectDir); repoRoot != "" && strings.TrimSpace(os.Getenv("SOROQ_REPO_ROOT")) == "" {
		cmd.Env = append(cmd.Env, "SOROQ_REPO_ROOT="+repoRoot)
	}
	err = runSoroqBuildCommand(cmd, projectDir, "Building "+androidBuildTargetLabel(target)+" with project helper", "android")
	if retryArgs, retry := iconTreeShakeFallbackArgs(err, effectiveExtraArgs); retry {
		retryCmd := exec.Command("bash", buildScriptPath)
		retryCmd.Dir, retryCmd.Stdin = cmd.Dir, cmd.Stdin
		retryCmd.Env = append(append([]string{}, cmd.Env...), "FLUTTER_EXTRA_ARGS="+strings.Join(retryArgs, " "))
		err = runSoroqBuildCommand(retryCmd, projectDir, "Building "+androidBuildTargetLabel(target)+" with project helper (full icon font)", "android")
	}
	if err != nil {
		return true, errors.New(buildScriptPath + " failed: " + err.Error())
	}
	return true, nil
}

func androidBuildTargetLabel(target string) string {
	switch strings.TrimSpace(target) {
	case "apk":
		return "Android APK"
	case "appbundle":
		return "Android app bundle"
	default:
		return "Android release artifact"
	}
}

func androidArtifactTypeForCommand(artifactPath string) string {
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(artifactPath)), ".")) {
	case "apk":
		return "apk"
	case "aab":
		return "aab"
	default:
		return "aab"
	}
}

func runSoroqBuildCommand(cmd *exec.Cmd, projectDir string, label string, platform string) error {
	started := cliNow()
	logFile, logPath, err := openSoroqBuildLog(projectDir, platform, cmd.Args)
	if err != nil {
		return fmt.Errorf("prepare %s build log: %w", platform, err)
	}
	progress := startCLIProgress(label)
	settings := currentCLIOutputSettings()
	sink := &buildOutputSink{log: logFile, progress: progress, verbose: settings.Verbose}
	stdout := &redactingLineWriter{sink: sink, stream: os.Stdout}
	stderr := &redactingLineWriter{sink: sink, stream: os.Stderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := waitForCLICommand(cmd, func() {
		if cmd.Process == nil {
			return
		}
		_ = cmd.Process.Signal(os.Interrupt)
	}, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	stdout.Flush()
	stderr.Flush()
	output := sink.output()
	writeErr := sink.logError()
	syncErr := logFile.Sync()
	closeErr := logFile.Close()
	duration := cliNow().Sub(started).Round(time.Second)
	if duration < 0 {
		duration = 0
	}
	progress.Finish(runErr == nil, "log: "+logPath)
	for _, line := range summarizeSoroqBuildOutput(output, runErr == nil) {
		if !settings.Quiet && !settings.JSON && !settings.Verbose {
			fmt.Fprintln(os.Stderr, line)
		}
	}
	if runErr == nil && !settings.Quiet && !settings.JSON {
		fmt.Fprintf(os.Stderr, "Build log: %s\n", logPath)
	}
	if runErr != nil {
		return &soroqBuildFailure{
			err:    fmt.Errorf("build command failed after %s; full log: %s; rerun with --verbose for raw output: %w", duration, logPath, runErr),
			output: output,
		}
	}
	if writeErr != nil {
		return fmt.Errorf("build succeeded but writing build log %s failed: %w", logPath, writeErr)
	}
	if syncErr != nil {
		return fmt.Errorf("build succeeded but syncing build log %s failed: %w", logPath, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("build succeeded but closing build log %s failed: %w", logPath, closeErr)
	}
	return nil
}

func openSoroqBuildLog(projectDir string, platform string, args []string) (*os.File, string, error) {
	logsDir := filepath.Join(projectDir, ".soroq", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return nil, "", err
	}
	platform = strings.TrimSpace(platform)
	if platform == "" {
		platform = "build"
	}
	logPath := filepath.Join(logsDir, time.Now().UTC().Format("20060102T150405.000000000Z")+"-"+platform+"-build.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", err
	}
	if len(args) > 0 {
		if _, err := fmt.Fprintf(logFile, "$ %s\n\n", redactCLIText(strings.Join(args, " "))); err != nil {
			_ = logFile.Close()
			return nil, "", err
		}
	}
	return logFile, logPath, nil
}

// cliVerboseRequested is set by a command's --verbose flag. It ORs with the SOROQ_VERBOSE
// env var so raw subprocess output (flutter / xcode / pub) is streamed either way; the
// default is a phase timeline with redacted output retained in .soroq/logs.
var cliVerboseRequested bool

func soroqVerboseBuildOutput() bool {
	if cliVerboseRequested {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SOROQ_VERBOSE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func writeSoroqBuildLog(projectDir string, platform string, args []string, output []byte) (string, error) {
	logsDir := filepath.Join(projectDir, ".soroq", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return "", err
	}
	platform = strings.TrimSpace(platform)
	if platform == "" {
		platform = "build"
	}
	logPath := filepath.Join(logsDir, time.Now().UTC().Format("20060102T150405.000000000Z")+"-"+platform+"-build.log")
	var builder strings.Builder
	if len(args) > 0 {
		builder.WriteString("$ ")
		builder.WriteString(redactCLIText(strings.Join(args, " ")))
		builder.WriteString("\n\n")
	}
	builder.WriteString(redactCLIText(string(output)))
	if !strings.HasSuffix(builder.String(), "\n") {
		builder.WriteByte('\n')
	}
	return logPath, os.WriteFile(logPath, []byte(builder.String()), 0o600)
}

func summarizeSoroqBuildOutput(output []byte, success bool) []string {
	lines := strings.Split(string(output), "\n")
	if success {
		var built []string
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if isFlutterBuiltLine(trimmed) {
				built = append(built, normalizeFlutterBuiltLine(trimmed))
			}
		}
		if len(built) > 0 {
			return built
		}
		return []string{"Build finished."}
	}

	var important []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isNoisyFlutterBuildLine(trimmed) {
			continue
		}
		important = append(important, trimmed)
	}
	const maxLines = 24
	if len(important) > maxLines {
		important = important[len(important)-maxLines:]
	}
	if len(important) == 0 {
		return []string{"Build failed."}
	}
	return append([]string{"Build failed:"}, important...)
}

func isFlutterBuiltLine(line string) bool {
	if !strings.Contains(line, "Built ") || !strings.Contains(line, "build/") {
		return false
	}
	return strings.Contains(line, ".apk") || strings.Contains(line, ".aab")
}

func normalizeFlutterBuiltLine(line string) string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "✓ ")
	line = strings.TrimPrefix(line, "√ ")
	return line
}

func isNoisyFlutterBuildLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	if lower == "" {
		return true
	}
	noisyPrefixes := []string{
		"warning: flutter support for your project's gradle version",
		"warning: flutter support for your project's android gradle plugin version",
		"warning: flutter support for your project's kotlin version",
		"warning: your android app project:",
		"warning: your app uses the following plugins",
		"potential fix:",
		"alternatively, use the flag",
		"for more information, see",
		"please migrate your app to built-in kotlin",
		"please check the changelogs",
		"if no such version exists",
		"if you are a plugin author",
		"future versions of flutter will fail",
		"project does not support flutter build mode:",
		"font asset ",
		"resolving dependencies",
		"downloading packages",
		"got dependencies",
		"changed ",
		"try `flutter pub outdated`",
		"running gradle task ",
	}
	for _, prefix := range noisyPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	noisyContains := []string{
		"packages have newer versions incompatible with dependency constraints",
		"applies the kotlin gradle plugin",
		"https://docs.flutter.dev/release/breaking-changes/migrate-to-built-in-kotlin",
		"https://docs.gradle.org/current/userguide/gradle_wrapper.html",
	}
	for _, fragment := range noisyContains {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func soroqAndroidBuildHelperExtraArgs(extraArgs []string) []string {
	effectiveArgs := append([]string{}, extraArgs...)
	// Icon fonts are tree-shaken, as in any Flutter release build (see icon_glyph_guard.go): the store
	// build ships only the glyphs it uses, and `soroq patch` refuses a patch that needs one it lacks. An
	// explicit --tree-shake-icons / --no-tree-shake-icons from the caller is passed through untouched;
	// an app Flutter cannot shake (non-constant IconData) is rebuilt with the full font automatically
	// (iconTreeShakeFallbackArgs). This single choke point is shared by the direct-flutter build path
	// and the custom build-script path (FLUTTER_EXTRA_ARGS), so both builds agree.
	for _, arg := range effectiveArgs {
		if arg == "--target-platform" || strings.HasPrefix(arg, "--target-platform=") {
			return effectiveArgs
		}
	}
	return append(effectiveArgs, "--target-platform", "android-arm64")
}

// soroqAndroidBuildExtraArgsForSource builds the flutter passthrough args for the resolved engine
// source. For a CACHED TOOLCHAIN it points --local-engine-src-path at the cached bundle dir (no repo
// checkout, no SOROQ_REPO_ROOT discovery) instead of the legacy repo path. For the ADVANCED
// --local-engine opt-in it preserves the existing fallback behavior. The resolver upstream already
// guaranteed exactly one of these two sources (a clean project blocked before reaching here).
//
// NOTE: the cached-toolchain branch is GATED in this checkout — no Android engine.json layout exists to
// build against — so the src-path wiring is the documented seam, never a fabricated build.
func soroqAndroidBuildExtraArgsForSource(extraArgs []string, flutterBin string, source androidEngineSource) []string {
	if source.Kind == androidEngineSourceCachedToolchain {
		effectiveArgs := soroqAndroidBuildHelperExtraArgs(extraArgs)
		if !hasFlutterFlag(effectiveArgs, "--local-engine") {
			effectiveArgs = append(effectiveArgs, "--local-engine", "android_release_arm64")
		}
		if !hasFlutterFlag(effectiveArgs, "--local-engine-host") {
			effectiveArgs = append(effectiveArgs, "--local-engine-host", "host_release_arm64")
		}
		if !hasFlutterFlag(effectiveArgs, "--local-engine-src-path") {
			if engineSrc := androidEngineSrcPathFromBundleDir(source.BundleDir); engineSrc != "" {
				effectiveArgs = append(effectiveArgs, "--local-engine-src-path", engineSrc)
			}
		}
		return effectiveArgs
	}
	return soroqAndroidFallbackBuildExtraArgs(extraArgs, flutterBin)
}

func soroqAndroidFallbackBuildExtraArgs(extraArgs []string, flutterBin string) []string {
	effectiveArgs := soroqAndroidBuildHelperExtraArgs(extraArgs)
	if !hasFlutterFlag(effectiveArgs, "--local-engine") {
		effectiveArgs = append(effectiveArgs, "--local-engine", "android_release_arm64")
	}
	if !hasFlutterFlag(effectiveArgs, "--local-engine-host") {
		effectiveArgs = append(effectiveArgs, "--local-engine-host", "host_release_arm64")
	}
	if !hasFlutterFlag(effectiveArgs, "--local-engine-src-path") {
		if engineSrc := resolveSoroqLocalEngineSrcPath(flutterBin); engineSrc != "" {
			effectiveArgs = append(effectiveArgs, "--local-engine-src-path", engineSrc)
		}
	}
	return effectiveArgs
}

func hasFlutterFlag(args []string, flagName string) bool {
	for _, arg := range args {
		if arg == flagName || strings.HasPrefix(arg, flagName+"=") {
			return true
		}
	}
	return false
}

func resolveSoroqLocalEngineSrcPath(flutterBin string) string {
	var candidates []string
	for _, envKey := range []string{"SOROQ_ENGINE_SRC", "FLUTTER_ENGINE"} {
		if value := strings.TrimSpace(os.Getenv(envKey)); value != "" {
			candidates = append(candidates, soroqEngineSrcCandidates(value)...)
		}
	}
	if strings.TrimSpace(flutterBin) != "" {
		if resolved, err := filepath.EvalSymlinks(flutterBin); err == nil && strings.TrimSpace(resolved) != "" {
			candidates = append(candidates, soroqEngineSrcCandidatesFromFlutterBin(resolved)...)
		}
		candidates = append(candidates, soroqEngineSrcCandidatesFromFlutterBin(flutterBin)...)
	}
	if home, _ := os.UserHomeDir(); strings.TrimSpace(home) != "" {
		candidates = append(candidates,
			filepath.Join(home, "development", "soroq-forks", "flutter-sdk-src", "engine", "src"),
			filepath.Join(home, "development", "soroq-forks", "flutter-sdk-3.28-src", "engine", "src"),
			filepath.Join(home, "development", "soroq-forks", "src"),
		)
	}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		candidate = filepath.Clean(strings.TrimSpace(candidate))
		if candidate == "." || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if isUsableSoroqLocalEngineSrcPath(candidate) {
			return candidate
		}
	}
	return ""
}

func soroqEngineSrcCandidatesFromFlutterBin(flutterBin string) []string {
	flutterBin = filepath.Clean(strings.TrimSpace(flutterBin))
	if flutterBin == "." {
		return nil
	}
	flutterRoot := filepath.Dir(filepath.Dir(flutterBin))
	return []string{
		filepath.Join(flutterRoot, "engine", "src"),
		filepath.Join(filepath.Dir(flutterRoot), "src"),
	}
}

func soroqEngineSrcCandidates(path string) []string {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "." {
		return nil
	}
	return []string{
		path,
		filepath.Join(path, "engine", "src"),
		filepath.Join(path, "src"),
		filepath.Join(path, "flutter-sdk-src", "engine", "src"),
		filepath.Join(path, "soroq-forks", "flutter-sdk-src", "engine", "src"),
		filepath.Join(path, "soroq-forks", "src"),
	}
}

func isUsableSoroqLocalEngineSrcPath(path string) bool {
	info, err := os.Stat(filepath.Join(path, "out"))
	return err == nil && info.IsDir()
}

func soroqAndroidABIsForTargetPlatforms(extraArgs []string) string {
	var targetPlatforms []string
	for index := 0; index < len(extraArgs); index++ {
		arg := strings.TrimSpace(extraArgs[index])
		if arg == "--target-platform" {
			if index+1 < len(extraArgs) {
				targetPlatforms = append(targetPlatforms, strings.Split(extraArgs[index+1], ",")...)
			}
			continue
		}
		if value, ok := strings.CutPrefix(arg, "--target-platform="); ok {
			targetPlatforms = append(targetPlatforms, strings.Split(value, ",")...)
		}
	}

	var abis []string
	seen := map[string]bool{}
	for _, targetPlatform := range targetPlatforms {
		var abi string
		switch strings.TrimSpace(targetPlatform) {
		case "android-arm":
			abi = "armeabi-v7a"
		case "android-arm64":
			abi = "arm64-v8a"
		case "android-x64":
			abi = "x86_64"
		default:
			continue
		}
		if !seen[abi] {
			seen[abi] = true
			abis = append(abis, abi)
		}
	}
	return strings.Join(abis, ",")
}

func appendDefaultEnv(env []string, key string, value string) []string {
	prefix := key + "="
	for index, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if strings.TrimSpace(strings.TrimPrefix(entry, prefix)) == "" {
				env[index] = prefix + value
			}
			return env
		}
	}
	return append(env, prefix+value)
}

func discoverSoroqRepoRoot(projectDir string) string {
	dir := filepath.Clean(projectDir)
	for {
		if _, err := os.Stat(filepath.Join(dir, "scripts", "engine_env.sh")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func normalizeAndroidBuildArtifactType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "aab", "appbundle", "bundle":
		return "appbundle", nil
	case "apk":
		return "apk", nil
	default:
		return "", errors.New("--artifact-type must be aab or apk; got " + strconv.Quote(raw))
	}
}

func validateProjectIdentity(status projectStatus) error {
	if !status.HasPubspec {
		return errors.New("pubspec.yaml not found in " + status.ProjectDir)
	}
	if !status.HasSoroqConfig {
		return errors.New("soroq.yaml not found in " + status.ProjectDir + "; run `soroq init` first")
	}
	if !status.HasSoroqFlutterDependency {
		return errors.New("pubspec.yaml at " + status.PubspecPath + " does not declare a soroq_flutter dependency; run `flutter pub add soroq_flutter`")
	}
	if strings.TrimSpace(status.AppID) == "" {
		return errors.New("soroq.yaml at " + status.SoroqConfigPath + " is missing app_id")
	}
	if !status.AppIDLooksValid {
		return errors.New("soroq.yaml app_id " + strconv.Quote(status.AppID) + " should be a stable Soroq app id using letters, numbers, dots, underscores, or hyphens")
	}
	if status.RuntimeIDStrategy != "manifest_trust_v1" || !status.HasManifestTrust {
		return errors.New("soroq.yaml at " + status.SoroqConfigPath + " is missing hosted manifest trust; run `soroq init --force` to refresh it")
	}
	if !status.HasAutoUpdateConfig {
		return errors.New("Soroq auto-update config is missing or has no base_url; run `soroq init --force`")
	}
	if !status.PubspecHasAutoUpdateAsset {
		return errors.New("pubspec.yaml at " + status.PubspecPath + " does not package " + soroqAutoUpdateConfigAsset + "; run `soroq init --force`")
	}
	return nil
}

func projectStatePath(projectDir string) string {
	return filepath.Join(projectDir, ".soroq", "cli-state.json")
}

func projectReleaseArtifactPath(projectDir, releaseID, artifactPath string) string {
	releaseDir := filepath.Join(projectDir, ".soroq", "releases", slugifyReleaseID(releaseID))
	fileName := filepath.Base(filepath.Clean(artifactPath))
	if strings.TrimSpace(fileName) == "" || fileName == "." || fileName == string(filepath.Separator) {
		fileName = "android-release" + filepath.Ext(artifactPath)
	}
	return filepath.Join(releaseDir, fileName)
}

func stashAndroidReleaseArtifact(projectDir string, releaseID string, artifactPath string) (string, error) {
	resolvedPath := filepath.Clean(artifactPath)
	stashedPath := projectReleaseArtifactPath(projectDir, releaseID, resolvedPath)
	if filepath.Clean(stashedPath) == resolvedPath {
		return stashedPath, nil
	}
	if err := os.MkdirAll(filepath.Dir(stashedPath), 0o755); err != nil {
		return "", err
	}
	source, err := os.Open(resolvedPath)
	if err != nil {
		return "", err
	}
	defer source.Close()

	tmpPath := stashedPath + ".tmp"
	target, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(target, source); err != nil {
		_ = target.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := target.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, stashedPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return stashedPath, nil
}

func loadProjectCLIState(projectDir string) (projectCLIState, error) {
	statePath := projectStatePath(projectDir)
	bytes, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return projectCLIState{SchemaVersion: 1}, nil
	}
	if err != nil {
		return projectCLIState{}, err
	}
	var state projectCLIState
	if err := json.Unmarshal(bytes, &state); err != nil {
		return projectCLIState{}, err
	}
	if state.SchemaVersion == 0 {
		state.SchemaVersion = 1
	}
	return state, nil
}

func saveProjectCLIState(projectDir string, state projectCLIState) error {
	if state.SchemaVersion == 0 {
		state.SchemaVersion = 1
	}
	stateDir := filepath.Dir(projectStatePath(projectDir))
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	bytes, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	bytes = append(bytes, '\n')
	statePath := projectStatePath(projectDir)
	tmpPath := statePath + ".tmp"
	if err := os.WriteFile(tmpPath, bytes, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, statePath)
}

func discoverDefaultAndroidArtifact(projectDir string) (string, error) {
	artifacts, err := discoverAndroidArtifacts(projectDir)
	if err != nil {
		return "", err
	}
	if len(artifacts) == 0 {
		return "", os.ErrNotExist
	}
	return artifacts[0].Path, nil
}

func discoverCompatibleCandidateArtifact(projectDir string, baseSnapshot *androidrelease.Snapshot) (string, error) {
	return discoverCompatibleCandidateArtifactForFlavor(projectDir, baseSnapshot, "")
}

// discoverCompatibleCandidateArtifactForFlavor is discoverCompatibleCandidateArtifact restricted to one
// flavor's output locations ("" = the unflavored locations, unchanged).
func discoverCompatibleCandidateArtifactForFlavor(projectDir string, baseSnapshot *androidrelease.Snapshot, flavor string) (string, error) {
	artifacts, err := discoverAndroidArtifactsForFlavor(projectDir, flavor)
	if err != nil {
		return "", err
	}
	basePath := filepath.Clean(baseSnapshot.Artifact.Path)
	for _, artifact := range artifacts {
		if filepath.Clean(artifact.Path) == basePath {
			continue
		}
		candidateSnapshot, err := androidrelease.CaptureSnapshot(artifact.Path)
		if err != nil {
			continue
		}
		report := androidrelease.CompareSnapshots(baseSnapshot, candidateSnapshot)
		if report.Compatible || releaseIdentityMatchesIgnoringNativeLibraries(report) {
			return artifact.Path, nil
		}
	}
	return "", os.ErrNotExist
}

func discoverSamePathCandidateArtifactAfterBuild(projectDir string, baseSnapshot *androidrelease.Snapshot) (string, error) {
	return discoverSamePathCandidateArtifactAfterBuildForFlavor(projectDir, baseSnapshot, "")
}

func discoverSamePathCandidateArtifactAfterBuildForFlavor(projectDir string, baseSnapshot *androidrelease.Snapshot, flavor string) (string, error) {
	artifactPath, err := discoverDefaultAndroidArtifactForFlavor(projectDir, flavor)
	if err != nil {
		return "", err
	}
	if filepath.Clean(artifactPath) != filepath.Clean(baseSnapshot.Artifact.Path) {
		return "", os.ErrNotExist
	}
	candidateSnapshot, err := androidrelease.CaptureSnapshot(artifactPath)
	if err != nil {
		return "", err
	}
	report := androidrelease.CompareSnapshots(baseSnapshot, candidateSnapshot)
	if report.Compatible || releaseIdentityMatchesIgnoringNativeLibraries(report) {
		return artifactPath, nil
	}
	return "", os.ErrNotExist
}

func releaseIdentityMatchesIgnoringNativeLibraries(report androidrelease.ComparisonReport) bool {
	for _, check := range report.Checks {
		if check.ID == "native_libraries" {
			continue
		}
		if !check.Passed {
			return false
		}
	}
	return true
}

func discoverAndroidArtifacts(projectDir string) ([]discoveredArtifact, error) {
	patterns := []string{
		filepath.Join(projectDir, "release-candidates", "*.aab"),
		filepath.Join(projectDir, "release-candidates", "*.apk"),
		filepath.Join(projectDir, "build", "app", "outputs", "bundle", "release", "*.aab"),
		filepath.Join(projectDir, "build", "app", "outputs", "apk", "release", "*.apk"),
		filepath.Join(projectDir, "build", "app", "outputs", "flutter-apk", "app-release.apk"),
	}
	byPath := map[string]discoveredArtifact{}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			cleanPath := filepath.Clean(match)
			info, err := os.Stat(cleanPath)
			if err != nil || info.IsDir() {
				continue
			}
			byPath[cleanPath] = discoveredArtifact{
				Path:    cleanPath,
				ModTime: info.ModTime(),
				Size:    info.Size(),
			}
		}
	}
	artifacts := make([]discoveredArtifact, 0, len(byPath))
	for _, artifact := range byPath {
		artifacts = append(artifacts, artifact)
	}
	sort.Slice(artifacts, func(i, j int) bool {
		if artifacts[i].ModTime.Equal(artifacts[j].ModTime) {
			if filepath.Ext(artifacts[i].Path) != filepath.Ext(artifacts[j].Path) {
				return filepath.Ext(artifacts[i].Path) == ".aab"
			}
			if artifacts[i].Size != artifacts[j].Size {
				return artifacts[i].Size > artifacts[j].Size
			}
			return artifacts[i].Path < artifacts[j].Path
		}
		return artifacts[i].ModTime.After(artifacts[j].ModTime)
	})
	return artifacts, nil
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	wasSet := false
	fs.Visit(func(flag *flag.Flag) {
		if flag.Name == name {
			wasSet = true
		}
	})
	return wasSet
}

// platformFrontendPin is the frontend soroq.lock pins for the platform the current command builds.
//
// ONE ACTIVE FRONTEND PER MACHINE IS NOT ENOUGH. Android and iOS can need different frontends for the
// same Flutter version (the multi-ABI Android frontend, the R6 iOS one), and `soroq setup` activates
// them in turn, so the active record names whichever was installed last. A release built with the
// other platform's frontend is wrong in ways a build does not catch: the Campus app's first Android
// release came out arm64-only with engine-less 32-bit directories. A platform's release and patch
// commands therefore select the frontend soroq.lock pins for that platform when it is installed.
var platformFrontendPin soroqFrontendChoice

// iosPatchBaseFrontend is the frontend an iOS PATCH must use: the one declaring the toolchain whose
// engine built the base (see deriveIOSPatchToolchainFromBase). It outranks soroq.lock, whose pin is the
// latest release's and not necessarily this base's.
var iosPatchBaseFrontend soroqFrontendChoice

// pinFrontendForPlatform selects, for the rest of this command, the frontend soroq.lock pins for
// platform. An explicit SOROQ_FLUTTER_BIN still wins. When the pinned frontend is not installed it says
// so and leaves the active frontend in charge.
func pinFrontendForPlatform(projectDir, platform string) {
	platformFrontendPin = soroqFrontendChoice{}
	if strings.TrimSpace(os.Getenv("SOROQ_FLUTTER_BIN")) != "" {
		return
	}
	if platform == "ios" && iosPatchBaseFrontend.Bin != "" {
		platformFrontendPin = iosPatchBaseFrontend
		return
	}
	if strings.TrimSpace(projectDir) == "" {
		projectDir = "."
	}
	lock, err := loadSoroqLock(projectDir)
	if err != nil {
		return
	}
	pin, ok := lock.Platforms[platform]
	version := strings.TrimSpace(pin.FrontendVersion)
	if !ok || version == "" {
		return
	}
	dir, err := frontendVersionDir(version)
	if err != nil {
		return
	}
	bin := filepath.Join(dir, defaultFrontendSubdir, "bin", "flutter")
	if info, err := os.Stat(bin); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		platformFrontendPin = soroqFrontendChoice{
			Bin:        bin,
			Provenance: "soroq.lock pin for " + platform + ": " + version,
		}
		return
	}
	fmt.Fprintf(os.Stderr, "warning: soroq.lock pins frontend %s for %s, but it is not installed; using the active frontend. Run `soroq setup %s` to install it.\n", version, platform, platform)
}
