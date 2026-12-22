package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var catalogFreshnessTestRecords atomic.Int64

// The suite serves fixed-date fixture catalogs from httptest servers, and the OS may hand a later test
// a port an earlier one used. With one shared record, an older fixture on a reused port would be
// refused as a replay of the newer one. Tests that are not about freshness therefore get a new, empty
// record for every catalog fetch; the freshness tests below pin one record with useCatalogFreshnessRecord.
func init() {
	catalogFreshnessPath = func() (string, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".soroq", "catalog-freshness-tests",
			fmt.Sprintf("%d.json", catalogFreshnessTestRecords.Add(1))), nil
	}
}

// useCatalogFreshnessRecord gives the test the production behaviour: one record under its own HOME.
func useCatalogFreshnessRecord(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	previous, previousAllow := catalogFreshnessPath, allowCatalogRollback
	catalogFreshnessPath = defaultCatalogFreshnessPath
	allowCatalogRollback = false
	t.Cleanup(func() { catalogFreshnessPath, allowCatalogRollback = previous, previousAllow })
	path, err := defaultCatalogFreshnessPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// swappableCatalogServer serves whatever signed v1 and v2 catalogs the test currently holds, from ONE
// base URL -- which is what a replay looks like to the CLI.
type swappableCatalogServer struct {
	mu     sync.Mutex
	bodies map[string][]byte // "/v1/catalog" -> body, "/v1/catalog.sig" -> signature, ...
	URL    string
}

func newSwappableCatalogServer(t *testing.T) *swappableCatalogServer {
	t.Helper()
	s := &swappableCatalogServer{bodies: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, ok := s.bodies[r.URL.Path]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

func (s *swappableCatalogServer) serve(route string, body []byte, sigHex string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodies["/"+route+"/catalog"] = body
	s.bodies["/"+route+"/catalog.sig"] = []byte(sigHex)
}

func v1CatalogDated(generatedAt string) []byte {
	field := ""
	if generatedAt != "" {
		field = `"generated_at": "` + generatedAt + `", `
	}
	return []byte(`{"schema": "soroq.catalog.v1", ` + field +
		`"platforms": {"ios": {"frontend_version": "fe-v1", "toolchain_version": "tc-v1"}}}`)
}

func v2CatalogDated(generatedAt string) []byte {
	return []byte(strings.Replace(string(v2Body()), "2026-09-13T00:00:00Z", generatedAt, 1))
}

func TestOlderSignedCatalogIsRefusedAsAReplay(t *testing.T) {
	statePath := useCatalogFreshnessRecord(t)
	signer := setupTestSigner(t)
	srv := newSwappableCatalogServer(t)
	serveV1 := func(generatedAt string) {
		body := v1CatalogDated(generatedAt)
		srv.serve("v1", body, signBytes(t, signer, body))
	}

	serveV1("2026-12-10T00:00:00Z")
	if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
		t.Fatalf("first catalog: %v", err)
	}
	// The same catalog again, and a newer one, are both fine.
	if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
		t.Fatalf("same catalog again: %v", err)
	}
	serveV1("2026-12-20T08:30:00+05:30")
	if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
		t.Fatalf("newer catalog: %v", err)
	}

	// The first one replayed: validly signed, older.
	serveV1("2026-12-10T00:00:00Z")
	_, err := fetchVerifiedCatalog(srv.URL)
	if err == nil {
		t.Fatal("an older signed catalog was accepted after a newer one")
	}
	for _, want := range []string{"REFUSED", "older", "2026-12-10T00:00:00Z", "2026-12-20T08:30:00+05:30", statePath, "--allow-catalog-rollback"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal is missing %q:\n%v", want, err)
		}
	}
	// An undated catalog after a dated one is older by construction.
	serveV1("")
	if _, err := fetchVerifiedCatalog(srv.URL); err == nil || !strings.Contains(err.Error(), "no generated_at") {
		t.Fatalf("an undated catalog after a dated one must be refused, got %v", err)
	}
	// The refusals did not lower the mark: the newer catalog still works.
	serveV1("2026-12-20T08:30:00+05:30")
	if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
		t.Fatalf("newest catalog after refusals: %v", err)
	}
}

func TestCatalogFreshnessIsKeptPerAPIBaseAndPerRoute(t *testing.T) {
	useCatalogFreshnessRecord(t)
	signer := setupTestSigner(t)
	first, second := newSwappableCatalogServer(t), newSwappableCatalogServer(t)

	newV1 := v1CatalogDated("2026-12-20T00:00:00Z")
	first.serve("v1", newV1, signBytes(t, signer, newV1))
	if _, err := fetchVerifiedCatalog(first.URL); err != nil {
		t.Fatal(err)
	}
	// Another API base (staging, a mirror) has its own timeline.
	oldV1 := v1CatalogDated("2026-01-01T00:00:00Z")
	second.serve("v1", oldV1, signBytes(t, signer, oldV1))
	if _, err := fetchVerifiedCatalog(second.URL); err != nil {
		t.Fatalf("another API base must not inherit the first one's mark: %v", err)
	}
	// So has v2 on the same base: it is older than v1's mark and still the newest v2 seen.
	v2Old := v2CatalogDated("2026-06-01T00:00:00Z")
	first.serve("v2", v2Old, signBytes(t, signer, v2Old))
	if _, err := fetchVerifiedCatalogV2(first.URL); err != nil {
		t.Fatalf("v2 must not be compared with v1's mark: %v", err)
	}
	v2Older := v2CatalogDated("2026-05-01T00:00:00Z")
	first.serve("v2", v2Older, signBytes(t, signer, v2Older))
	if _, err := fetchVerifiedCatalogV2(first.URL); err == nil || !strings.Contains(err.Error(), "REFUSED: the v2 catalog") {
		t.Fatalf("an older v2 catalog must be refused, got %v", err)
	}
}

