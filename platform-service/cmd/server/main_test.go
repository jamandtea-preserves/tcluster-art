// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every route is behind cross-origin protection: a page on another site
// cannot POST to the API, while the same-origin UI and non-browser clients can.
func TestRootHandlerRefusesCrossSitePosts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/workspaces", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	srv := httptest.NewServer(rootHandler(mux))
	defer srv.Close()

	post := func(headers map[string]string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/workspaces", strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Content-Type", "text/plain")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := post(map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}); got != http.StatusForbidden {
		t.Errorf("cross-site POST: got %d, want 403", got)
	}
	if got := post(map[string]string{"Sec-Fetch-Site": "same-origin"}); got != http.StatusCreated {
		t.Errorf("same-origin POST: got %d, want 201", got)
	}
	if got := post(nil); got != http.StatusCreated {
		t.Errorf("non-browser POST: got %d, want 201", got)
	}
}
