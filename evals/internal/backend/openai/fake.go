// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"context"
	"fmt"
	"sync"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/imgutil"
)

// Fake is an in-process ImagesAPI for tests and dry runs. It returns a
// small deterministic placeholder PNG per request and never touches
// the network.
type Fake struct {
	mu       sync.Mutex
	requests []Request
	counter  int

	// Err, when set, is returned by every Generate call.
	Err error
}

// NewFake returns a Fake.
func NewFake() *Fake { return &Fake{} }

// Generate records the request and returns a placeholder image.
func (f *Fake) Generate(_ context.Context, req Request) (*Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.Err != nil {
		return nil, f.Err
	}
	f.counter++

	endpoint := "generations"
	if req.Image != nil {
		endpoint = "edits"
	}
	seed := "none"
	if req.Seed != nil {
		seed = fmt.Sprint(*req.Seed)
	}
	key := fmt.Sprintf("openai-images:%s:%s:%s:%s:%s:%v", req.Model, endpoint, req.Prompt, req.Size, req.Quality, seed)
	w, h, _ := ParseSize(req.Size)
	return &Result{
		Bytes:     imgutil.Placeholder(key, w, h),
		RequestID: fmt.Sprintf("fake-req-%04d", f.counter),
		Endpoint:  endpoint,
	}, nil
}

// Requests returns a copy of the requests received so far.
func (f *Fake) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Request, len(f.requests))
	copy(out, f.requests)
	return out
}
