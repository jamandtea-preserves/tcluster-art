// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// DefaultDebounceDuration is the default debounce window for filesystem events.
const DefaultDebounceDuration = 500 * time.Millisecond

// Watcher watches filesystem paths for changes and calls onChange.
// Changes are debounced -- rapid successive events (like ConfigMap symlink rotation)
// are coalesced into a single callback.
type Watcher struct {
	fsWatcher *fsnotify.Watcher
	onChange  func()
	debounce  time.Duration
	logger    *slog.Logger
}

// NewWatcher creates a watcher for the given paths.
// The onChange callback is debounced (default 500ms).
//
// For files, the parent directory is watched instead, because Kubernetes
// ConfigMap mounts use symlink rotation: the ..data symlink is swapped
// atomically, which triggers CREATE events on the parent directory rather
// than WRITE events on the file itself.
func NewWatcher(paths []string, onChange func(), logger *slog.Logger) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	// Deduplicate directories to watch.
	dirs := make(map[string]struct{})
	for _, p := range paths {
		absPath, err := filepath.Abs(p)
		if err != nil {
			fsw.Close()
			return nil, err
		}

		info, err := os.Stat(absPath)
		if err != nil {
			// If the path doesn't exist yet, watch its parent directory.
			dir := filepath.Dir(absPath)
			dirs[dir] = struct{}{}
			logger.Info("path does not exist, watching parent directory",
				slog.String("path", absPath),
				slog.String("dir", dir),
			)
			continue
		}

		if info.IsDir() {
			dirs[absPath] = struct{}{}
		} else {
			dirs[filepath.Dir(absPath)] = struct{}{}
		}
	}

	for dir := range dirs {
		if err := fsw.Add(dir); err != nil {
			fsw.Close()
			return nil, err
		}
		logger.Info("watching directory", slog.String("dir", dir))
	}

	return &Watcher{
		fsWatcher: fsw,
		onChange:  onChange,
		debounce:  DefaultDebounceDuration,
		logger:    logger,
	}, nil
}

// SetDebounceDuration overrides the debounce window. Intended for testing.
func (w *Watcher) SetDebounceDuration(d time.Duration) {
	w.debounce = d
}

// Start begins watching in a goroutine. Blocks until ctx is cancelled.
func (w *Watcher) Start(ctx context.Context) {
	var timer *time.Timer

	resetTimer := func() {
		if timer == nil {
			timer = time.AfterFunc(w.debounce, w.onChange)
		} else {
			timer.Reset(w.debounce)
		}
	}

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			w.logger.Info("watcher stopped", slog.String("reason", "context cancelled"))
			return

		case event, ok := <-w.fsWatcher.Events:
			if !ok {
				w.logger.Info("watcher events channel closed")
				return
			}
			w.logger.Debug("fs event",
				slog.String("name", event.Name),
				slog.String("op", event.Op.String()),
			)
			resetTimer()

		case err, ok := <-w.fsWatcher.Errors:
			if !ok {
				w.logger.Info("watcher errors channel closed")
				return
			}
			w.logger.Error("watcher error", slog.Any("error", err))
		}
	}
}

// Close stops the watcher and releases resources.
func (w *Watcher) Close() error {
	return w.fsWatcher.Close()
}
