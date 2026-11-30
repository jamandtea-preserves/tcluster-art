// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"net/http"
	"strconv"
	"time"
)

// StatusWriter wraps http.ResponseWriter to capture the status code.
type StatusWriter struct {
	http.ResponseWriter
	Status  int
	written bool
}

// WriteHeader captures the status code and delegates to the underlying ResponseWriter.
func (w *StatusWriter) WriteHeader(code int) {
	if !w.written {
		w.Status = code
		w.written = true
	}
	w.ResponseWriter.WriteHeader(code)
}

// NewStatusWriter creates a StatusWriter with default 200 status.
func NewStatusWriter(w http.ResponseWriter) *StatusWriter {
	return &StatusWriter{ResponseWriter: w, Status: http.StatusOK}
}

// RecordRequest records metrics for a completed request.
func RecordRequest(pool, workflow, method string, status int, duration time.Duration) {
	RequestsTotal.WithLabelValues(pool, workflow, method, strconv.Itoa(status)).Inc()
	if workflow != "" {
		RequestDuration.WithLabelValues(pool, workflow).Observe(duration.Seconds())
	}
}

// RecordBackendError increments the backend error counter for the given pool and stage.
func RecordBackendError(pool, stage string) {
	BackendErrors.WithLabelValues(pool, stage).Inc()
}
