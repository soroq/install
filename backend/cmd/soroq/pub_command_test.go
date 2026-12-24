//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeFlutter writes a flutter that counts its runs in dir/runs and then does body.
func fakeFlutter(t *testing.T, body string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "flutter")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho run >> runs\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func runCount(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run")
}

func TestRunFlutterPubStopsAStalledDownload(t *testing.T) {
	oldTimeout := pubAttemptTimeout
	pubAttemptTimeout = 6 * time.Second // the fake must have started, also on a loaded machine
	defer func() { pubAttemptTimeout = oldTimeout }()

	// The grandchild inherits the output pipe, as dart does under flutter.
	bin, dir := fakeFlutter(t, "sleep 300 &\necho $! > child\nwait")
	start := time.Now()
	err := runFlutterPub(bin, dir, nil, "add", "soroq_flutter")
	if err == nil || !strings.Contains(err.Error(), "did not finish") || !strings.Contains(err.Error(), "network") {
		t.Fatalf("want a timeout error that names the network, got %v", err)
	}
	if took := time.Since(start); took > 60*time.Second {
		t.Fatalf("took %s", took)
	}
	if n := runCount(t, dir); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
	b, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; syscall.Kill(pid, 0) == nil; i++ {
		if i > 100 {
			t.Fatalf("the child process %d outlived the timeout", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRunFlutterPubRecoversOnTheSecondAttempt(t *testing.T) {
	oldTimeout := pubAttemptTimeout
	pubAttemptTimeout = 5 * time.Second
	defer func() { pubAttemptTimeout = oldTimeout }()
	bin, dir := fakeFlutter(t, `[ "$(wc -l < runs)" -gt 1 ] || sleep 300`)
	if err := runFlutterPub(bin, dir, nil, "get"); err != nil {
		t.Fatal(err)
	}
	if n := runCount(t, dir); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
}

func TestRunFlutterPubDoesNotRepeatAPubError(t *testing.T) {
	bin, dir := fakeFlutter(t, "echo version solving failed; exit 65")
	err := runFlutterPub(bin, dir, nil, "add", "soroq_flutter")
	if err == nil || !strings.Contains(err.Error(), "flutter pub add soroq_flutter failed") {
		t.Fatalf("got %v", err)
	}
	if n := runCount(t, dir); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
}
