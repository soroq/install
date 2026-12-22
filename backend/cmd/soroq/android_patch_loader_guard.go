package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"path"
	"strings"
)

const flutterLoaderDescriptor = "Lio/flutter/embedding/engine/loader/FlutterLoader;"

// patchLoaderMethods are the engine methods soroq_flutter calls by reflection to start a patch.
var patchLoaderMethods = []string{"setSoroqAotSharedLibraryOverridePath", "setSoroqStagedAssetBundlePath"}

// guardAndroidPatchLoader refuses an APK or AAB whose Dex code lacks the engine methods that load a patch.
//
// They are only ever called by reflection, so R8 removes them unless a keep rule matches exactly. An app
// built that way installs and runs, takes every patch, and never shows one; only a new store release can
// repair it. A file without any Dex code is not judged.
func guardAndroidPatchLoader(artifactPath string) error {
	zr, err := zip.OpenReader(artifactPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", artifactPath, err)
	}
	defer zr.Close()
	found := map[string]bool{}
	dexFiles := 0
	for _, f := range zr.File {
		dir, name := path.Split(f.Name)
		if (dir != "" && dir != "base/dex/") || !strings.HasPrefix(name, "classes") || path.Ext(name) != ".dex" {
			continue
		}
		dexFiles++
		r, err := f.Open()
		if err != nil {
			return fmt.Errorf("read %s from %s: %w", f.Name, artifactPath, err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return fmt.Errorf("read %s from %s: %w", f.Name, artifactPath, err)
		}
		names, err := dexMethodNames(data, flutterLoaderDescriptor)
		if err != nil {
			return fmt.Errorf("%s in %s: %w", f.Name, artifactPath, err)
		}
		for _, n := range names {
			found[n] = true
		}
	}
	if dexFiles == 0 {
		return nil
	}
	var missing []string
	for _, m := range patchLoaderMethods {
		if !found[m] {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("REFUSED: %s cannot load patches: the engine's %s is not in its code, so every patch would be "+
		"downloaded and never shown, and only a new store release could repair that. Nothing was registered.\n"+
		"The code shrinker (R8) removes these methods when no keep rule matches them. Run `flutter pub upgrade soroq_flutter`, "+
		"or add this to android/app/proguard-rules.pro, and release again:\n"+
		"  -keep class io.flutter.embedding.engine.loader.FlutterLoader { public *** setSoroq*(java.lang.String); public *** getSoroq*(); }",
		artifactPath, strings.Join(missing, " and "))
}

// dexMethodNames lists the names of the methods the Dex file knows for one class. A string constant with
// the same text is not a method, so the method table is read instead of searching the bytes.
func dexMethodNames(dex []byte, class string) ([]string, error) {
	if len(dex) < 0x70 || !bytes.HasPrefix(dex, []byte("dex\n")) {
		return nil, fmt.Errorf("not a Dex file")
	}
	u32 := func(off uint64) uint64 { return uint64(binary.LittleEndian.Uint32(dex[off:])) }
	table := func(header, entry uint64) (count, off uint64, err error) {
		count, off = u32(header), u32(header+4)
		if off+count*entry > uint64(len(dex)) {
			return 0, 0, fmt.Errorf("truncated Dex file")
		}
		return count, off, nil
	}
	strCount, strOff, err := table(0x38, 4)
	if err != nil {
		return nil, err
	}
	typeCount, typeOff, err := table(0x40, 4)
	if err != nil {
		return nil, err
	}
	methodCount, methodOff, err := table(0x58, 8)
	if err != nil {
		return nil, err
	}
	str := func(i uint64) string {
		if i >= strCount {
			return ""
		}
		p := u32(strOff + 4*i)
		for p < uint64(len(dex)) && dex[p]&0x80 != 0 { // the length, ULEB128
			p++
		}
		p++
		if p >= uint64(len(dex)) {
			return ""
		}
		end := bytes.IndexByte(dex[p:], 0)
		if end < 0 {
			return ""
		}
		return string(dex[p : p+uint64(end)])
	}
	var names []string
	for t := uint64(0); t < typeCount; t++ {
		if str(u32(typeOff+4*t)) != class {
			continue
		}
		for m := uint64(0); m < methodCount; m++ {
			e := methodOff + 8*m
			if uint64(binary.LittleEndian.Uint16(dex[e:])) == t {
				names = append(names, str(u32(e+4)))
			}
		}
	}
	return names, nil
}
