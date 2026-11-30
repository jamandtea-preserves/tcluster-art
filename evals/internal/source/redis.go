// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultEventsStream is the Redis stream the dispatcher appends job
// events to (XADD jobs:events MAXLEN ~ 100000).
const DefaultEventsStream = "jobs:events"

// redisPageSize is the XRANGE COUNT per round trip.
const redisPageSize = 1000

// redisEndSlack widens the stream read past the window end. Stream IDs
// carry the XADD time, which trails the envelope timestamp slightly;
// the envelope timestamp still decides what is in the window.
const redisEndSlack = time.Minute

// isRedisLocation reports whether an events location is a Redis URL.
func isRedisLocation(loc string) bool {
	return strings.HasPrefix(loc, "redis://") || strings.HasPrefix(loc, "rediss://")
}

// redisTarget is a parsed redis:// or rediss:// events location.
type redisTarget struct {
	opts   *redis.Options
	stream string
}

// parseRedisLocation parses
// redis[s]://[user:pass@]host:port[/db][?stream=jobs:events].
// The stream parameter is removed before the remaining URL is handed to
// go-redis, so its other options (dial_timeout and so on) still work.
// REDIS_PASSWORD supplies the password when the URL has none.
func parseRedisLocation(loc string) (*redisTarget, error) {
	u, err := url.Parse(loc)
	if err != nil {
		return nil, fmt.Errorf("parse redis location: %w", err)
	}
	q := u.Query()
	stream := q.Get("stream")
	if stream == "" {
		stream = DefaultEventsStream
	}
	q.Del("stream")
	u.RawQuery = q.Encode()
	opts, err := redis.ParseURL(u.String())
	if err != nil {
		return nil, fmt.Errorf("parse redis location %s: %w", RedactLocation(loc), err)
	}
	if opts.Password == "" {
		opts.Password = os.Getenv("REDIS_PASSWORD")
	}
	return &redisTarget{opts: opts, stream: stream}, nil
}

// RedactLocation hides any password in a URL-shaped location so it is
// safe to log or store on the eval set.
func RedactLocation(loc string) string {
	if !strings.Contains(loc, "://") {
		return loc
	}
	u, err := url.Parse(loc)
	if err != nil {
		return loc
	}
	return u.Redacted()
}

// readRedisEvents pages through the stream with XRANGE between the
// window's stream IDs and parses each entry's "data" field as an event
// envelope. The caller applies the timestamp window and source filter.
func (d *DispatcherEvents) readRedisEvents(ctx context.Context) ([]eventEnvelope, error) {
	target, err := parseRedisLocation(d.cfg.Location)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(target.opts)
	defer rdb.Close()

	start := fmt.Sprintf("%d-0", d.cfg.From.UnixMilli())
	// An end ID without a sequence covers every sequence in that
	// millisecond, so this end is inclusive of the whole last ms.
	end := strconv.FormatInt(d.cfg.To.Add(redisEndSlack).UnixMilli()-1, 10)

	var events []eventEnvelope
	pages, skipped := 0, 0
	for {
		msgs, err := rdb.XRangeN(ctx, target.stream, start, end, redisPageSize).Result()
		if err != nil {
			return nil, fmt.Errorf("xrange %s on %s: %w", target.stream, RedactLocation(d.cfg.Location), err)
		}
		pages++
		for _, m := range msgs {
			raw, ok := m.Values["data"].(string)
			if !ok {
				skipped++
				continue
			}
			var e eventEnvelope
			if err := json.Unmarshal([]byte(raw), &e); err != nil {
				skipped++
				continue
			}
			if e.Source == EventSourceName {
				events = append(events, e)
			}
		}
		if len(msgs) < redisPageSize {
			break
		}
		next, err := nextStreamID(msgs[len(msgs)-1].ID)
		if err != nil {
			return nil, err
		}
		start = next
	}
	d.logger.Info("redis stream read", "stream", target.stream, "pages", pages, "events", len(events), "skipped", skipped)
	return events, nil
}

// nextStreamID returns the smallest stream ID after id. Computing it
// keeps paging working on Redis versions without exclusive "(" ranges.
func nextStreamID(id string) (string, error) {
	msPart, seqPart, ok := strings.Cut(id, "-")
	if !ok {
		return "", fmt.Errorf("malformed stream id %q", id)
	}
	ms, err := strconv.ParseUint(msPart, 10, 64)
	if err != nil {
		return "", fmt.Errorf("malformed stream id %q: %w", id, err)
	}
	seq, err := strconv.ParseUint(seqPart, 10, 64)
	if err != nil {
		return "", fmt.Errorf("malformed stream id %q: %w", id, err)
	}
	if seq == math.MaxUint64 {
		return fmt.Sprintf("%d-0", ms+1), nil
	}
	return fmt.Sprintf("%d-%d", ms, seq+1), nil
}
