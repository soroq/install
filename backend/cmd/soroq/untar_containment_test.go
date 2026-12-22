package main

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// extractInto extracts into root/dst, so a write that escapes dst lands in root where the test can see
// it, never outside the test's own directory.
func extractInto(t *testing.T, b []byte) (root, dst string, err error) {
	t.Helper()
	root = t.TempDir()
	dst = filepath.Join(root, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	return root, dst, untarGzReader(bytes.NewReader(b), dst)
}

// CAT-06: each link resolves inside the root on its own, and together they do not. `l1 -> .`, then
// `l1/l2 -> ..` (which is dst/l2 -> dst/..), then `l2/x` is written to dst's parent.
func TestUntarRefusesToWriteThroughChainedSymlinks(t *testing.T) {
	root, _, err := extractInto(t, tarGz(t,
		tarEntry{name: "l1", typeflag: tar.TypeSymlink, linkname: "."},
		tarEntry{name: "l1/l2", typeflag: tar.TypeSymlink, linkname: ".."},
		tarEntry{name: "l2/escaped.txt", typeflag: tar.TypeReg, body: "outside"},
	))
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("want a refusal naming the symlink, got %v", err)
	}
	if fileExists(filepath.Join(root, "escaped.txt")) {
		t.Fatal("the archive wrote a file outside the extraction root")
	}
}

func TestUntarRefusesEveryEntryTypeBelowASymlinkedDirectory(t *testing.T) {
	below := map[string]tarEntry{
		"file":     {name: "link/f.txt", typeflag: tar.TypeReg, body: "x"},
		"dir":      {name: "link/sub/", typeflag: tar.TypeDir},
		"symlink":  {name: "link/s", typeflag: tar.TypeSymlink, linkname: "f.txt"},
		"hardlink": {name: "link/h", typeflag: tar.TypeLink, linkname: "real/kept.txt"},
		"deeper":   {name: "link/a/b/c.txt", typeflag: tar.TypeReg, body: "x"},
	}
	for name, entry := range below {
		t.Run(name, func(t *testing.T) {
			_, dst, err := extractInto(t, tarGz(t,
				tarEntry{name: "real/kept.txt", typeflag: tar.TypeReg, body: "kept"},
				tarEntry{name: "link", typeflag: tar.TypeSymlink, linkname: "real"},
				entry,
			))
			if err == nil || !strings.Contains(err.Error(), "nothing is extracted through a link") {
				t.Fatalf("want a refusal, got %v", err)
			}
			entries, rerr := os.ReadDir(filepath.Join(dst, "real"))
			if rerr != nil || len(entries) != 1 {
				t.Fatalf("something was created through the link: %v %v", entries, rerr)
			}
		})
	}
}

// A file entry at a path that is already a symlink or a hardlink replaces the link; it never writes
// into what the link points at.
func TestUntarNeverWritesIntoTheTargetOfAnExistingLink(t *testing.T) {
	for name, link := range map[string]tarEntry{
		"symlink":  {name: "alias.txt", typeflag: tar.TypeSymlink, linkname: "original.txt"},
		"hardlink": {name: "alias.txt", typeflag: tar.TypeLink, linkname: "original.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			_, dst, err := extractInto(t, tarGz(t,
				tarEntry{name: "original.txt", typeflag: tar.TypeReg, body: "original"},
				link,
				tarEntry{name: "alias.txt", typeflag: tar.TypeReg, body: "overwritten"},
			))
			if err != nil {
				t.Fatalf("replacing a link with a file is legitimate: %v", err)
			}
			if got := readFileString(t, filepath.Join(dst, "original.txt")); got != "original" {
				t.Fatalf("the write went through the %s: original.txt = %q", name, got)
			}
			info, err := os.Lstat(filepath.Join(dst, "alias.txt"))
			if err != nil || !info.Mode().IsRegular() || readFileString(t, filepath.Join(dst, "alias.txt")) != "overwritten" {
				t.Fatalf("alias.txt must be its own regular file: %v %v", info, err)
			}
		})
	}
}

