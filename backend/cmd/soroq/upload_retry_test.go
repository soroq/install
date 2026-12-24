package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUploadsSurviveABrokenConnection(t *testing.T) {
	old := uploadRetryDelays
	uploadRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { uploadRetryDelays = old }()
	t.Setenv("SOROQ_OPERATOR_TOKEN", "test-token")
	payload := strings.Repeat("apk", 100_000)
	artifact := filepath.Join(t.TempDir(), "app-release.apk")
	if err := os.WriteFile(artifact, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	uploads := map[string]func(base string) error{
		"release artifact": func(base string) error { _, err := uploadReleaseArtifact(base, "r1", artifact); return err },
		"android bundle":   func(base string) error { return uploadPatchBundleBytes(base+"/bundle", []byte(payload)) },
		"ios bundle": func(base string) error {
			return uploadEngineBundleOperator(base+"/bundle", operatorCredentials{}, []byte(payload))
		},
	}
	const reset = 0
	cases := []struct {
		name    string
		answers []int // the last one repeats
		calls   int
		ok      bool
	}{
		{"works at once", []int{200}, 1, true},
		{"connection reset twice", []int{reset, reset, 200}, 3, true},
		{"gateway error once", []int{502, 200}, 2, true},
		{"always reset", []int{reset}, 3, false},
		{"always a gateway error", []int{524}, 3, false},
		{"refusal is final", []int{400}, 1, false},
		{"server error is final", []int{500}, 1, false},
	}
	for what, upload := range uploads {
		for _, c := range cases {
			t.Run(what+"/"+c.name, func(t *testing.T) {
				calls := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					answer := c.answers[min(calls, len(c.answers)-1)]
					calls++
					if answer == reset {
						_, _ = io.CopyN(io.Discard, r.Body, 1000)
						panic(http.ErrAbortHandler)
					}
					if body, _ := io.ReadAll(r.Body); string(body) != payload {
						t.Errorf("call %d got %d bytes, want the whole file", calls, len(body))
					}
					w.WriteHeader(answer)
					_, _ = io.WriteString(w, "{}")
				}))
				defer srv.Close()
				if err := upload(srv.URL); (err == nil) != c.ok {
					t.Fatalf("err=%v, want ok=%v", err, c.ok)
				}
				if calls != c.calls {
					t.Fatalf("%d calls, want %d", calls, c.calls)
				}
			})
		}
	}
}
