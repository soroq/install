package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Regression tests on REAL kernel binaries, one per format the reader decodes.
//
// testdata/kernel_130.dill and testdata/kernel_141.dill hold the same small program (its text is the
// fixture's own source table entry, package:kreader/main.dart), compiled for AOT with type-flow
// analysis by the Dart 3.12.2 SDK (d684a576, Flutter 3.44.9: format 130) and by the Dart 3.14.3 SDK
// (Flutter 3.50.3: format 141), each with its own gen_kernel:
//
//	dartaotruntime bin/snapshots/gen_kernel_aot.dart.snapshot \
//	  --platform lib/_internal/vm_platform_strong.dill --aot --tfa \
//	  --packages org-dartlang-kreader:///.dart_tool/package_config.json \
//	  --filesystem-scheme org-dartlang-kreader --filesystem-root <dir> \
//	  -o full.dill org-dartlang-kreader:///lib/main.dart
//
// (package_config maps package:kreader to org-dartlang-kreader:///lib/, so no machine path is
// embedded). The ~5 MB result, which carries the whole platform, was then cut down to the
// package:kreader library -- its source and the three vm.inferred-*-type metadata repositories -- by
// loading it with that SDK revision's own package:kernel (BinaryBuilderWithMetadata, with
// pkg/vm/lib/metadata/inferred_type.dart registered) and writing it back with the same revision's
// BinaryPrinter(libraryFilter: package:kreader), so every byte is in that SDK's format.
//
// For both the full and the reduced file of each format, everything this reader extracts (string
// table, source table, procedure / class / library ranges, TFA strings, their spans and their sinks)
// was compared field by field against a dump of the same file made with that package:kernel, and
// matched exactly. The assertions below pin that verified result.

// realFixtureURI is the import URI of the program both fixtures were compiled from.
const realFixtureURI = "package:kreader/main.dart"

func readRealFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// realFixtureRanges re-derives the member ranges of a single-component fixture, the way
// parseFreehandKernel does before it hands them to collectTFAStrings.
func realFixtureRanges(t *testing.T, raw []byte) *kernelRanges {
	t.Helper()
	u32 := func(o int) int { return int(binary.BigEndian.Uint32(raw[o : o+4])) }
	end := len(raw)
	if u32(end-4) != len(raw) {
		t.Fatal("fixture is expected to hold exactly one component")
	}
	libCount := u32(end - 8)
	idx := end - (libCount+12)*4
	srcOff, strOff, idxStart := u32(idx), u32(idx+24), u32(idx+28)
	r := &kernelReader{b: raw[:strOff], off: srcOff + 4}
	var imports []string
	for i, n := 0, u32(srcOff); i < n; i++ {
		r.bytes()
		r.bytes()
		for j, lines := 0, r.uint(); j < lines; j++ {
			r.uint()
		}
		imports = append(imports, string(r.bytes()))
		for j, ctors := 0, r.uint(); j < ctors; j++ {
			r.uint()
		}
	}
	sr := &kernelReader{b: raw[:idxStart], off: strOff}
	var ends []int
	for i, n := 0, sr.uint(); i < n; i++ {
		ends = append(ends, sr.uint())
	}
	if r.err != nil || sr.err != nil {
		t.Fatal(r.err, sr.err)
	}
	var strs []string
	prev := 0
	for _, e := range ends {
		strs = append(strs, string(raw[sr.off+prev:sr.off+e]))
		prev = e
	}
	ranges, err := kernelMemberRanges(raw, 0, idx, libCount, imports, strs)
	if err != nil {
		t.Fatal(err)
	}
	return ranges
}

// spanText is the source text a span covers. The fixture source is ASCII, so its UTF-16 kernel
// offsets are byte offsets.
func spanText(t *testing.T, src []byte, sp kernelSpan) string {
	t.Helper()
	for _, c := range src {
		if c >= 0x80 {
			t.Fatal("fixture source is expected to be ASCII")
		}
	}
	if sp.whole {
		return "<whole " + sp.uri + ">"
	}
	if sp.uri != realFixtureURI || sp.start < 0 || sp.end > len(src) || sp.start > sp.end {
		t.Fatalf("span %+v is not inside %s", sp, realFixtureURI)
	}
	return string(src[sp.start:sp.end])
}

