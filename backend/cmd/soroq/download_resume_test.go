package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flakyArchiveServer serves body, cutting the FIRST response off after cut bytes. honourRange decides
// whether later Range requests get a 206 from the requested byte or the whole body again (200).
func flakyArchiveServer(t *testing.T, body []byte, cut int, honourRange bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		start := 0
		if rng := r.Header.Get("Range"); honourRange && strings.HasPrefix(rng, "bytes=") {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
		}
		if n == 1 {
			_, _ = w.Write(body[start:cut])
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close() // the network drops mid-download
			}
			return
		}
		_, _ = w.Write(body[start:])
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func downloadFor(t *testing.T, url string) (string, int64, []byte, error) {
	t.Helper()
	old := archiveDownloadBackoff
	archiveDownloadBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { archiveDownloadBackoff = old })
	f, err := os.CreateTemp(t.TempDir(), "archive-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum, n, derr := streamDownloadToFile(url, f, nil)
	got, _ := os.ReadFile(f.Name())
	return sum, n, got, derr
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestDownloadResumesAfterADroppedConnection(t *testing.T) {
	body := bytes.Repeat([]byte("soroq-archive-"), 50000) // 700 KB
	srv, calls := flakyArchiveServer(t, body, 300000, true)
	sum, n, got, err := downloadFor(t, srv.URL)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("expected one resume (2 requests), got %d", calls.Load())
	}
	if n != int64(len(body)) || !bytes.Equal(got, body) || sum != sha(body) {
		t.Errorf("resumed file differs: n=%d want %d, sha match=%v", n, len(body), sum == sha(body))
	}
}

func TestDownloadRestartsWhenTheServerIgnoresTheRange(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), 70000)
	srv, calls := flakyArchiveServer(t, body, 250000, false)
	sum, n, got, err := downloadFor(t, srv.URL)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if calls.Load() != 2 || n != int64(len(body)) || !bytes.Equal(got, body) || sum != sha(body) {
		t.Errorf("restart path: calls=%d n=%d equal=%v sha=%v", calls.Load(), n, bytes.Equal(got, body), sum == sha(body))
	}
}

func TestDownloadDoesNotRetryAClientError(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "no such archive", http.StatusNotFound)
	}))
	defer srv.Close()
	if _, _, _, err := downloadFor(t, srv.URL); err == nil || !strings.Contains(err.Error(), "no such archive") {
		t.Fatalf("404 should fail with the server's message, got %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("a 404 was retried %d times", calls.Load()-1)
	}
}

// fastDownloadDeadlines makes a stall take milliseconds instead of a minute.
func fastDownloadDeadlines(t *testing.T, responseHeader, idleRead time.Duration) {
	t.Helper()
	old := archiveDownloadTimeouts
	archiveDownloadTimeouts.ResponseHeader, archiveDownloadTimeouts.IdleRead = responseHeader, idleRead
	t.Cleanup(func() { archiveDownloadTimeouts = old })
}

// rangeStart parses the first byte a request asks for ("" -> 0).
func rangeStart(r *http.Request) int {
	start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"))
	return start
}

// serveArchiveFrom answers a (possibly ranged) request for body and returns the first byte to send.
func serveArchiveFrom(w http.ResponseWriter, r *http.Request, body []byte) int {
	start := rangeStart(r)
	if r.Header.Get("Range") != "" {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
	}
	return start
}

// A socket that goes silent mid-body used to hang the install for ever: http.DefaultClient has no
// deadline of any kind. Here the server never honours a range and always stalls at the same byte, so
// no attempt gets further than the one before and the download must give up, promptly.
func TestDownloadFailsWhenTheBodyStalls(t *testing.T) {
	fastDownloadDeadlines(t, time.Second, 60*time.Millisecond)
	body := bytes.Repeat([]byte("stalled-"), 20000)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:40000])
		w.(http.Flusher).Flush()
		<-r.Context().Done() // silence until the client gives up on this connection
	}))
	defer srv.Close()

	done := make(chan error, 1)
	go func() {
		_, _, _, err := downloadFor(t, srv.URL)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "sent nothing for") {
			t.Fatalf("a stalled body must fail naming the stall, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a stalled download hung instead of failing")
	}
	// The first attempt got somewhere (0 -> 40000 bytes); the next six got no further.
	if want := int64(archiveDownloadAttempts + 1); calls.Load() != want {
		t.Errorf("stalled at the same byte every time: want %d requests, got %d", want, calls.Load())
	}
}

