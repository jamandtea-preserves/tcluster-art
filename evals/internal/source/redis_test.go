// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package source_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/source"
	"github.com/jamandtea-preserves/tcluster-art/evals/internal/store"
)

// seedStream writes the NDJSON fixture into a Redis stream the way the
// dispatcher does (XADD job_id=... event_type=... data=<envelope>),
// using each event's timestamp as its stream ID. filler events from
// another source go in first so the reader has to page.
func seedStream(t *testing.T, mr *miniredis.Miniredis, stream string, filler int) {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "testdata", "events", "2026", "01", "14", "events-0001.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var lastMS int64
	seq := 0
	add := func(ms int64, values ...string) {
		if ms <= lastMS {
			ms = lastMS
			seq++
		} else {
			seq = 0
		}
		lastMS = ms
		if _, err := mr.XAdd(stream, fmt.Sprintf("%d-%d", ms, seq), values); err != nil {
			t.Fatalf("xadd: %v", err)
		}
	}

	fillerMS := time.Date(2026, 1, 14, 9, 0, 0, 0, time.UTC).UnixMilli()
	for i := range filler {
		env := fmt.Sprintf(`{"source":"some-other-service","timestamp":"2026-01-14T09:00:00Z","event_type":"comfyui/job_completed","job_id":"filler-%d","data":{}}`, i)
		add(fillerMS, "job_id", fmt.Sprintf("filler-%d", i), "event_type", "comfyui/job_completed", "data", env)
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var head struct {
			Timestamp string `json:"timestamp"`
			JobID     string `json:"job_id"`
			EventType string `json:"event_type"`
		}
		ms := lastMS
		if json.Unmarshal([]byte(line), &head) == nil {
			if ts, err := time.Parse(time.RFC3339Nano, head.Timestamp); err == nil {
				ms = ts.UnixMilli()
			}
		}
		add(ms, "job_id", head.JobID, "event_type", head.EventType, "data", line)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	// An entry without a data field is skipped, not fatal.
	add(lastMS, "job_id", "no-data")
}

func harvestConfig(location string) source.EventsConfig {
	return source.EventsConfig{
		Location: location,
		BlobsDir: filepath.Join("..", "..", "testdata", "blobs"),
		From:     time.Date(2026, 1, 14, 0, 0, 0, 0, time.UTC),
		To:       time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		SetID:    "harvest-test",
		Fields: map[string]source.FieldMap{
			"text-to-image": {Prompt: "6.text", Width: "5.width", Height: "5.height", Seed: "3.seed"},
			"*":             {Prompt: "6.text"},
		},
	}
}

// comparable strips what legitimately differs between two harvests of
// the same events: the source location and the creation time.
func comparable(m *store.MemSet) *store.MemSet {
	set := *m.Set
	set.Source.URI = ""
	set.CreatedAt = time.Time{}
	out := &store.MemSet{Set: &set, References: m.References, Inputs: m.Inputs}
	for _, e := range m.Entries {
		e.Source.URI = ""
		out.Entries = append(out.Entries, e)
	}
	return out
}

func TestDispatcherEventsRedisMatchesLocal(t *testing.T) {
	local, err := source.NewDispatcherEvents(harvestConfig(filepath.Join("..", "..", "testdata", "events")), nil, nil).Load(context.Background())
	if err != nil {
		t.Fatalf("local Load: %v", err)
	}

	mr := miniredis.RunT(t)
	mr.RequireAuth("s3cret")
	seedStream(t, mr, "dispatcher:events", 2500)
	t.Setenv("REDIS_PASSWORD", "s3cret")

	cfg := harvestConfig("redis://" + mr.Addr() + "/0?stream=dispatcher:events")
	fromRedis, err := source.NewDispatcherEvents(cfg, nil, nil).Load(context.Background())
	if err != nil {
		t.Fatalf("redis Load: %v", err)
	}
	if len(fromRedis.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(fromRedis.Entries))
	}
	if got, want := comparable(fromRedis), comparable(local); !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got.Entries, "", "  ")
		wj, _ := json.MarshalIndent(want.Entries, "", "  ")
		t.Errorf("redis harvest differs from local harvest\nredis: %s\nlocal: %s", gj, wj)
	}
	if fromRedis.Set.Source.URI != cfg.Location {
		t.Errorf("set source uri = %q", fromRedis.Set.Source.URI)
	}
}

func TestDispatcherEventsRedisDefaultsAndErrors(t *testing.T) {
	mr := miniredis.RunT(t)
	seedStream(t, mr, source.DefaultEventsStream, 0)

	// Default stream name, password in the URL (redacted on the set).
	mr.RequireUserAuth("evals", "pw")
	loc := "redis://evals:pw@" + mr.Addr()
	mem, err := source.NewDispatcherEvents(harvestConfig(loc), nil, nil).Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(mem.Entries) != 2 {
		t.Errorf("entries = %d, want 2", len(mem.Entries))
	}
	if strings.Contains(mem.Set.Source.URI, "pw") || strings.Contains(mem.Entries[0].Source.URI, "pw") {
		t.Errorf("password leaked into source uri: %q", mem.Set.Source.URI)
	}

	// A window with no events in the stream.
	empty := harvestConfig(loc)
	empty.From = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	empty.To = time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	if _, err := source.NewDispatcherEvents(empty, nil, nil).Load(context.Background()); err == nil {
		t.Error("empty window should error")
	}

	// Wrong password.
	bad := harvestConfig("redis://evals:wrong@" + mr.Addr())
	if _, err := source.NewDispatcherEvents(bad, nil, nil).Load(context.Background()); err == nil {
		t.Error("bad password should error")
	}

	// Unknown go-redis options are still rejected.
	opt := harvestConfig("redis://" + mr.Addr() + "?stream=x&bogus=1")
	if _, err := source.NewDispatcherEvents(opt, nil, nil).Load(context.Background()); err == nil {
		t.Error("unknown URL option should error")
	}
}

func TestRedactLocation(t *testing.T) {
	cases := map[string]string{
		"redis://u:secret@host:6379/0?stream=s": "redis://u:xxxxx@host:6379/0?stream=s",
		"rediss://:secret@host:6380":            "rediss://:xxxxx@host:6380",
		"redis://host:6379":                     "redis://host:6379",
		"s3://bucket/prefix":                    "s3://bucket/prefix",
		"./local/dir":                           "./local/dir",
	}
	for in, want := range cases {
		if got := source.RedactLocation(in); got != want {
			t.Errorf("RedactLocation(%q) = %q, want %q", in, got, want)
		}
	}
}