// wantRealFixture is what the reader must extract from either fixture. Span texts are prefixes of the
// covered source (kernel's fileEndOffset is the offset of a member's last token, so a span stops just
// before its closing '}' or ';').
var wantRealFixture = struct {
	procs   map[string]string // procedure name -> span text prefix
	classes map[string]string
	tfa     []string
	// sinks: string -> "kind name span-prefix" entries
	sinks map[string][]string
	// spans: string -> span-prefix entries, one per annotation that infers it
	spans map[string][]string
}{
	procs: map[string]string{
		"greet": "@pragma('vm:never-inline')\nString greet() => 'kreader-return'",
		"echo":  "@pragma('vm:never-inline')\nString echo(String s) {",
		"names": "@pragma('vm:never-inline')\nList<String> names() => const ['kreader-list-a', 'kreader-list-b']",
		"show":  "@pragma('vm:never-inline')\n  String show() => '<' + label + tag + '>'",
		"main":  "void main() {\n  print(greet());",
	},
	classes: map[string]string{"Holder": "class Holder {\n  final String label;"},
	tfa: []string{"kreader-arg", "kreader-ctor", "kreader-field", "kreader-list-a", "kreader-list-b",
		"kreader-return", "kreader-top"},
	sinks: map[string][]string{
		"kreader-return": {"return greet @pragma('vm:never-inline')\nString greet()"},
		"kreader-list-a": {"return names @pragma('vm:never-inline')\nList<String> names()"},
		"kreader-list-b": {"return names @pragma('vm:never-inline')\nList<String> names()"},
		"kreader-arg":    {"param echo @pragma('vm:never-inline')\nString echo(String s)"},
		"kreader-ctor":   {"ctorparam Holder class Holder {"},
		"kreader-field":  {"field label class Holder {"},
		"kreader-top":    {"field topLevel <whole package:kreader/main.dart>"},
	},
	spans: map[string][]string{
		"kreader-return": {"@pragma('vm:never-inline')\nString greet()", "void main() {"},
		"kreader-list-a": {"@pragma('vm:never-inline')\nList<String> names()", "void main() {"},
		"kreader-list-b": {"@pragma('vm:never-inline')\nList<String> names()", "void main() {"},
		"kreader-arg":    {"@pragma('vm:never-inline')\nString echo(String s)"},
		"kreader-ctor":   {"class Holder {"},
		"kreader-field":  {"class Holder {", "@pragma('vm:never-inline')\n  String show()"},
		"kreader-top":    {"<whole package:kreader/main.dart>", "void main() {"},
	},
}

var sinkKindNames = map[tfaSinkKind]string{sinkConsumer: "consumer", sinkReturn: "return", sinkParam: "param",
	sinkCtorParam: "ctorparam", sinkField: "field", sinkUnknown: "unknown"}

