package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testSourceNames(t *testing.T) (freehandSourceNames, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "map.json")
	flat := []string{"", "", "Cart", "qa", "total", "bc", "_Row", "_d", "_Row@12", "_d@12", "named", "ef", "build", "build", "_tick", "_g", "a", "a"}
	raw, _ := json.Marshal(flat)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	names, err := loadFreehandSourceNames(p)
	if err != nil {
		t.Fatal(err)
	}
	return names, p
}

func TestSourceNamesTranslateEveryNameForm(t *testing.T) {
	names, _ := testSourceNames(t)
	for shipped, want := range map[string]string{
		"qa":                          "Cart",
		"get:bc":                      "get:total",
		"dyn:get:bc":                  "dyn:get:total",
		"qa.":                         "Cart.",
		"qa.ef":                       "Cart.named",
		"new qa.ef":                   "new Cart.named",
		"_d@12":                       "_Row@12",
		"_g@34":                       "_tick@34",
		"_g@34=":                      "_tick@34=",
		"bc@<37008>":                  "total@<37008>",
		"build":                       "build",
		"never_renamed":               "never_renamed",
		"package:app/cart.dart":       "package:app/cart.dart",
		"<anonymous closure @1234>":   "<anonymous closure @1234>",
		"_Mixin&Object&_Other@123456": "_Mixin&Object&_Other@123456",
	} {
		if got := names.name(shipped); got != want {
			t.Errorf("name(%q) = %q, want %q", shipped, got, want)
		}
	}
}

func TestSourceNamesTranslateTables(t *testing.T) {
	names, _ := testSourceNames(t)
	in := "# schema bc\n" +
		"# soroq.capability bc\n" +
		"# soroq.capability knows\tpackage:app/cart.dart|_d@12|build\tcall\tpackage:app/cart.dart|qa|get:bc\n" +
		"inline\t0\tpackage:app/cart.dart::_d@12::build\tpackage:app/cart.dart::qa::get:bc\n" +
		"direct\tpackage:app/cart.dart||bc\tdart:core|a|a\n" +
		"@const\t1\t2\tC2{8=qa::bc}\n"
	want := "# schema bc\n" +
		"# soroq.capability bc\n" +
		"# soroq.capability knows\tpackage:app/cart.dart|_Row@12|build\tcall\tpackage:app/cart.dart|Cart|get:total\n" +
		"inline\t0\tpackage:app/cart.dart::_Row@12::build\tpackage:app/cart.dart::Cart::get:total\n" +
		"direct\tpackage:app/cart.dart||total\tdart:core|a|a\n" +
		"@const\t1\t2\tC2{8=qa::bc}\n"
	if got := string(names.table([]byte(in))); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A string object spelled like a renamed class is app data and stays; the class node is translated.
func TestSourceNamesTranslateObjectGraph(t *testing.T) {
	names, mapPath := testSourceNames(t)
	graph := filepath.Join(t.TempDir(), "g.heapsnapshot")
	src := `{"snapshot":{"meta":{"node_fields":["type","name","id"],"node_types":[["Class","CanonicalString","Function"]],"edge_fields":["type"]}},` +
		`"nodes":[0,0,1,1,0,2,2,1,3],"edges":[],"strings":["qa","bc"]}`
	if err := os.WriteFile(graph, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := translateFreehandBuildRecords(mapPath, graph, "", filepath.Join(t.TempDir(), "absent.tsv")); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(graph)
	var doc struct {
		Nodes   []int    `json:"nodes"`
		Strings []string `json:"strings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	got := []string{doc.Strings[doc.Nodes[1]], doc.Strings[doc.Nodes[4]], doc.Strings[doc.Nodes[7]]}
	if strings.Join(got, ",") != "Cart,qa,total" {
		t.Fatalf("node names = %v", got)
	}
	_ = names
}

func TestSourceNamesRefuseAnAmbiguousMap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "map.json")
	if err := os.WriteFile(p, []byte(`["one","x","two","x"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadFreehandSourceNames(p); err == nil {
		t.Fatal("two source names for one shipped name must be refused")
	}
}

func TestObfuscatedReleaseNeedsACapableFrontend(t *testing.T) {
	root := t.TempDir()
	if err := requireFrontendObfuscatedManifest(root); err == nil {
		t.Fatal("a frontend without the marker must be refused")
	}
	marker := filepath.Join(root, filepath.FromSlash(frontendObfuscatedManifestMarker))
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	shipped, err := os.ReadFile("../../../tooling/frontend_obfuscated_manifest/obfuscated_manifest_v1.json")
	if err != nil {
		t.Skip("the frontend tooling is not part of this source tree")
	}
	if err := os.WriteFile(marker, shipped, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := requireFrontendObfuscatedManifest(root); err != nil {
		t.Fatal(err)
	}
}

func TestOlderObfuscatedBaseIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		base FreehandBaselineMeta
		ok   bool
	}{
		{"plain", FreehandBaselineMeta{}, true},
		{"older obfuscated", FreehandBaselineMeta{Obfuscation: &FreehandObfuscationBinding{Enabled: true}}, false},
		{"resolved", FreehandBaselineMeta{Obfuscation: &FreehandObfuscationBinding{Enabled: true}, ObfuscatedNamesResolved: true}, true},
	} {
		if err := requireObfuscatedBaseSourceNames(&c.base); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