// Same hang, earlier: the server accepts the connection and never answers.
func TestDownloadFailsWhenTheServerNeverAnswers(t *testing.T) {
	fastDownloadDeadlines(t, 60*time.Millisecond, time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := downloadFor(t, srv.URL)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "download failed after") {
			t.Fatalf("a server that never answers must fail the download, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a download with no response headers hung instead of failing")
	}
}

// The deadline is on silence, not on duration: a download that takes many times the idle limit, but
// never goes quiet for that long, completes in one request.
func TestDownloadAllowsASlowButProgressingBody(t *testing.T) {
	fastDownloadDeadlines(t, time.Second, 400*time.Millisecond)
	body := bytes.Repeat([]byte("slow-but-steady-"), 2000)
	const chunks = 16
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		step := len(body) / chunks
		for i := 0; i < chunks; i++ {
			_, _ = w.Write(body[i*step : (i+1)*step])
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond) // 1.6 s in all: four idle limits
		}
	}))
	defer srv.Close()
	sum, n, _, err := downloadFor(t, srv.URL)
	if err != nil {
		t.Fatalf("a slow, progressing download must not be cut off: %v", err)
	}
	if calls.Load() != 1 || n != int64(len(body)) || sum != sha(body) {
		t.Errorf("calls=%d n=%d sha match=%v", calls.Load(), n, sum == sha(body))
	}
}

// A link that drops every 50 KB needs far more than six attempts for 700 KB, and every one of them
// moves the file forward. The counter used to run out regardless.
func TestDownloadAttemptCounterResetsOnProgress(t *testing.T) {
	body := bytes.Repeat([]byte("soroq-archive-"), 50000) // 700 KB
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		start := serveArchiveFrom(w, r, body)
		end := start + 50000
		if end >= len(body) {
			_, _ = w.Write(body[start:])
			return
		}
		_, _ = w.Write(body[start:end])
		w.(http.Flusher).Flush()
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()
	sum, n, got, err := downloadFor(t, srv.URL)
	if err != nil {
		t.Fatalf("a download that progresses on every attempt must finish: %v", err)
	}
	if calls.Load() <= archiveDownloadAttempts {
		t.Fatalf("the test must need more than %d requests to mean anything, used %d", archiveDownloadAttempts, calls.Load())
	}
	if n != int64(len(body)) || !bytes.Equal(got, body) || sum != sha(body) {
		t.Errorf("file differs after %d resumes", calls.Load()-1)
	}
}

