// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// Config holds Redis connection parameters.
type Config struct {
	Endpoint string
	Port     string
}

// Client wraps a go-redis client with lifecycle management.
type Client struct {
	rdb *redis.Client
}

// New creates a Redis client. Returns an error if Endpoint is empty.
func New(cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("redis endpoint is required")
	}
	port := cfg.Port
	if port == "" {
		port = "6379"
	}
	rdb := redis.NewClient(&redis.Options{
		Addr: cfg.Endpoint + ":" + port,
	})
	return &Client{rdb: rdb}, nil
}

// Ping checks the Redis connection.
func (c *Client) Ping(ctx context.Context) error {
	return c.rdb.Ping(ctx).Err()
}

// Underlying returns the raw go-redis client for use by packages that
// need direct Redis command access (jobs store, reaper).
func (c *Client) Underlying() *redis.Client {
	return c.rdb
}

// Close closes the Redis connection.
func (c *Client) Close() error {
	return c.rdb.Close()
}
