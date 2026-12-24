package main

// freehand_dart_defines.go -- the constants a build is compiled with (`--dart-define`, the build mode).
//
// A freehand patch module is made from a kernel the CLI compiles itself. Everything `String.fromEnvironment`
// and `bool.fromEnvironment` answer is decided in that compilation, so it must be given exactly what the store
// build was given:
//
//   - the build mode. The kernel used to be compiled with dart.vm.profile=true / dart.vm.product=false while the
//     app is a release build: patched code saw kReleaseMode == false (and picked the wrong branch of any
//     `kReleaseMode ? production : staging`), and carried framework code under `!kReleaseMode` the store build
//     never had (a patched app aborted in Timeline_reportTaskEvent on its first frame);
//   - the defines. They were dropped, so a patched function read '' where the store build read its API URL.
//
// Flutter writes the defines it compiled with, its own FLUTTER_* ones included, to ios/Flutter/Generated.xcconfig:
// a release records that list. A patch takes Flutter's own from the release's record (they describe the installed
// app) and the developer's from its command line, or from the release when the command names none.
//
// An Android patch is a whole Flutter build, so its defines are whatever the command names; a command that names none
// is given the release's there too (androidDartDefinesFile), or the patch would silently clear them.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// flutterOwnDefines are the names Flutter sets itself and refuses from the developer.
var flutterOwnDefines = map[string]bool{
	"FLUTTER_APP_FLAVOR":            true,
	"FLUTTER_BUILD_NAME":            true,
	"FLUTTER_BUILD_NUMBER":          true,
	"FLUTTER_VERSION":               true,
	"FLUTTER_CHANNEL":               true,
	"FLUTTER_GIT_URL":               true,
	"FLUTTER_FRAMEWORK_REVISION":    true,
	"FLUTTER_ENGINE_REVISION":       true,
	"FLUTTER_DART_VERSION":          true,
	"FLUTTER_ENABLED_FEATURE_FLAGS": true,
}

// freehandAppBuild is what a store build's Dart was compiled as: the inputs a release's source kernel must share.
type freehandAppBuild struct {
	flavor      string
	dartMode    string // freehandRecipeReleaseMode or freehandRecipeProfileMode
	dartDefines []string
}

// freehandTargetOS is the system flutter_tools compiles an iOS app for (`--target-os`). The analyzer drops from the
// source kernels what the compiler drops for it (`if (Platform.isAndroid)`). The host harness, whose programs run on
// this machine, sets "".
var freehandTargetOS = "ios"

func withFreehandTargetOS(args []string) []string {
	if freehandTargetOS == "" {
		return args
	}
	return append(args, "--target-os", freehandTargetOS)
}

func dartDefineKey(define string) string {
	k, _, _ := strings.Cut(define, "=")
	return k
}

// splitDartDefines separates the developer's defines from Flutter's own, keeping their order.
func splitDartDefines(defines []string) (developer, flutter []string) {
	developer, flutter = []string{}, []string{}
	for _, d := range defines {
		if flutterOwnDefines[dartDefineKey(d)] {
			flutter = append(flutter, d)
		} else {
			developer = append(developer, d)
		}
	}
	return developer, flutter
}

// multiOptionValues are the values of a repeatable Flutter option, `--name=value` or `--name value`.
func multiOptionValues(args []string, names ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		for _, n := range names {
			if v, ok := strings.CutPrefix(args[i], "--"+n+"="); ok {
				out = append(out, v)
				break
			}
			if args[i] == "--"+n && i+1 < len(args) {
				out = append(out, args[i+1])
				i++
				break
			}
			// A one-letter name is an abbreviation: `-Dkey=value`, `-D key=value`.
			if v, ok := strings.CutPrefix(args[i], "-"+n); ok && len(n) == 1 {
				if v == "" && i+1 < len(args) {
					i++
					v = args[i]
				}
				out = append(out, v)
				break
			}
		}
	}
	return out
}