// Ctrl-C used to cost the whole download. What an earlier process left in the partial file is now
// hashed and resumed, with one ranged request for the rest.
func TestDownloadResumesAPartialFileLeftByAnEarlierProcess(t *testing.T) {
	body := bytes.Repeat([]byte("across-processes-"), 40000)
	const have = 300000
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		_, _ = w.Write(body[serveArchiveFrom(w, r, body):])
	}))
	defer srv.Close()

	partial, err := archivePartialPath(t.TempDir(), sha(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partial, body[:have], 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(partial, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum, n, err := streamDownloadToFile(srv.URL, f, nil)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(ranges) != 1 || ranges[0] != fmt.Sprintf("bytes=%d-", have) {
		t.Fatalf("want exactly one request for the missing bytes, got %q", ranges)
	}
	got, _ := os.ReadFile(partial)
	if n != int64(len(body)) || !bytes.Equal(got, body) || sum != sha(body) {
		t.Errorf("resumed file differs: n=%d want %d, sha match=%v", n, len(body), sum == sha(body))
	}
}

// The earlier process finished the download and died before using it: nothing is fetched again.
func TestDownloadAcceptsACompletePartialFile(t *testing.T) {
	body := bytes.Repeat([]byte("already-complete-"), 10000)
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rangeStart(r) >= len(body) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		n, _ := w.Write(body[serveArchiveFrom(w, r, body):])
		served.Add(int64(n))
	}))
	defer srv.Close()
	partial := filepath.Join(t.TempDir(), sha(body)+".part")
	if err := os.WriteFile(partial, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(partial, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum, n, err := streamDownloadToFile(srv.URL, f, nil)
	if err != nil || n != int64(len(body)) || sum != sha(body) {
		t.Fatalf("a complete partial file must be accepted as is: n=%d err=%v", n, err)
	}
	if served.Load() != 0 {
		t.Errorf("%d bytes were downloaded again", served.Load())
	}
}

func TestArchivePartialPathIsNamedAfterTheArchive(t *testing.T) {
	root := t.TempDir()
	sum := sha([]byte("archive"))
	path, err := archivePartialPath(root, strings.ToUpper(sum))
	if err != nil || path != filepath.Join(root, sum+".part") {
		t.Fatalf("path = %q, %v", path, err)
	}
	for _, bad := range []string{"", "../../etc/passwd", sum[:10], sum + "/x"} {
		if _, err := archivePartialPath(root, bad); err == nil {
			t.Errorf("sha256 %q must be refused as a file name", bad)
		}
	}
}

func TestAbandonedArchivePartialsAreRemoved(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	write := func(name string, age time.Duration) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	abandoned := write(sha([]byte("old"))+".part", 30*24*time.Hour)
	recent := write(sha([]byte("recent"))+".part", time.Hour)
	current := write(sha([]byte("current"))+".part", 30*24*time.Hour)
	notOurs := write("notes.part", 30*24*time.Hour)
	removeAbandonedArchivePartials(root, current, now)
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Errorf("a partial untouched for a month must be removed")
	}
	for _, kept := range []string{recent, current, notOurs} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s must be kept: %v", filepath.Base(kept), err)
		}
	}
}

func installDirWith(t *testing.T, dir, marker string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func installMarker(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "marker"))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func TestReplaceInstalledDirSwapsAndCleansUp(t *testing.T) {
	root := t.TempDir()
	versionDir, newDir := filepath.Join(root, "1.0.0"), filepath.Join(root, ".tmp-install-1")
	installDirWith(t, newDir, "new")
	if err := replaceInstalledDir(newDir, versionDir); err != nil {
		t.Fatalf("first install: %v", err)
	}
	installDirWith(t, newDir, "newer")
	if err := replaceInstalledDir(newDir, versionDir); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got := installMarker(t, versionDir); got != "newer" {
		t.Fatalf("installed = %q, want the new tree", got)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Fatalf("nothing but the install may remain, found %d entries", len(entries))
	}
}

// The old code deleted the working install and THEN renamed. When that rename failed — or the process
// died first — nothing was installed. Now the previous install is still there.
func TestReplaceInstalledDirKeepsThePreviousInstallWhenTheSwapFails(t *testing.T) {
	root := t.TempDir()
	versionDir, newDir := filepath.Join(root, "1.0.0"), filepath.Join(root, ".tmp-install-1")
	installDirWith(t, versionDir, "working")
	installDirWith(t, newDir, "new")
	old := renameInstallDir
	renameInstallDir = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { renameInstallDir = old })
	if err := replaceInstalledDir(newDir, versionDir); err == nil {
		t.Fatal("the failed swap must be reported")
	}
	if got := installMarker(t, versionDir); got != "working" {
		t.Fatalf("after a failed swap the previous install must still be in place, found %q", got)
	}
}

// The process died between the two renames: the previous install is aside, nothing is in place. The
// next run puts it back before asking whether the version is installed.
func TestInterruptedReplaceIsRestoredOnTheNextRun(t *testing.T) {
	root := t.TempDir()
	versionDir := filepath.Join(root, "1.0.0")
	installDirWith(t, installReplacedDir(versionDir), "working")
	if err := restoreInterruptedInstallReplace(versionDir); err != nil {
		t.Fatal(err)
	}
	if got := installMarker(t, versionDir); got != "working" {
		t.Fatalf("the interrupted install must be restored, found %q", got)
	}
	// With an install in place, a leftover aside directory is never moved over it.
	installDirWith(t, installReplacedDir(versionDir), "stale")
	if err := restoreInterruptedInstallReplace(versionDir); err != nil {
		t.Fatal(err)
	}
	if got := installMarker(t, versionDir); got != "working" {
		t.Fatalf("an existing install must not be overwritten by a leftover, found %q", got)
	}
}
