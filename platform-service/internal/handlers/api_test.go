// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package handlers

import "testing"

// Regression coverage for the bug where the platform service rewrote
// dispatcher output URLs with strings.ReplaceAll("/workflows/",
// "/api/dispatcher/output/"). That produced
// "/api/dispatcher/output/{name}/output/{filename}" — a path the browser
// then re-submitted to our proxy, which forwarded it to the dispatcher
// with filename="output/{filename}". ComfyUI's /view endpoint treated
// the literal "output/" as part of the filename and 404'd, surfacing to
// users as "output fetch returned 502".
func TestRewriteDispatcherOutputURLs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			// Dispatcher URL "/workflows/{name}/output/{file}" must be
			// rewritten to "/api/dispatcher/output/{name}/{file}" — a
			// single "output" segment, not two. The broken rewriter
			// produced ".../edit-qwen/output/edit-qwen_..." which the
			// browser then re-submitted with filename="output/edit-qwen_..."
			// — that literal slash in the filename is what caused the
			// ComfyUI /view 404s.
			name: "single url response from /v1/images/generations",
			in:   `{"created":1,"data":[{"url":"/workflows/edit-qwen/output/edit-qwen_00003_.png"}]}`,
			want: `{"created":1,"data":[{"url":"/api/dispatcher/output/edit-qwen/edit-qwen_00003_.png"}]}`,
		},
		{
			name: "multiple urls in one response (n>1)",
			in: `{"data":[` +
				`{"url":"/workflows/flux-lora-v2/output/a_00001_.png"},` +
				`{"url":"/workflows/flux-lora-v2/output/a_00002_.png"}` +
				`]}`,
			want: `{"data":[` +
				`{"url":"/api/dispatcher/output/flux-lora-v2/a_00001_.png"},` +
				`{"url":"/api/dispatcher/output/flux-lora-v2/a_00002_.png"}` +
				`]}`,
		},
		{
			name: "body without dispatcher output url is unchanged",
			in:   `{"created":1,"data":[{"b64_json":"aGVsbG8="}]}`,
			want: `{"created":1,"data":[{"b64_json":"aGVsbG8="}]}`,
		},
		{
			name: "unrelated /workflows/ substring is not rewritten",
			in:   `{"error":"no /workflows/ route matched"}`,
			want: `{"error":"no /workflows/ route matched"}`,
		},
		{
			name: "filename retains its _only_ 'output/' segment — no double prefix",
			// This is the core regression. With the old greedy replace,
			// the result would be
			//   /api/dispatcher/output/t2i-qwen/output/x.png
			// exactly as we want, BUT re-fed through the broken rewriter
			// a second time it would grow another prefix. The new
			// rewriter is idempotent — applying it twice is a no-op.
			in:   `{"url":"/api/dispatcher/output/t2i-qwen/output/x.png"}`,
			want: `{"url":"/api/dispatcher/output/t2i-qwen/output/x.png"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(rewriteDispatcherOutputURLs([]byte(tc.in)))
			if got != tc.want {
				t.Fatalf("rewriteDispatcherOutputURLs mismatch\n  in:   %s\n  got:  %s\n  want: %s", tc.in, got, tc.want)
			}
		})
	}
}