func TestOperatorCanAcceptADeliberateCatalogRollback(t *testing.T) {
	useCatalogFreshnessRecord(t)
	signer := setupTestSigner(t)
	srv := newSwappableCatalogServer(t)
	for _, generatedAt := range []string{"2026-12-20T00:00:00Z", "2026-12-10T00:00:00Z"} {
		body := v1CatalogDated(generatedAt)
		srv.serve("v1", body, signBytes(t, signer, body))
		if generatedAt == "2026-12-20T00:00:00Z" {
			if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := fetchVerifiedCatalog(srv.URL); err == nil {
		t.Fatal("the rolled-back catalog must be refused without the override")
	}

	allowCatalogRollback = true
	_, stderr := captureStdoutStderr(t, func() {
		if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
			t.Fatalf("--allow-catalog-rollback must accept the older catalog: %v", err)
		}
	})
	if !strings.Contains(stderr, "--allow-catalog-rollback") {
		t.Fatalf("the override must be visible in the output, got %q", stderr)
	}
	// The mark moved back with the operator's decision, so the next plain command works.
	allowCatalogRollback = false
	if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
		t.Fatalf("after an accepted rollback the same catalog must keep working: %v", err)
	}
}

// Catalogs signed before generated_at existed, and machines upgraded from a CLI that kept no record,
// keep working: unknown is not a refusal.
func TestUndatedCatalogWithoutARecordIsAccepted(t *testing.T) {
	statePath := useCatalogFreshnessRecord(t)
	signer := setupTestSigner(t)
	srv := newSwappableCatalogServer(t)
	body := v1CatalogDated("")
	srv.serve("v1", body, signBytes(t, signer, body))
	for i := 0; i < 2; i++ {
		if _, err := fetchVerifiedCatalog(srv.URL); err != nil {
			t.Fatalf("undated catalog, fetch %d: %v", i+1, err)
		}
	}
	if fileExists(statePath) {
		t.Fatal("an undated catalog must not create a record")
	}
}

func TestDamagedCatalogFreshnessRecordIsReportedNotIgnored(t *testing.T) {
	statePath := useCatalogFreshnessRecord(t)
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, statePath, "{not json")
	err := enforceCatalogFreshness("https://api.example.test", "v1", "2026-12-20T00:00:00Z")
	if err == nil || !strings.Contains(err.Error(), statePath) || !strings.Contains(err.Error(), "Delete the file") {
		t.Fatalf("want an error naming the record and the way out, got %v", err)
	}
}

// The override is a real flag on the commands that resolve versions from a catalog. The fixture server
// holds no toolchain manifests, so each command fails AFTER the catalog step; what matters is whether
// the catalog step is what refused.
func TestCatalogRollbackFlagIsOfferedBySetupAndFlutterCommands(t *testing.T) {
	commands := map[string]func(api string, extra ...string) error{
		"setup": func(api string, extra ...string) error {
			return runSetup(append([]string{"--platforms", "ios", "--api", api}, extra...))
		},
		"flutter versions": func(api string, extra ...string) error {
			return runFlutterVersions(append([]string{"--api", api}, extra...))
		},
		"flutter use": func(api string, extra ...string) error {
			return runFlutterUse(append([]string{"3.44.2", "--api", api, "--project-dir", t.TempDir()}, extra...))
		},
	}
	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			useCatalogFreshnessRecord(t)
			signer := setupTestSigner(t)
			srv := newSwappableCatalogServer(t)
			serve := func(generatedAt string) {
				v1, v2 := v1CatalogDated(generatedAt), v2CatalogDated(generatedAt)
				srv.serve("v1", v1, signBytes(t, signer, v1))
				srv.serve("v2", v2, signBytes(t, signer, v2))
			}
			var first, refused, allowed error
			captureStdoutStderr(t, func() {
				serve("2026-12-20T00:00:00Z")
				first = run(srv.URL)
				serve("2026-12-10T00:00:00Z")
				refused = run(srv.URL)
				allowed = run(srv.URL, "--allow-catalog-rollback")
			})
			const replay = "older than one this machine already accepted"
			if first != nil && strings.Contains(first.Error(), replay) {
				t.Fatalf("the first catalog cannot be a replay: %v", first)
			}
			if refused == nil || !strings.Contains(refused.Error(), replay) || !strings.Contains(refused.Error(), "--allow-catalog-rollback") {
				t.Fatalf("the rolled-back catalog must be refused naming the flag, got %v", refused)
			}
			if allowed != nil && (strings.Contains(allowed.Error(), replay) || strings.Contains(allowed.Error(), "flag provided but not defined")) {
				t.Fatalf("--allow-catalog-rollback must get past the catalog step, got %v", allowed)
			}
		})
	}
}
