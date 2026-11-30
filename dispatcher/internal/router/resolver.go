// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"context"
	"fmt"
	"net"
	"sort"
)

// DNSResolver resolves hostnames to IP addresses.
type DNSResolver interface {
	ResolveIPs(ctx context.Context, hostname string) ([]string, error)
}

// Resolver implements DNSResolver using net.DefaultResolver.
type Resolver struct{}

// NewResolver creates a Resolver that uses the system DNS resolver.
func NewResolver() *Resolver {
	return &Resolver{}
}

// ResolveIPs looks up the given hostname and returns all associated IP addresses,
// sorted for deterministic ordering.
func (r *Resolver) ResolveIPs(ctx context.Context, hostname string) ([]string, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, hostname)
	if err != nil {
		return nil, fmt.Errorf("resolving %q: %w", hostname, err)
	}
	sort.Strings(addrs)
	return addrs, nil
}
