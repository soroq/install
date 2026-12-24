package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFreehandPatchNeedsTheReleaseFolder(t *testing.T) {
	built := filepath.Join(t.TempDir(), "my app")
	if err := os.MkdirAll(built, 0o755); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(t.TempDir(), "base_interface_validation.yaml")
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(built) + "/" + freehandBootstrapRelPath}).String()
	body := "callable:\n  - library: 'package:a/a.dart'\n  - library: '" + uri + "'\n"
	if err := os.WriteFile(spec, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := assertFreehandProjectPath(built, spec); err != nil {
		t.Fatalf("the release's own folder: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(built, link); err == nil {
		if err := assertFreehandProjectPath(link, spec); err != nil {
			t.Fatalf("a link to the release's folder: %v", err)
		}
	}
	other := t.TempDir()
	err := assertFreehandProjectPath(other, spec)
	if err == nil || !strings.Contains(err.Error(), built) || !strings.Contains(err.Error(), other) {
		t.Fatalf("another folder must be refused, naming both: %v", err)
	}
	if err := assertFreehandProjectPath(other, ""); err != nil {
		t.Fatalf("a base without the record: %v", err)
	}
}