// passthroughDartDefines are the defines the developer's Flutter arguments set, in the order Flutter compiles them:
// the --dart-define-from-file entries (a later file wins), then every --dart-define. named reports whether the
// arguments use either option at all.
func passthroughDartDefines(projectDir string, passthrough []string) (defines []string, named bool, err error) {
	defines = []string{}
	files := multiOptionValues(passthrough, "dart-define-from-file")
	var order []string
	fromFile := map[string]string{}
	for _, f := range files {
		p := f
		if !filepath.IsAbs(p) {
			p = filepath.Join(projectDir, p)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, true, fmt.Errorf("--dart-define-from-file=%s: %w", f, err)
		}
		entries, err := parseDartDefineFile(raw)
		if err != nil {
			return nil, true, fmt.Errorf("--dart-define-from-file=%s: %w", f, err)
		}
		for _, e := range entries {
			if _, seen := fromFile[e[0]]; !seen {
				order = append(order, e[0])
			}
			fromFile[e[0]] = e[1]
		}
	}
	for _, k := range order {
		defines = append(defines, k+"="+fromFile[k])
	}
	flags := multiOptionValues(passthrough, "dart-define", "dart-defines", "DartDefines", "D")
	for _, d := range flags {
		if d != "" {
			defines = append(defines, d)
		}
	}
	return defines, len(files)+len(flags) > 0, nil
}

// parseDartDefineFile reads a --dart-define-from-file file as Flutter does: a JSON object, or `.env` lines.
func parseDartDefineFile(raw []byte) ([][2]string, error) {
	text := decodeDartDefineText(raw)
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		return parseDartDefineJSON(text)
	}
	var out [][2]string
	for _, line := range regexp.MustCompile(`\r\n|\r|\n`).Split(text, -1) {
		if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if envMultiLineRe.MatchString(line) {
			return nil, errors.New("multi-line values are not supported")
		}
		m := envKeyValueRe.FindStringSubmatch(line)
		if m == nil {
			return nil, errors.New("a line is not KEY=value")
		}
		v := m[2]
		for _, re := range envValueRes {
			if q := re.FindStringSubmatch(v); q != nil {
				v = q[1]
				break
			}
		}
		out = append(out, [2]string{m[1], v})
	}
	return out, nil
}

// The patterns of flutter_tools' DotEnvRegex.
var (
	envMultiLineRe = regexp.MustCompile(`^\s*([a-zA-Z_]+[a-zA-Z0-9_]*)\s*=\s*"""\s*(.*)$`)
	envKeyValueRe  = regexp.MustCompile(`^\s*([a-zA-Z_]+[a-zA-Z0-9_]*)\s*=\s*(.*)?$`)
	envValueRes    = []*regexp.Regexp{
		regexp.MustCompile(`^"(.*)"\s*(#\s*.*)?$`),
		regexp.MustCompile(`^'(.*)'\s*(#\s*.*)?$`),
		regexp.MustCompile("^`(.*)`\\s*(#\\s*.*)?$"),
		regexp.MustCompile(`^([^#\n\s]*)\s*(?:\s*#\s*(.*))?$`),
	}
)

func decodeDartDefineText(raw []byte) string {
	utf16Text := func(order binary.ByteOrder) string {
		u := make([]uint16, 0, len(raw)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			u = append(u, order.Uint16(raw[i:]))
		}
		return string(utf16.Decode(u))
	}
	switch {
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}):
		return utf16Text(binary.LittleEndian)
	case bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		return utf16Text(binary.BigEndian)
	}
	return string(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))
}

