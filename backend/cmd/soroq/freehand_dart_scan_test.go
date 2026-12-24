package main

import (
	"sort"
	"strings"
	"testing"
)

const scanFixture = `// a comment with 'quotes' and { braces
/* block /* nested */ comment } */
@pragma('vm:entry-point')
class Widgets extends Base with Mixin implements Iface {
  static const String kTitle = 'Title';
  final String a = 'A', b = "B";
  @override
  @Deprecated('use other')
  Widget build(BuildContext context) {
    return Text('Hello ${name ?? 'anon'} and $other', key: Key(r'raw\n'));
  }
  String get label => 'L' 'abel';
  set label(String v) { _x = v; }
  Widgets.named(this.a) : super('named-super');
  Widgets();
  factory Widgets.make() => Widgets.named('made');
  bool operator ==(Object other) => other is Widgets && 'eq' == 'eq';
  void operator []=(int i, String v) { _m['k'] = v; }
  String multi() => '''
first line\t'tab'
''';
  String esc() => 'it\'s \u{1F600} \x41';
}

enum Kind { one, two; String describe() => 'kind'; }

extension ResponsiveExtensions on BuildContext {
  double responsiveSize(double v) => v * 1.0;
}

String topLevel() => "top";
final String topField = 'tf';
`

func declKeys(f *dartFile, scope string) []string {
	var out []string
	for _, d := range f.decls {
		if d.scope == scope {
			out = append(out, strings.Join(d.keys, "|"))
		}
	}
	return out
}

