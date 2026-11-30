// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func TestWatcher_FileWrite(t *testing.T) {
	tmpDir := t.TempDir()

	var called atomic.Int32
	onChange := func() {
		called.Add(1)
	}

	w, err := NewWatcher([]string{tmpDir}, onChange, testLogger())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()
	w.SetDebounceDuration(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)

	// Write a new file into the watched directory.
	if err := os.WriteFile(filepath.Join(tmpDir, "test.yaml"), []byte("hello"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Wait for debounce to fire.
	time.Sleep(200 * time.Millisecond)

	if c := called.Load(); c < 1 {
		t.Errorf("expected callback to be called at least once, got %d", c)
	}
}

func TestWatcher_FileModify(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "config.yaml")

	// Create the file first.
	if err := os.WriteFile(testFile, []byte("v1"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var called atomic.Int32
	onChange := func() {
		called.Add(1)
	}

	// Watch the file path (watcher should watch the parent dir).
	w, err := NewWatcher([]string{testFile}, onChange, testLogger())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()
	w.SetDebounceDuration(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)

	// Wait a moment for the watcher to start consuming events.
	time.Sleep(50 * time.Millisecond)

	// Modify the file.
	if err := os.WriteFile(testFile, []byte("v2"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	time.Sleep(200 * time.Millisecond)

	if c := called.Load(); c < 1 {
		t.Errorf("expected callback to be called at least once after modify, got %d", c)
	}
}

func TestWatcher_DebounceCoalesces(t *testing.T) {
	tmpDir := t.TempDir()

	var called atomic.Int32
	onChange := func() {
		called.Add(1)
	}

	w, err := NewWatcher([]string{tmpDir}, onChange, testLogger())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()
	w.SetDebounceDuration(100 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)

	// Rapid-fire writes: 10 writes in quick succession.
	for i := 0; i < 10; i++ {
		name := filepath.Join(tmpDir, "file.txt")
		if err := os.WriteFile(name, []byte("data"), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for debounce to settle.
	time.Sleep(300 * time.Millisecond)

	c := called.Load()
	// With 100ms debounce and 10 writes over ~100ms, we expect 1-2 callbacks,
	// certainly not 10.
	if c > 3 {
		t.Errorf("debounce failed: expected at most 3 callbacks, got %d", c)
	}
	if c < 1 {
		t.Errorf("expected at least 1 callback, got %d", c)
	}
}

func TestWatcher_ContextCancellation(t *testing.T) {
	tmpDir := t.TempDir()

	onChange := func() {}

	w, err := NewWatcher([]string{tmpDir}, onChange, testLogger())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()
	w.SetDebounceDuration(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Start(ctx)
		close(done)
	}()

	// Cancel the context.
	cancel()

	// Start should return promptly.
	select {
	case <-done:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after context cancellation")
	}
}

func TestWatcher_NonexistentPathWatchesParent(t *testing.T) {
	tmpDir := t.TempDir()
	nonexistent := filepath.Join(tmpDir, "does-not-exist.yaml")

	var called atomic.Int32
	onChange := func() {
		called.Add(1)
	}

	w, err := NewWatcher([]string{nonexistent}, onChange, testLogger())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	defer w.Close()
	w.SetDebounceDuration(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)

	// Create the nonexistent file -- since we watch the parent, we should detect it.
	if err := os.WriteFile(nonexistent, []byte("created"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	time.Sleep(200 * time.Millisecond)

	if c := called.Load(); c < 1 {
		t.Errorf("expected callback for newly created file, got %d calls", c)
	}
}
