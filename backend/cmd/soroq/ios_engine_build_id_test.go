package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMachO writes a minimal arm64 Mach-O whose only load command is an LC_UUID of 16 times [id] (none when id is 0),
// followed by [tail], as code signing appends to the real one.
func fakeMachO(t *testing.T, path string, id byte, tail string) {
	t.Helper()
	le := binary.LittleEndian
	ncmds, size := uint32(0), uint32(0)
	if id != 0 {
		ncmds, size = 1, 24
	}
	var b []byte
	for _, v := range []uint32{0xfeedfacf, 0x0100000c, 0, 6, ncmds, size, 0, 0} {
		b = le.AppendUint32(b, v)
	}
	if id != 0 {
		b = le.AppendUint32(le.AppendUint32(b, 0x1b), 24)
		for i := 0; i < 16; i++ {
			b = append(b, id)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, tail...), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestIOSAppEmbedsTheSelectedToolchainsEngine(t *testing.T) {
	bundle, app := t.TempDir(), t.TempDir()
	packed := filepath.Join(bundle, "flutter_framework")
	embedded := filepath.Join(app, "Frameworks", "Flutter.framework", "Flutter")

	fakeMachO(t, packed, 0x78, "")
	fakeMachO(t, embedded, 0x78, "a code signature")
	id, err := assertIOSAppEngineIsToolchains(app, bundle)
	if err != nil || id != strings.Repeat("78", 16) {
		t.Fatalf("the toolchain's own engine, signed: id %q, err %v", id, err)
	}

	fakeMachO(t, embedded, 0x77, "")
	if _, err := assertIOSAppEngineIsToolchains(app, bundle); err == nil || !strings.Contains(err.Error(), "flutter clean") {
		t.Fatalf("another engine's build must be refused with what to do, got %v", err)
	}
	if err := os.Remove(embedded); err != nil {
		t.Fatal(err)
	}
	if _, err := assertIOSAppEngineIsToolchains(app, bundle); err == nil {
		t.Fatal("an app without an engine was accepted")
	}

	fakeMachO(t, packed, 0, "")
	fakeMachO(t, embedded, 0x77, "")
	if _, err := assertIOSAppEngineIsToolchains(app, bundle); err != nil {
		t.Fatalf("a toolchain engine without a build id is accepted as before: %v", err)
	}
}