func litsOf(t *testing.T, f *dartFile, scope, key string) []string {
	t.Helper()
	ds := f.find(scope, key)
	if len(ds) == 0 {
		t.Fatalf("%s::%s not found; scope has %v", scope, key, declKeys(f, scope))
	}
	set := map[string]bool{}
	for _, d := range ds {
		for l := range f.literals(d.start, d.end) {
			set[l] = true
		}
	}
	var out []string
	for l := range set {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

func TestDartScanFindsDeclarationsAndLiterals(t *testing.T) {
	f := indexDartFile(scanFixture)
	cases := []struct {
		scope, key string
		want       []string
	}{
		{"Widgets", "build", []string{"Hello ", " and ", "", "anon", "raw\\n", "use other"}},
		{"Widgets", "get:label", []string{"L", "abel", "Label"}},
		{"Widgets", "set:label", nil},
		{"Widgets", "new Widgets.named", []string{"named-super"}},
		{"Widgets", "new Widgets.", nil},
		{"Widgets", "new Widgets.make", []string{"made"}},
		{"Widgets", "==", []string{"eq"}},
		{"Widgets", "[]=", []string{"k"}},
		{"Widgets", "multi", []string{"first line\t'tab'\n"}},
		{"Widgets", "esc", []string{"it's \U0001F600 A"}},
		{"Widgets", "init:b", []string{"A", "B"}},
		{"Widgets", "get:kTitle", []string{"Title"}},
		{"Kind", "describe", []string{"kind"}},
		{"ResponsiveExtensions", "responsiveSize", nil},
		{"", "topLevel", []string{"top"}},
		{"", "init:topField", []string{"tf"}},
	}
	for _, c := range cases {
		got := litsOf(t, f, c.scope, c.key)
		want := append([]string(nil), c.want...)
		sort.Strings(want)
		for _, w := range want {
			found := false
			for _, g := range got {
				if g == w {
					found = true
				}
			}
			if !found {
				t.Errorf("%s::%s: literal %q missing from %q", c.scope, c.key, w, got)
			}
		}
	}
	// An interpolated identifier is never read as a declaration.
	if len(f.find("Widgets", "other")) != 0 || len(f.find("Widgets", "name")) != 0 {
		t.Fatal("identifiers inside a string interpolation were indexed as declarations")
	}
	// Annotations before a class do not hide it.
	if len(declKeys(f, "Widgets")) == 0 {
		t.Fatal("an annotated class was not recognised")
	}
	consts := f.constLiterals()
	if !consts["kTitle"]["Title"] {
		t.Fatalf("const initializer not indexed: %v", consts)
	}
}

func TestDartDeclTargetNames(t *testing.T) {
	cases := []struct{ owner, fn, scope, key string }{
		{"_PredictAttendanceSheetState@1420201418", "_buildActions@1420201418", "_PredictAttendanceSheetState", "_buildActions"},
		{"::", "otaValue", "", "otaValue"},
		{"::", "ResponsiveExtensions|responsiveSize", "ResponsiveExtensions", "responsiveSize"},
		{"::", "ResponsiveExtensions|get#responsiveSize", "ResponsiveExtensions", "responsiveSize"},
		{"EagerProviderProbe", "new EagerProviderProbe.", "EagerProviderProbe", "new EagerProviderProbe."},
		{"_Foo@12", "new _Foo@12.named", "_Foo", "new _Foo.named"},
		{"Widgets", "dyn:get:label", "Widgets", "get:label"},
	}
	for _, c := range cases {
		scope, key, ok := dartDeclTarget(c.owner, c.fn)
		if !ok || scope != c.scope || key != c.key {
			t.Errorf("%s / %s -> (%q, %q, %v), want (%q, %q)", c.owner, c.fn, scope, key, ok, c.scope, c.key)
		}
	}
	for _, generated := range []string{"<anonymous closure>", "[tear-off] build"} {
		if _, _, ok := dartDeclTarget("C", generated); ok {
			t.Errorf("%q has no source declaration but was mapped to one", generated)
		}
	}
}

func TestUTF16Offset(t *testing.T) {
	src := []byte("aé\U0001F600b")
	if got := utf16Offset(src, len(src)); got != 5 { // a, é, surrogate pair, b
		t.Fatalf("utf16 length %d, want 5", got)
	}
	if got := utf16Offset(src, 1); got != 1 {
		t.Fatalf("utf16 offset %d, want 1", got)
	}
}

// Every type a declaration may start with, and initializers that go on after a closing brace. A declaration the scanner
// does not find makes the value check refuse a patch whose constants it cannot attribute (package:timeago's
// `Map<String, LookupMessages> _lookupMessagesMap`, whose "en" an app's own strings share).
func TestDartScanFindsDeclarationsWhateverTheirType(t *testing.T) {
	f := indexDartFile(`
Map<String, LookupMessages> _map = {'en': EnMessages(), 'es': EsMessages()};
Map<String, List<int?>>? _nested = <String, List<int?>>{'n': [1]}, _second = {'s': []};
(int, String) pair = (1, 'p');
final (int, {String name}) named = (2, name: 'nm');
void Function(int, String)? callback;
final Map<String, void Function(int)> table = {'t': (i) {}};
var chained = {'a'}.union({'b'}).toList();
final picked = flag ? {'c': 1} : {'d': 2};
final made = () { return 'e'; }();
T generic<T extends Comparable<T>>(T x, {Map<String, int> m = const {}}) { return use('g', x); }
(int, String) record() { return (1, 'r'); }
Future<(int, String)> later() async { return (1, 'l'); }
int less(int a, int b) => a < b ? 1 : 2;
String after() => 'z';
class Box<K, V> extends Base<K> {
  static final Map<K, V> cache = {}, spare = {'q': 1};
  final a, b;
  Box(this.v) : a = {'x': 1}, b = <int>{2} { print('body'); }
  Box.other() : a = {}, b = const {'y'};
  Box.sure(this.v) : a = find('su')! { print('re'); }
  Box.typed(this.v) : a = <int, List<String?>>{1: ['ty']}, b = const <int>{} { print('pe'); }
  Box.torn(this.v) : a = make<int> { print('to'); }
  Map<K, V> get all => {...cache, 'k': 1};
  Iterable<K> get lazy sync* { yield* from('lz'); }
  Future<K> get soon async => at('so');
  bool operator <(Box<K, V> o) => name('lt');
  Map<String, int> operator [](Map<String, int> i) { return at('ix'); }
  R fold<R>(R Function(K, V) f) { return f('fo'); }
}
String last() => 'end';
`)
	for _, c := range []struct{ scope, key, lits string }{
		{"", "init:_map", "en es"},
		{"", "init:_nested", "n s"},
		{"", "init:_second", "n s"},
		{"", "init:pair", "p"},
		{"", "init:named", "nm"},
		{"", "get:callback", ""},
		{"", "init:table", "t"},
		{"", "init:chained", "a b"},
		{"", "init:picked", "c d"},
		{"", "init:made", "e"},
		{"", "generic", "g"},
		{"", "record", "r"},
		{"", "later", "l"},
		{"", "less", ""},
		{"", "after", "z"},
		{"Box", "init:cache", "q"},
		{"Box", "init:spare", "q"},
		{"Box", "new Box.", "body x"},
		{"Box", "new Box.other", "y"},
		{"Box", "new Box.sure", "re su"},
		{"Box", "new Box.typed", "pe ty"},
		{"Box", "new Box.torn", "to"},
		{"Box", "get:lazy", "lz"},
		{"Box", "get:soon", "so"},
		{"Box", "get:all", "k"},
		{"Box", "<", "lt"},
		{"Box", "[]", "ix"},
		{"Box", "fold", "fo"},
		{"", "last", "end"},
	} {
		d := f.find(c.scope, c.key)
		if len(d) != 1 {
			t.Errorf("%s.%s: %d declarations, want 1", c.scope, c.key, len(d))
			continue
		}
		var got []string
		for l := range f.literals(d[0].start, d[0].end) {
			got = append(got, l)
		}
		sort.Strings(got)
		if g := strings.Join(got, " "); g != c.lits {
			t.Errorf("%s.%s holds %q, want %q", c.scope, c.key, g, c.lits)
		}
	}
	for _, wrong := range []string{"String", "int", "LookupMessages", "Function", "union", "V"} {
		if d := f.find("", wrong); len(d) != 0 {
			t.Errorf("a type or call was taken for a declaration: %s", wrong)
		}
	}
}

// Classes whose members are written elsewhere: a class alias, a typedef, a class without a constructor, an extension
// without a name.
func TestDartScanFollowsAliases(t *testing.T) {
	f := indexDartFile(`
abstract class Fixed<E> = ListBase<E> with FixedMixin<E>, p.Other<Map<E, int>> implements I<E>;
typedef ListMixin<E> = ListBase<E>;
typedef Callback = void Function(int);
class Style { final name = 'posix'; int f() => 1; }
class Made { Made._(); }
extension on Frame { int get length => use('len'); }
`)
	for name, want := range map[string]string{"Fixed": "Other FixedMixin", "ListMixin": "ListBase", "Callback": ""} {
		if got := strings.Join(f.aliases[name], " "); got != want {
			t.Errorf("alias %s names %q, want %q", name, got, want)
		}
	}
	if !f.implicitConstructor("Style") || f.implicitConstructor("Made") || f.implicitConstructor("Nowhere") {
		t.Error("implicit constructors are told apart wrongly")
	}
	scope, key, ok := dartDeclTarget("::", "_extension#0|get#length@123")
	if !ok || len(f.find(scope, "get:"+key)) != 1 {
		t.Errorf("an unnamed extension's getter was not found (%q %q)", scope, key)
	}
	x := &pathASourceIndex{files: map[string]*dartFile{"a.dart": f}, kernel: &freehandKernel{}}
	if got := strings.Join(x.memberScopes(pathAOwner{script: "a.dart"}, "_X&Object&Fixed&ListMixin"), " "); got != "ListMixin ListBase Fixed Other FixedMixin Object" {
		t.Errorf("a mixin application is looked up in %q", got)
	}
}

// Constructors in the short syntax, primary constructors and extension types.
func TestDartScanFindsShortConstructors(t *testing.T) {
	f := indexDartFile(`
class Name {
  final String v;
  new _(this.v) { print('un'); }
  const new() : v = 'em';
  factory of(String s) => Name._(s + 'of');
  factory() => Name._('fa');
  Object factory(int x) => 'method';
}
class Point<T>(final int x, [final String s = 'df']) extends Base('su') {
  final f = 'fi';
  this : assert(x > 0) { print('th'); }
}
class Pair.of(final int a) { int get b => a; }
extension type Id(int v) { Id.next(int o) : v = use('id'); }
class Plain extends Base<(int, String)> { final z = 'z'; }
`)
	lits := func(scope, key string) string {
		var got []string
		for _, d := range f.find(scope, key) {
			for l := range f.literals(d.start, d.end) {
				got = append(got, l)
			}
		}
		sort.Strings(got)
		return strings.Join(got, " ")
	}
	for _, c := range [][3]string{
		{"Name", "new Name._", "un"},
		{"Name", "new Name.of", "of"},
		{"Name", "new Name.", "em fa"},
		{"Name", "factory", "method"},
		{"Point", "new Point.", "df su th"},
		{"Id", "new Id.next", "id"},
	} {
		if got := lits(c[0], c[1]); got != c[2] {
			t.Errorf("%s holds %q, want %q", c[1], got, c[2])
		}
	}
	if len(f.find("Pair", "new Pair.of")) != 1 {
		t.Error("a named primary constructor was not found")
	}
	if !f.implicitConstructor("Plain") || f.implicitConstructor("Point") || f.implicitConstructor("Name") {
		t.Error("implicit constructors are told apart wrongly")
	}
	if scope, key, ok := dartDeclTarget("::", "Id|constructor#next"); !ok || scope != "Id" || key != "new Id.next" {
		t.Errorf("extension type constructor: %q %q", scope, key)
	}
}