// A hardlink may only name a regular file reached without following a link.
func TestUntarRefusesHardlinksToLinksOrThroughLinks(t *testing.T) {
	cases := map[string][]tarEntry{
		"to a symlink": {
			{name: "real.txt", typeflag: tar.TypeReg, body: "x"},
			{name: "sym", typeflag: tar.TypeSymlink, linkname: "real.txt"},
			{name: "hard", typeflag: tar.TypeLink, linkname: "sym"},
		},
		"through a symlinked directory": {
			{name: "real/f.txt", typeflag: tar.TypeReg, body: "x"},
			{name: "dirlink", typeflag: tar.TypeSymlink, linkname: "real"},
			{name: "hard", typeflag: tar.TypeLink, linkname: "dirlink/f.txt"},
		},
		"to a missing file": {
			{name: "hard", typeflag: tar.TypeLink, linkname: "nowhere.txt"},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			_, dst, err := extractInto(t, tarGz(t, entries...))
			if err == nil || !strings.Contains(err.Error(), "refusing archive hardlink") {
				t.Fatalf("want a hardlink refusal, got %v", err)
			}
			if _, lerr := os.Lstat(filepath.Join(dst, "hard")); lerr == nil {
				t.Fatal("the refused hardlink was created")
			}
		})
	}
}

// The links real archives contain still extract: Flutter's engine sources ship relative symlinks, and
// an install is re-extracted over a partial tree after an interruption.
func TestUntarStillExtractsOrdinaryLinksAndReExtracts(t *testing.T) {
	archive := tarGz(t,
		tarEntry{name: "pkg/", typeflag: tar.TypeDir},
		tarEntry{name: "pkg/real.txt", typeflag: tar.TypeReg, body: "real", mode: 0o755},
		tarEntry{name: "pkg/sym.txt", typeflag: tar.TypeSymlink, linkname: "real.txt"},
		tarEntry{name: "pkg/hard.txt", typeflag: tar.TypeLink, linkname: "pkg/real.txt"},
		tarEntry{name: "other/up.txt", typeflag: tar.TypeSymlink, linkname: "../pkg/real.txt"},
	)
	_, dst, err := extractInto(t, archive)
	if err != nil {
		t.Fatalf("first extraction: %v", err)
	}
	if err := untarGzReader(bytes.NewReader(archive), dst); err != nil {
		t.Fatalf("re-extraction over the same tree: %v", err)
	}
	for _, rel := range []string{"pkg/real.txt", "pkg/sym.txt", "pkg/hard.txt", "other/up.txt"} {
		if got := readFileString(t, filepath.Join(dst, filepath.FromSlash(rel))); got != "real" {
			t.Fatalf("%s = %q, want %q", rel, got, "real")
		}
	}
	if info, err := os.Stat(filepath.Join(dst, "pkg", "real.txt")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("file mode must survive: %v %v", info, err)
	}
}

func TestUntarCapsTheTotalDecompressedSize(t *testing.T) {
	previous := maxExtractedArchiveBytes
	maxExtractedArchiveBytes = 10
	t.Cleanup(func() { maxExtractedArchiveBytes = previous })

	if _, _, err := extractInto(t, tarGz(t,
		tarEntry{name: "a.txt", typeflag: tar.TypeReg, body: "12345"},
		tarEntry{name: "b.txt", typeflag: tar.TypeReg, body: "67890"},
	)); err != nil {
		t.Fatalf("an archive exactly at the cap must extract: %v", err)
	}
	_, dst, err := extractInto(t, tarGz(t,
		tarEntry{name: "a.txt", typeflag: tar.TypeReg, body: "12345"},
		tarEntry{name: "b.txt", typeflag: tar.TypeReg, body: "67890"},
		tarEntry{name: "c.txt", typeflag: tar.TypeReg, body: strings.Repeat("x", 4096)},
	))
	if err == nil || !strings.Contains(err.Error(), "expands to more than 10 bytes") {
		t.Fatalf("want the size cap refusal, got %v", err)
	}
	// The entry that crossed the cap was cut off one byte past the allowance, not written out in full.
	if info, serr := os.Stat(filepath.Join(dst, "c.txt")); serr == nil && info.Size() > 1 {
		t.Fatalf("the over-cap entry was written (%d bytes)", info.Size())
	}
}
