package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// A failed synthesis that names copied classes the plan did not have asks for the patch to be planned again; one
// that names nothing new, or nothing at all, is an ordinary failure (no endless replanning).
func TestR12ReplanRequest(t *testing.T) {
	defer resetFreehandR12()
	resetFreehandR12()
	dir := t.TempDir()
	if err := freehandR12ReplanRequest(dir); err != nil {
		t.Fatalf("no request file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "r12_replan.json"), []byte(`{"copied":["package:a/a.dart|A","package:a/a.dart|B"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var again *errFreehandR12Replan
	if err := freehandR12ReplanRequest(dir); !errors.As(err, &again) || len(again.copied) != 2 {
		t.Fatalf("want a replan with 2 classes, got %v", err)
	}
	freehandR12.Active = true
	freehandR12.Copied = again.copied
	if err := freehandR12ReplanRequest(dir); err != nil {
		t.Fatalf("already planned with them: %v", err)
	}
	args := withFreehandR12(nil)
	if len(args) != 6 || args[4] != "--r12-copied" || args[5] != "package:a/a.dart|A,package:a/a.dart|B" {
		t.Fatalf("synthesis arguments: %v", args)
	}
}

// Two builds may prepare the same shared toolchain at the same time.
func TestCopyFileContentsConcurrently(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, make([]byte, 1<<20), 0o755); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- copyFileContents(src, dst) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(dst)
	if err != nil || info.Size() != 1<<20 || info.Mode().Perm() != 0o755 {
		t.Fatal(fmt.Sprint(info, err))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".dst.tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The module may leave out a planned swap only in a mixin application, and only one the plan named.
func TestDropFreehandR12UnusedSwaps(t *testing.T) {
	saved := freehandR12.Swaps
	defer func() { freehandR12.Swaps = saved }()
	app, plain := "package:a/a.dart::__P&State&TickerMixin::dispose", "package:flutter/f.dart::Text::build"
	freehandR12.Swaps = map[string]bool{app: true, plain: true}
	if err := dropFreehandR12UnusedSwaps([]string{app}); err != nil {
		t.Fatal(err)
	}
	if freehandR12.Swaps[app] || !freehandR12.Swaps[plain] {
		t.Fatalf("wrong swaps left: %v", freehandR12.Swaps)
	}
	for _, l := range []string{plain, app, "nonsense"} {
		if err := dropFreehandR12UnusedSwaps([]string{l}); err == nil {
			t.Fatalf("%q must be refused", l)
		}
	}
}
