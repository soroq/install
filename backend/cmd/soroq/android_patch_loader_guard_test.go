package main

import (
	"archive/zip"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tinyDex builds the tables the guard reads: strings, types and methods. Every method belongs to class.
func tinyDex(class string, methods, constants []string) []byte {
	strs := append(append([]string{class}, methods...), constants...)
	le := binary.LittleEndian
	const header = 0x70
	strOff := header
	typeOff := strOff + 4*len(strs)
	methodOff := typeOff + 4
	b := make([]byte, methodOff+8*len(methods))
	copy(b, "dex\n039\x00")
	for off, v := range map[int]int{0x38: len(strs), 0x3c: strOff, 0x40: 1, 0x44: typeOff, 0x58: len(methods), 0x5c: methodOff} {
		le.PutUint32(b[off:], uint32(v))
	}
	for i := range methods {
		le.PutUint32(b[methodOff+8*i+4:], uint32(i+1))
	}
	for i, s := range strs {
		le.PutUint32(b[strOff+4*i:], uint32(len(b)))
		b = append(b, byte(len(s)))
		b = append(append(b, s...), 0)
	}
	return b
}

func writeZip(t *testing.T, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGuardAndroidPatchLoader(t *testing.T) {
	good := tinyDex(flutterLoaderDescriptor, patchLoaderMethods, nil)
	other := tinyDex("Lcom/example/Main;", []string{"onCreate"}, nil)
	cases := []struct {
		name    string
		files   map[string][]byte
		refused bool
	}{
		{"apk", map[string][]byte{"classes.dex": good}, false},
		{"apk, second dex", map[string][]byte{"classes.dex": other, "classes2.dex": good}, false},
		{"aab", map[string][]byte{"base/dex/classes.dex": good}, false},
		{"no code at all", map[string][]byte{"lib/arm64-v8a/libapp.so": nil}, false},
		{"methods removed", map[string][]byte{"classes.dex": other}, true},
		{"only the names as constants", map[string][]byte{"classes.dex": tinyDex(flutterLoaderDescriptor, []string{"startInitialization"}, patchLoaderMethods)}, true},
		{"methods on another class", map[string][]byte{"classes.dex": tinyDex("Lcom/example/Fake;", patchLoaderMethods, nil)}, true},
		{"one method removed", map[string][]byte{"classes.dex": tinyDex(flutterLoaderDescriptor, patchLoaderMethods[:1], nil)}, true},
		{"dex in an asset folder does not count", map[string][]byte{"classes.dex": other, "assets/classes.dex": good}, true},
		{"truncated dex", map[string][]byte{"classes.dex": good[:0x74]}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := guardAndroidPatchLoader(writeZip(t, c.files))
			if (err != nil) != c.refused {
				t.Fatalf("refused=%v, err=%v", c.refused, err)
			}
		})
	}
}

// Real artifacts, when the caller has them: SOROQ_TEST_PATCHABLE_APKS / SOROQ_TEST_UNPATCHABLE_APKS (colon lists).
func TestGuardAndroidPatchLoaderOnRealArtifacts(t *testing.T) {
	good, bad := os.Getenv("SOROQ_TEST_PATCHABLE_APKS"), os.Getenv("SOROQ_TEST_UNPATCHABLE_APKS")
	if good == "" && bad == "" {
		t.Skip("no artifacts given")
	}
	for _, p := range strings.Split(good, ":") {
		if err := guardAndroidPatchLoader(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range strings.Split(bad, ":") {
		if err := guardAndroidPatchLoader(p); err == nil || !strings.Contains(err.Error(), "REFUSED") {
			t.Errorf("%s: want a refusal, got %v", p, err)
		}
	}
}
