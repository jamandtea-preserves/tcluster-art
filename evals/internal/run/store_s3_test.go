// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package run_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/run"
)

// fakeS3 implements run.S3API in memory for tests.
type fakeS3 struct {
	// objects[bucket/key] = body bytes
	objects map[string][]byte
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: make(map[string][]byte)}
}

func (f *fakeS3) key(bucket, key string) string { return bucket + "/" + key }

func (f *fakeS3) PutObject(ctx context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, _ := io.ReadAll(in.Body)
	f.objects[f.key(aws.ToString(in.Bucket), aws.ToString(in.Key))] = data
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	data, ok := f.objects[f.key(aws.ToString(in.Bucket), aws.ToString(in.Key))]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

func (f *fakeS3) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	bucket := aws.ToString(in.Bucket)
	prefix := aws.ToString(in.Prefix)
	delim := aws.ToString(in.Delimiter)

	// Collect matching keys; if a delimiter is set, derive
	// CommonPrefixes one-level deep.
	commonSet := make(map[string]struct{})
	var contents []s3types.Object
	for k := range f.objects {
		if !strings.HasPrefix(k, bucket+"/") {
			continue
		}
		rel := strings.TrimPrefix(k, bucket+"/")
		if !strings.HasPrefix(rel, prefix) {
			continue
		}
		rest := strings.TrimPrefix(rel, prefix)
		if delim != "" {
			if i := strings.Index(rest, delim); i >= 0 {
				commonSet[prefix+rest[:i+len(delim)]] = struct{}{}
				continue
			}
		}
		contents = append(contents, s3types.Object{Key: aws.String(rel)})
	}
	var common []s3types.CommonPrefix
	for p := range commonSet {
		pc := p
		common = append(common, s3types.CommonPrefix{Prefix: &pc})
	}
	falseVal := false
	return &s3.ListObjectsV2Output{
		CommonPrefixes: common,
		Contents:       contents,
		IsTruncated:    &falseVal,
	}, nil
}

// --- tests ---

func TestS3StoreWriteReadRun(t *testing.T) {
	fake := newFakeS3()
	store, err := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}

	r := &run.Run{
		ID:             "r1",
		SweepName:      "smoke",
		EvalSetID:      "set-1",
		EvalSetVersion: 1,
	}
	if err := store.CreateRun(r); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	got, err := store.ReadRun("r1")
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if got.ID != "r1" || got.SweepName != "smoke" {
		t.Errorf("round-trip mismatch: %+v", got)
	}
}

func TestS3StoreWriteCellAndListCells(t *testing.T) {
	fake := newFakeS3()
	store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")

	cells := []*run.Cell{
		{ID: "aaa", RunID: "r1", EntryID: "e1", ProviderLabel: "p1", Status: run.CellCompleted},
		{ID: "bbb", RunID: "r1", EntryID: "e2", ProviderLabel: "p1", Status: run.CellCompleted},
	}
	for _, c := range cells {
		if err := store.WriteCell("r1", c, []byte("fake-png-"+c.ID)); err != nil {
			t.Fatalf("WriteCell %s: %v", c.ID, err)
		}
	}

	listed, err := store.ListCells("r1")
	if err != nil {
		t.Fatalf("ListCells: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("want 2 cells, got %d", len(listed))
	}

	// Output bytes round-trip.
	got, err := store.ReadCellOutput("r1", "aaa")
	if err != nil {
		t.Fatalf("ReadCellOutput: %v", err)
	}
	if string(got) != "fake-png-aaa" {
		t.Errorf("output bytes mismatch: %q", got)
	}
}

func TestS3URIForCellOutput(t *testing.T) {
	fake := newFakeS3()
	store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs")
	uri := store.S3URIForCellOutput("r1", "cid")
	want := "s3://bkt/runs/r1/cells/cid/output.png"
	if uri != want {
		t.Errorf("uri = %q, want %q", uri, want)
	}
}

func TestS3StoreRootAndRunDir(t *testing.T) {
	fake := newFakeS3()
	store, _ := run.NewS3Store(context.Background(), fake, "s3://bkt/runs/")
	if got := store.Root(); got != "s3://bkt/runs" {
		t.Errorf("Root = %q, want s3://bkt/runs", got)
	}
	if got := store.RunDir("r1"); got != "s3://bkt/runs/r1" {
		t.Errorf("RunDir = %q, want s3://bkt/runs/r1", got)
	}
}

func TestS3StoreRejectsNonS3URI(t *testing.T) {
	fake := newFakeS3()
	_, err := run.NewS3Store(context.Background(), fake, "file:///tmp/runs")
	if err == nil {
		t.Error("expected error for non-s3:// URI")
	}
}
