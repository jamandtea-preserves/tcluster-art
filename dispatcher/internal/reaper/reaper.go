// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package reaper

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
)

// Redis key and timing constants for the leader-locked deadline reaper.
const (
	leaderKey     = "dispatcher:reaper:leader"
	leaderTTL     = 30 * time.Second
	refreshPeriod = 10 * time.Second
	tickInterval  = 15 * time.Second

	// XAUTOCLAIM backstop constants.
	eventsStream        = "jobs:events"
	eventsConsumerGroup = "dispatcher"
	autoclaimMinIdle    = 60 * time.Second
)

// Config holds the dependencies required to create a Reaper.
type Config struct {
	RedisClient *redis.Client
	Store       *jobs.Store
	InstanceID  string
	Logger      *slog.Logger
}

// Reaper implements the leader-locked deadline reaper from design doc 010.
// Exactly one dispatcher instance acquires the leader lock and periodically
// transitions expired jobs to the timeout status.
type Reaper struct {
	rdb        *redis.Client
	store      *jobs.Store
	instanceID string
	log        *slog.Logger
}

// New returns a Reaper wired to the given Config.
func New(cfg Config) *Reaper {
	return &Reaper{
		rdb:        cfg.RedisClient,
		store:      cfg.Store,
		instanceID: cfg.InstanceID,
		log:        cfg.Logger,
	}
}

// Start runs the reaper loop. It blocks until ctx is cancelled.
func (r *Reaper) Start(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.log.Info("reaper: context cancelled, stopping")
			return
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

// tick runs one iteration of the reaper loop.
func (r *Reaper) tick(ctx context.Context) {
	isLeader, err := r.tryAcquireOrRefresh(ctx)
	if err != nil {
		r.log.Error("reaper: leader lock error", "error", err)
		return
	}
	if !isLeader {
		metrics.ReaperRunsTotal.WithLabelValues("not_leader").Inc()
		return
	}

	// We are the leader — reap expired jobs.
	r.reap(ctx)

	// XAUTOCLAIM backstop: reclaim stale pending messages.
	r.autoclaimBackstop(ctx)

	metrics.ReaperRunsTotal.WithLabelValues("led").Inc()
}

// tryAcquireOrRefresh attempts to acquire the leader lock via SET NX, or
// refreshes the TTL if this instance already holds it. Returns true if
// this instance is the leader after the call.
func (r *Reaper) tryAcquireOrRefresh(ctx context.Context) (bool, error) {
	// Attempt to acquire.
	ok, err := r.rdb.SetNX(ctx, leaderKey, r.instanceID, leaderTTL).Result()
	if err != nil {
		return false, err
	}
	if ok {
		// We just acquired the lock.
		return true, nil
	}

	// Lock exists — check if we own it.
	holder, err := r.rdb.Get(ctx, leaderKey).Result()
	if err != nil {
		return false, err
	}
	if holder != r.instanceID {
		return false, nil
	}

	// We own it — refresh TTL.
	if err := r.rdb.Expire(ctx, leaderKey, leaderTTL).Err(); err != nil {
		return false, err
	}
	return true, nil
}

// reap fetches all expired active jobs and transitions them to timeout.
func (r *Reaper) reap(ctx context.Context) {
	expired, err := r.store.ActiveExpired(ctx, time.Now())
	if err != nil {
		r.log.Error("reaper: ActiveExpired failed", "error", err)
		return
	}

	for _, jobID := range expired {
		r.timeoutJob(ctx, jobID)
	}
}

// timeoutJob transitions a single expired job to StatusTimeout.
func (r *Reaper) timeoutJob(ctx context.Context, jobID string) {
	job, err := r.store.Get(ctx, jobID)
	if err != nil {
		r.log.Error("reaper: Get failed", "job_id", jobID, "error", err)
		return
	}

	if jobs.IsTerminal(job.Status) {
		r.log.Info("reaper: job already terminal, skipping",
			"job_id", jobID,
			"status", string(job.Status),
		)
		return
	}

	jobErr := jobs.JobError{
		Kind:      "timeout",
		Stage:     string(job.Status),
		Message:   "deadline exceeded",
		Retryable: false,
	}
	errorJSON, err := json.Marshal(jobErr)
	if err != nil {
		r.log.Error("reaper: marshal error JSON", "job_id", jobID, "error", err)
		return
	}

	err = r.store.Transition(ctx, jobID, job.Status, jobs.StatusTimeout, map[string]string{
		"error_json": string(errorJSON),
	})
	if err != nil {
		r.log.Error("reaper: Transition failed",
			"job_id", jobID,
			"from", string(job.Status),
			"error", err,
		)
		return
	}

	// Emit job lifecycle metrics that mirror the worker's terminal path.
	metrics.JobsActive.WithLabelValues(job.Workflow).Dec()
	metrics.JobsTotal.WithLabelValues(job.Workflow, "timeout").Inc()
	duration := time.Since(job.CreatedAt).Seconds()
	metrics.JobDurationSeconds.WithLabelValues(job.Workflow, "timeout").Observe(duration)

	metrics.ReaperJobsTimedOutTotal.Inc()
	r.log.Info("reaper: timed out job",
		"job_id", jobID,
		"from", string(job.Status),
		"workflow", job.Workflow,
	)
}

// autoclaimBackstop runs XAUTOCLAIM on the events stream to reclaim
// messages that have been pending for longer than autoclaimMinIdle.
// This is defensive — the primary consumer should ack promptly, but
// the reaper cleans up stragglers as a backstop.
func (r *Reaper) autoclaimBackstop(ctx context.Context) {
	// XAUTOCLAIM returns messages idle longer than the threshold and
	// transfers ownership to this consumer. We use "0-0" as the start
	// ID to scan from the beginning of the PEL.
	_, _, err := r.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   eventsStream,
		Group:    eventsConsumerGroup,
		Consumer: r.instanceID,
		MinIdle:  autoclaimMinIdle,
		Start:    "0-0",
	}).Result()
	if err != nil {
		// The consumer group may not exist yet. Log at debug level to avoid noise.
		r.log.Debug("reaper: XAUTOCLAIM backstop failed", "error", err)
	}
}
