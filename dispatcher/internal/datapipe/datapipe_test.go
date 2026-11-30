// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package datapipe

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNilPipelineDoesNotPanic(t *testing.T) {
	// Empty config => New returns nil.
	p := New(Config{}, testLogger())
	if p != nil {
		t.Fatal("expected nil pipeline for empty config")
	}
}

func TestPipelineCreatedWhenImagesOnly(t *testing.T) {
	// ImagesBucket set but AWS config will fail in test (no creds) —
	// pipeline should still be created, just with nil s3Client.
	p := New(Config{ImagesBucket: "test-bucket"}, testLogger())
	if p == nil {
		t.Fatal("expected non-nil pipeline when images bucket set")
	}
}

func TestBufferOverflowDropsWithoutBlocking(t *testing.T) {
	p := New(Config{
		ImagesBucket: "test-bucket",
		BufferSize:   2,
		Workers:      0, // No workers — nothing drains.
	}, testLogger())
	if p == nil {
		t.Fatal("expected non-nil pipeline")
	}

	// Fill the buffer.
	p.Emit(CompletionRecord{PromptID: "1"})
	p.Emit(CompletionRecord{PromptID: "2"})

	// This should not block — it should be dropped.
	done := make(chan struct{})
	go func() {
		p.Emit(CompletionRecord{PromptID: "3-dropped"})
		close(done)
	}()

	select {
	case <-done:
		// Good — Emit returned without blocking.
	case <-time.After(1 * time.Second):
		t.Fatal("Emit blocked on full buffer")
	}
}

func TestS3KeyFormat(t *testing.T) {
	prefix := S3KeyPrefix("text-to-image", "abc-123")
	now := time.Now().UTC()
	expected := fmt.Sprintf("comfyui/text-to-image/%d/%02d/%02d/abc-123/",
		now.Year(), now.Month(), now.Day())
	if prefix != expected {
		t.Errorf("expected prefix %q, got %q", expected, prefix)
	}
}

// mockEmitter records emitted records for testing.
type mockEmitter struct {
	mu      sync.Mutex
	records []CompletionRecord
}

func (m *mockEmitter) Emit(rec CompletionRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, rec)
}

func (m *mockEmitter) Records() []CompletionRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]CompletionRecord{}, m.records...)
}

// MockEmitter returns a new mock Emitter for use in handler tests.
func MockEmitter() *mockEmitter {
	return &mockEmitter{}
}