// matchPrefixes pairs every got text with a distinct want prefix.
func matchPrefixes(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	used := make([]bool, len(g))
	for _, p := range w {
		found := false
		for i, s := range g {
			if !used[i] && strings.HasPrefix(s, p) {
				used[i], found = true, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestKernelRealFixtures(t *testing.T) {
	for _, tc := range []struct {
		file    string
		version int
	}{{"kernel_130.dill", kernelFormatVersion}, {"kernel_141.dill", kernelFormatVersion141}} {
		t.Run(tc.file, func(t *testing.T) {
			raw := readRealFixture(t, tc.file)
			if v := int(binary.BigEndian.Uint32(raw[4:8])); v != tc.version {
				t.Fatalf("fixture is format %d, want %d", v, tc.version)
			}
			k, err := parseFreehandKernel(raw)
			if err != nil {
				t.Fatal(err)
			}
			if k.tfaErr != nil {
				t.Fatalf("inferred-type metadata not decoded: %v", k.tfaErr)
			}

			// Source table.
			if len(k.sources) != 1 {
				t.Fatalf("sources: %d entries, want only %s", len(k.sources), realFixtureURI)
			}
			src := k.sources[realFixtureURI]
			if !bytes.Contains(src, []byte("String greet() => 'kreader-return';")) {
				t.Fatalf("source of %s not decoded: %q", realFixtureURI, src)
			}

			// String table.
			for _, s := range []string{"greet", "echo", "names", "show", "main", "Holder", "label", "tag",
				"topLevel", realFixtureURI, "vm.inferred-type.metadata", "vm.inferred-arg-type.metadata",
				"vm.inferred-return-type.metadata", "kreader-arg", "!", "<"} {
				if !k.hasString(s) {
					t.Errorf("string table lacks %q", s)
				}
			}
			if k.hasString("kreader-absent") {
				t.Error("string table invented a string")
			}

			// Member ranges.
			ranges := realFixtureRanges(t, raw)
			gotProcs := map[string]string{}
			for _, r := range ranges.procs {
				gotProcs[r.name] = spanText(t, src, r.span)
			}
			if len(gotProcs) != len(wantRealFixture.procs) {
				t.Errorf("procedures %v, want %d", gotProcs, len(wantRealFixture.procs))
			}
			for name, prefix := range wantRealFixture.procs {
				if !strings.HasPrefix(gotProcs[name], prefix) {
					t.Errorf("procedure %s covers %q, want it to start with %q", name, gotProcs[name], prefix)
				}
			}
			if !strings.Contains(gotProcs["main"], "print(Holder('kreader-field', 'kreader-ctor').show());") {
				t.Errorf("main does not cover its body: %q", gotProcs["main"])
			}
			if len(ranges.classes) != 1 || ranges.classes[0].name != "Holder" ||
				!strings.HasPrefix(spanText(t, src, ranges.classes[0].span), wantRealFixture.classes["Holder"]) ||
				!strings.Contains(spanText(t, src, ranges.classes[0].span), "String show() =>") {
				t.Errorf("classes %+v", ranges.classes)
			}
			if len(ranges.libs) != 1 || !ranges.libs[0].span.whole || ranges.libs[0].span.uri != realFixtureURI {
				t.Errorf("libraries %+v", ranges.libs)
			}

			// TFA-inferred strings, their sinks and spans.
			var tfa []string
			for s := range k.tfaStrings {
				tfa = append(tfa, s)
			}
			sort.Strings(tfa)
			if !reflect.DeepEqual(tfa, wantRealFixture.tfa) {
				t.Errorf("TFA strings %q, want %q", tfa, wantRealFixture.tfa)
			}
			for _, s := range []string{"!", "?", "<", ">", "greet", "label"} {
				if k.tfaInferred(s) {
					t.Errorf("%q is in the string table but no annotation infers it", s)
				}
			}
			if len(k.tfaSinks) != len(wantRealFixture.sinks) || len(k.tfaSpans) != len(wantRealFixture.spans) {
				t.Errorf("sinks %d / spans %d strings, want %d / %d", len(k.tfaSinks), len(k.tfaSpans),
					len(wantRealFixture.sinks), len(wantRealFixture.spans))
			}
			for s, want := range wantRealFixture.sinks {
				var got []string
				for _, sk := range k.tfaSinks[s] {
					got = append(got, sinkKindNames[sk.kind]+" "+sk.name+" "+spanText(t, src, sk.span))
				}
				if !matchPrefixes(got, want) {
					t.Errorf("sinks of %q:\n got %q\nwant %q", s, got, want)
				}
			}
			for s, want := range wantRealFixture.spans {
				var got []string
				for _, sp := range k.tfaSpans[s] {
					got = append(got, spanText(t, src, sp))
				}
				if !matchPrefixes(got, want) {
					t.Errorf("spans of %q:\n got %q\nwant %q", s, got, want)
				}
			}
		})
	}
}

// The two fixtures are one program in two formats: everything extracted must agree. The only
// difference the files themselves carry is that format-141 TFA also records inexact inferred types,
// which puts their class names (here _StringBase) into the string table.
func TestKernelRealFixturesAgreeAcrossFormats(t *testing.T) {
	raw130, raw141 := readRealFixture(t, "kernel_130.dill"), readRealFixture(t, "kernel_141.dill")
	k130, err := parseFreehandKernel(raw130)
	if err != nil {
		t.Fatal(err)
	}
	k141, err := parseFreehandKernel(raw141)
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]any{
		"sources":    {k130.sources, k141.sources},
		"tfaStrings": {k130.tfaStrings, k141.tfaStrings},
		"tfaSpans":   {sortedSpans(k130.tfaSpans), sortedSpans(k141.tfaSpans)},
		"tfaSinks":   {sortedSinks(k130.tfaSinks), sortedSinks(k141.tfaSinks)},
		"ranges":     {rangeSpans(realFixtureRanges(t, raw130)), rangeSpans(realFixtureRanges(t, raw141))},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) {
			t.Errorf("%s differ between formats 130 and 141:\n130 %+v\n141 %+v", name, pair[0], pair[1])
		}
	}
	var only130, only141 []string
	for s := range k130.strings {
		if !k141.hasString(s) {
			only130 = append(only130, s)
		}
	}
	for s := range k141.strings {
		if !k130.hasString(s) {
			only141 = append(only141, s)
		}
	}
	if len(only130) != 0 || !reflect.DeepEqual(only141, []string{"_StringBase"}) {
		t.Errorf("string tables: only in 130 %q, only in 141 %q", only130, only141)
	}
}

// rangeSpans drops the binary offsets (which differ between encodings) and keeps what each range
// says about the source: level, member name and span.
func rangeSpans(r *kernelRanges) map[string][]string {
	out := map[string][]string{}
	for level, rs := range map[string][]kernelRange{"procedure": r.procs, "class": r.classes, "library": r.libs} {
		for _, x := range rs {
			out[level] = append(out[level], fmt.Sprintf("%s %+v", x.name, x.span))
		}
		sort.Strings(out[level])
	}
	return out
}

func sortedSpans(m map[string][]kernelSpan) map[string][]kernelSpan {
	out := map[string][]kernelSpan{}
	for s, v := range m {
		c := append([]kernelSpan(nil), v...)
		sort.Slice(c, func(i, j int) bool {
			if c[i].start != c[j].start {
				return c[i].start < c[j].start
			}
			return c[i].end < c[j].end
		})
		out[s] = c
	}
	return out
}

func sortedSinks(m map[string][]tfaSink) map[string][]tfaSink {
	out := map[string][]tfaSink{}
	for s, v := range m {
		c := append([]tfaSink(nil), v...)
		sort.Slice(c, func(i, j int) bool {
			if c[i].kind != c[j].kind {
				return c[i].kind < c[j].kind
			}
			return c[i].name < c[j].name
		})
		out[s] = c
	}
	return out
}

// Every version other than 130 and 141 is refused, as before 141 was added.
func TestKernelReaderRefusesOtherFormatVersions(t *testing.T) {
	for _, file := range []string{"kernel_130.dill", "kernel_141.dill"} {
		for _, v := range []uint32{0, 1, 129, 131, 140, 142, 255, 1 << 16} {
			raw := readRealFixture(t, file)
			binary.BigEndian.PutUint32(raw[4:8], v)
			_, err := parseFreehandKernel(raw)
			if err == nil || !strings.Contains(err.Error(), "this reader knows only 130 and 141") {
				t.Errorf("%s relabelled as format %d: err %v, want a refusal", file, v, err)
			}
		}
	}
}

// A file whose concatenated components are of different formats is refused; same-format
// concatenations still read (components are found from the end of the file).
func TestKernelReaderComponentFormatsMustAgree(t *testing.T) {
	raw130, raw141 := readRealFixture(t, "kernel_130.dill"), readRealFixture(t, "kernel_141.dill")
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for name, raw := range map[string][]byte{"130+141": cat(raw130, raw141), "141+130": cat(raw141, raw130)} {
		if _, err := parseFreehandKernel(raw); err == nil || !strings.Contains(err.Error(), "format versions") {
			t.Errorf("%s: err %v, want a refusal", name, err)
		}
	}
	for name, raw := range map[string][]byte{"130+130": cat(raw130, raw130), "141+141": cat(raw141, raw141)} {
		k, err := parseFreehandKernel(raw)
		if err != nil || k.tfaErr != nil || !k.tfaInferred("kreader-top") || k.tfaInferred("kreader-absent") {
			t.Errorf("%s: err %v", name, err)
			continue
		}
		if n := len(k.tfaSinks["kreader-return"]); n != 2 {
			t.Errorf("%s: %d return sinks for kreader-return, want one per component", name, n)
		}
	}
}

// The inferred-type payload is the one place the two formats differ for this reader. Bit 6 of the
// flags is followed by a DartType in both; without it, format 130 still carries a (nullable) class
// reference and format 141 carries nothing. A payload decoded with the wrong rule mis-reads the
// constant reference.
func TestInferredTypePayloadLayouts(t *testing.T) {
	const simpleInterfaceType = 96
	for _, tc := range []struct {
		name    string
		version int
		payload []byte // one payload, then the constant reference 0x2A, then a trailing marker 0x7F
		flags   int
	}{
		// 130: constant, concrete class reference 5, constant 42.
		{"130 class ref", kernelFormatVersion, []byte{0x08, 0x05, 0x2A, 0x7F}, 0x08},
		// 130: constant + exact type (SimpleInterfaceType, nullability 1, class 7), constant 42.
		{"130 exact type", kernelFormatVersion, []byte{0x48, simpleInterfaceType, 0x01, 0x07, 0x2A, 0x7F}, 0x48},
		// 141: constant | hasType | exactClass | exactType = 456 (two-byte UInt), type, constant 42.
		{"141 typed constant", kernelFormatVersion141, []byte{0x81, 0xC8, simpleInterfaceType, 0x01, 0x07, 0x2A, 0x7F}, 456},
		// 141: constant without a type (flags 8): nothing between flags and the constant.
		{"141 untyped constant", kernelFormatVersion141, []byte{0x08, 0x2A, 0x7F}, 0x08},
		// 141: inexact type, skip check (flags 68), no constant: the type is the whole payload.
		{"141 inexact type", kernelFormatVersion141, []byte{0x44, simpleInterfaceType, 0x00, 0x09, 0x7F}, 68},
		// 141: nullable + skip check (flags 5): no type, no class reference.
		{"141 no type", kernelFormatVersion141, []byte{0x05, 0x7F}, 5},
	} {
		r := &kernelReader{b: tc.payload}
		flags := inferredTypePayload(r, tc.version)
		if r.err != nil || flags != tc.flags {
			t.Errorf("%s: flags %d err %v, want %d", tc.name, flags, r.err, tc.flags)
			continue
		}
		if flags&inferredFlagConstant != 0 {
			if c := r.uint(); c != 0x2A {
				t.Errorf("%s: constant reference read as %d, want 42", tc.name, c)
			}
		}
		if r.err != nil || r.off != len(tc.payload)-1 {
			t.Errorf("%s: payload ends at %d, want %d (err %v)", tc.name, r.off, len(tc.payload)-1, r.err)
		}
	}
	r := &kernelReader{b: []byte{0x08, 0x05, 0x2A}}
	if inferredTypePayload(r, 131); r.err == nil {
		t.Error("a payload of an unknown format was decoded")
	}
}

// The format-130 fixture records its constants with a class reference (flags 8, bit 6 clear), so
// decoding it under the format-141 rule takes that class reference for the constant: the version
// switch is load-bearing, not cosmetic.
func TestKernel130FixtureNeedsTheFormat130PayloadRule(t *testing.T) {
	raw := readRealFixture(t, "kernel_130.dill")
	binary.BigEndian.PutUint32(raw[4:8], kernelFormatVersion141)
	k, err := parseFreehandKernel(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("format-130 metadata under the format-141 rule: tfaErr=%v, TFA strings %d", k.tfaErr, len(k.tfaStrings))
	if k.tfaErr == nil && reflect.DeepEqual(sortedSinks(k.tfaSinks), sortedSinks(mustParse(t, "kernel_130.dill").tfaSinks)) {
		t.Fatal("format-130 metadata decoded the same under the format-141 payload rule; the fixture no longer exercises the difference")
	}
}

func mustParse(t *testing.T, file string) *freehandKernel {
	t.Helper()
	k, err := parseFreehandKernel(readRealFixture(t, file))
	if err != nil {
		t.Fatal(err)
	}
	return k
}
