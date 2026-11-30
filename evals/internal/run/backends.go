// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/comfyui"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/backend/openai"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/sweep"
)

// Environment variables the factory reads for live comfyui-jobs
// providers.
const (
	EnvDispatcherURL    = "DISPATCHER_URL"
	EnvDispatcherAPIKey = "DISPATCHER_API_KEY"
)

// ResolvedProvider pairs a sweep provider block with its backend and
// the block hash used in cell IDs. The runner iterates these in order,
// so the report's column order matches the sweep YAML.
type ResolvedProvider struct {
	Spec      sweep.Provider
	Backend   backend.Backend
	BlockHash string
	// Params is the decoded, defaulted params value (for run.yaml).
	Params any
}

// ProviderFactory turns sweep provider blocks into backends. The CLI
// builds one from the environment; tests inject fakes.
type ProviderFactory struct {
	// Dispatcher, when set, serves every live comfyui-jobs provider.
	// When nil, one is built from DISPATCHER_URL (required) and
	// DISPATCHER_API_KEY (optional) on first use.
	Dispatcher   comfyui.Dispatcher
	PollInterval time.Duration

	// FakeDispatcher serves comfyui-jobs providers marked fake. Built
	// on first use when nil.
	FakeDispatcher comfyui.Dispatcher

	// ImagesAPI, when set, replaces the HTTP client of every live
	// openai-images provider (tests).
	ImagesAPI openai.ImagesAPI

	// ForceFake makes every provider use its fake (the --fake flag).
	ForceFake bool

	// Getenv reads environment variables. Defaults to os.Getenv.
	Getenv func(string) string
}

// ProviderTypes lists the provider types the factory can build.
func ProviderTypes() []string {
	return []string{comfyui.ProviderType, openai.ProviderType}
}

// Build resolves each provider block into a backend plus its block
// hash. It fails fast on any misconfiguration, before a single cell
// runs.
func (f *ProviderFactory) Build(providers []sweep.Provider) ([]ResolvedProvider, error) {
	if len(providers) == 0 {
		return nil, fmt.Errorf("run: providers must not be empty")
	}
	out := make([]ResolvedProvider, 0, len(providers))
	for i, p := range providers {
		rp, err := f.buildOne(p)
		if err != nil {
			return nil, fmt.Errorf("providers[%d] (%s): %w", i, p.ID, err)
		}
		out = append(out, rp)
	}
	return out, nil
}

func (f *ProviderFactory) getenv(k string) string {
	if f.Getenv != nil {
		return f.Getenv(k)
	}
	return os.Getenv(k)
}

func (f *ProviderFactory) buildOne(p sweep.Provider) (ResolvedProvider, error) {
	fake := p.Fake || f.ForceFake
	p.Fake = fake
	rp := ResolvedProvider{Spec: p}

	switch p.Type {
	case comfyui.ProviderType:
		var params comfyui.Params
		if err := p.DecodeParams(&params); err != nil {
			return rp, err
		}
		if err := params.Validate(); err != nil {
			return rp, err
		}
		d, err := f.dispatcher(fake)
		if err != nil {
			return rp, err
		}
		b := comfyui.NewBackendWithParams(d, params)
		if f.PollInterval > 0 && !fake {
			b = b.WithPollInterval(f.PollInterval)
		}
		rp.Backend, rp.Params = b, params

	case openai.ProviderType:
		var params openai.Params
		if err := p.DecodeParams(&params); err != nil {
			return rp, err
		}
		params = params.WithDefaults()
		if err := params.Validate(); err != nil {
			return rp, err
		}
		var api openai.ImagesAPI
		switch {
		case fake:
			api = openai.NewFake()
		case f.ImagesAPI != nil:
			api = f.ImagesAPI
		default:
			api = openai.NewClient(params.BaseURL, f.getenv(params.APIKeyEnv), time.Duration(params.TimeoutSeconds)*time.Second)
		}
		rp.Backend, rp.Params = openai.NewBackend(api, params), params

	default:
		types := ProviderTypes()
		sort.Strings(types)
		return rp, fmt.Errorf("unknown provider type %q (want one of: %s)", p.Type, strings.Join(types, ", "))
	}

	hash, err := HashProviderBlock(p.Type, fake, rp.Params)
	if err != nil {
		return rp, err
	}
	rp.BlockHash = hash
	return rp, nil
}

func (f *ProviderFactory) dispatcher(fake bool) (comfyui.Dispatcher, error) {
	if fake {
		if f.FakeDispatcher == nil {
			f.FakeDispatcher = comfyui.NewFakeDispatcher()
		}
		return f.FakeDispatcher, nil
	}
	if f.Dispatcher == nil {
		url := f.getenv(EnvDispatcherURL)
		if url == "" {
			return nil, fmt.Errorf("%s is required for live comfyui-jobs providers (or mark the provider fake: true, or run with --fake)", EnvDispatcherURL)
		}
		f.Dispatcher = comfyui.NewJobsAPIDispatcher(url, f.getenv(EnvDispatcherAPIKey))
	}
	return f.Dispatcher, nil
}
