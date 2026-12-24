package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// uploadRetryDelays are the waits before the second and the third attempt. A variable for tests.
var uploadRetryDelays = []time.Duration{2 * time.Second, 6 * time.Second}

// doUploadWithRetry sends an upload again when the connection breaks or a gateway answers for the server.
//
// Only for uploads the server stores under a fixed key, where the same bytes sent twice leave the same
// result: a release's artifact and a patch's bundle. Never for a request that creates a release or a
// patch. newRequest must return a fresh body each time. Any other answer, a refusal included, is final.
func doUploadWithRetry(client *http.Client, what string, newRequest func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := newRequest()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err == nil && !gatewayFailure(resp.StatusCode) {
			return resp, nil
		}
		if attempt == len(uploadRetryDelays) {
			if err != nil {
				return nil, fmt.Errorf("uploading the %s failed %d times: %w", what, attempt+1, err)
			}
			return resp, nil
		}
		reason := ""
		if err != nil {
			reason = err.Error()
		} else {
			reason = resp.Status
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
		fmt.Fprintf(os.Stderr, "soroq: uploading the %s was interrupted (%s); trying again (%d of %d)\n",
			what, reason, attempt+2, len(uploadRetryDelays)+1)
		time.Sleep(uploadRetryDelays[attempt])
	}
}

// gatewayFailure is a status sent by a proxy in front of the server (520-524 are Cloudflare's).
func gatewayFailure(status int) bool {
	return status >= 502 && status <= 504 || status >= 520 && status <= 524
}