func parseDartDefineJSON(text string) ([][2]string, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if _, err := dec.Token(); err != nil { // the opening brace
		return nil, err
	}
	var out [][2]string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		v, err := dartToString(dec)
		if err != nil {
			return nil, err
		}
		out = append(out, [2]string{k.(string), v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("text after the JSON object")
	}
	return out, nil
}

// dartToString reads one JSON value and writes it as Dart's toString() of the decoded value does (Flutter
// interpolates it into the define).
func dartToString(dec *json.Decoder) (string, error) {
	t, err := dec.Token()
	if err != nil {
		return "", err
	}
	switch v := t.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(v), nil
	case string:
		return v, nil
	case json.Number:
		return dartNumber(v.String())
	case json.Delim:
		var parts []string
		for dec.More() {
			key := ""
			if v == '{' {
				k, err := dec.Token()
				if err != nil {
					return "", err
				}
				key = k.(string) + ": "
			}
			s, err := dartToString(dec)
			if err != nil {
				return "", err
			}
			parts = append(parts, key+s)
		}
		if _, err := dec.Token(); err != nil {
			return "", err
		}
		if v == '{' {
			return "{" + strings.Join(parts, ", ") + "}", nil
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	}
	return "", fmt.Errorf("unexpected JSON token %v", t)
}

func dartNumber(s string) (string, error) {
	if !strings.ContainsAny(s, ".eE") {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return strconv.FormatInt(i, 10), nil
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", err
	}
	if a := max(f, -f); a != 0 && (a >= 1e21 || a < 1e-6) {
		m, e, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
		return m + "e" + e[:1] + strings.TrimLeft(e[1:], "0"), nil
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(out, ".") {
		out += ".0"
	}
	return out, nil
}

// flutterBuiltDartDefines are the defines `flutter build ios` compiled this project with. ok is false when it has not
// run since then. (Every run writes flutter_export_environment.sh; Generated.xcconfig, only when it changes.)
func flutterBuiltDartDefines(projectDir string, since time.Time) (defines []string, ok bool, err error) {
	path := filepath.Join(projectDir, "ios", "Flutter", "Generated.xcconfig")
	st, err := os.Stat(filepath.Join(projectDir, "ios", "Flutter", "flutter_export_environment.sh"))
	if err != nil || st.ModTime().Before(since.Add(-2*time.Second)) || !fileExists(path) { // (exFAT keeps even seconds)
		return nil, false, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	defines = []string{}
	for _, line := range strings.Split(string(raw), "\n") {
		v, found := strings.CutPrefix(strings.TrimSpace(line), "DART_DEFINES=")
		if !found || v == "" {
			continue
		}
		for _, e := range strings.Split(v, ",") {
			d, err := base64.StdEncoding.DecodeString(e)
			if err != nil {
				return nil, false, fmt.Errorf("%s: DART_DEFINES is not what flutter writes: %w", path, err)
			}
			defines = append(defines, string(d))
		}
	}
	return defines, true, nil
}

// freehandBuiltApp describes the release build that just ran: its defines are what Flutter recorded for it, else what
// the arguments say.
func freehandBuiltApp(projectDir, toolchain string, passthrough []string, buildStart time.Time) (freehandAppBuild, error) {
	app := freehandAppBuild{flavor: freehandBuildFlavor(passthrough)}
	var err error
	if app.dartMode, err = iosToolchainDartMode(toolchain); err != nil {
		return app, err
	}
	defines, ok, err := flutterBuiltDartDefines(projectDir, buildStart)
	if err != nil {
		return app, err
	}
	if !ok {
		if defines, _, err = passthroughDartDefines(projectDir, passthrough); err != nil {
			return app, err
		}
	}
	app.dartDefines = withFlavorDefine(defines, app.flavor)
	return app, nil
}

func withFlavorDefine(defines []string, flavor string) []string {
	for _, d := range defines {
		if dartDefineKey(d) == "FLUTTER_APP_FLAVOR" {
			return defines
		}
	}
	return append(defines, flavorDartDefines(flavor)...)
}

// patchDartDefines decides the defines a patch is compiled with. It returns them with the Flutter arguments for the
// candidate build (which must be given the same) and a line for the developer when that is worth one. Values are
// never printed: they are often keys.
func patchDartDefines(projectDir string, base FreehandSourceKernelRecipe, passthrough []string) (defines, args []string, note string, err error) {
	baseOwn, flutter := splitDartDefines(base.DartDefines)
	own, named, err := passthroughDartDefines(projectDir, passthrough)
	if err != nil {
		return nil, nil, "", err
	}
	args = passthrough
	if !named {
		own = baseOwn
		for _, d := range baseOwn {
			args = append(args[:len(args):len(args)], "--dart-define="+d)
		}
		if len(baseOwn) > 0 {
			note = fmt.Sprintf("using the release's --dart-define values: %s", strings.Join(dartDefineNames(baseOwn), ", "))
		}
	} else if base.BuildMode == freehandRecipeReleaseMode {
		if diff := changedDartDefines(baseOwn, own); len(diff) > 0 {
			note = fmt.Sprintf("--dart-define values that differ from the release's (the patch delivers the new ones): %s", strings.Join(diff, ", "))
		}
	}
	return append(append([]string{}, own...), flutter...), args, note, nil
}

func dartDefineNames(defines []string) []string {
	return changedDartDefines(nil, defines)
}

// changedDartDefines names the defines whose value differs between two lists (the last of a name counts).
func changedDartDefines(a, b []string) []string {
	values := func(l []string) map[string]string {
		m := map[string]string{}
		for _, d := range l {
			m[dartDefineKey(d)] = d
		}
		return m
	}
	va, vb := values(a), values(b)
	var out []string
	for k, d := range vb {
		if va[k] != d {
			out = append(out, k)
		}
	}
	for k := range va {
		if _, ok := vb[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// assertBuiltWithDartDefines compares what the candidate build compiled with to what the patch's kernel did: two
// readings of one command line, which must agree on every define of the developer's.
func assertBuiltWithDartDefines(projectDir string, since time.Time, want []string) error {
	built, ok, err := flutterBuiltDartDefines(projectDir, since)
	if err != nil || !ok {
		return err
	}
	b, _ := splitDartDefines(built)
	w, _ := splitDartDefines(want)
	if diff := changedDartDefines(b, w); len(diff) > 0 {
		return fmt.Errorf("the app was built with other --dart-define values than the patch was compiled with: %s", strings.Join(diff, ", "))
	}
	return nil
}

// androidDartDefinesFile keeps the developer's defines of an Android release beside its other records.
const (
	androidDartDefinesFile   = "android_dart_defines.json"
	androidDartDefinesSchema = "soroq.android.dart_defines.v1"
)

type androidDartDefinesRecord struct {
	Schema      string   `json:"schema"`
	DartDefines []string `json:"dart_defines"`
}

func recordAndroidReleaseDartDefines(projectDir, releaseID string, flutterArgs []string) error {
	defines, _, err := passthroughDartDefines(projectDir, flutterArgs)
	if err != nil {
		// Flutter just built with them, so they are well-formed: only the record is lost.
		fmt.Fprintf(os.Stderr, "warning: the release's --dart-define values were not recorded (%v): give them again to every `soroq patch android`\n", err)
		return nil
	}
	dir, err := androidReleaseObfuscationDir(projectDir, releaseID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(androidDartDefinesRecord{Schema: androidDartDefinesSchema, DartDefines: defines}, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(filepath.Join(dir, androidDartDefinesFile), append(raw, '\n'))
}

// withAndroidReleaseDartDefines are the Flutter arguments an Android patch is built with: [args], with the release's
// defines when they name none. A release without the record (an older CLI's, or one made elsewhere) changes nothing.
func withAndroidReleaseDartDefines(projectDir, releaseID string, args []string) ([]string, error) {
	dir, err := androidReleaseObfuscationDir(projectDir, releaseID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, androidDartDefinesFile))
	if errors.Is(err, os.ErrNotExist) {
		return args, nil
	}
	if err != nil {
		return nil, err
	}
	var rec androidDartDefinesRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Schema != androidDartDefinesSchema {
		return nil, fmt.Errorf("release %s: unreadable %s", releaseID, androidDartDefinesFile)
	}
	_, args, note, err := patchDartDefines(projectDir, FreehandSourceKernelRecipe{BuildMode: freehandRecipeReleaseMode, DartDefines: rec.DartDefines}, args)
	if err != nil {
		return nil, err
	}
	if note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	return args, nil
}
