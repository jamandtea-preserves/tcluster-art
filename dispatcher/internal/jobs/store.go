// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrNotFound is returned when a job ID does not exist in the store.
var ErrNotFound = errors.New("job not found")

// ErrIdempotencyReplay is returned when a Create call carries an
// idempotency key that was already used with identical inputs.
// The caller should treat this as a successful no-op and return
// the existing job.
type ErrIdempotencyReplay struct {
	ExistingJobID string
}

func (e ErrIdempotencyReplay) Error() string {
	return fmt.Sprintf("idempotency replay: job %s already exists with identical inputs", e.ExistingJobID)
}

// ErrIdempotencyConflict is returned when a Create call carries an
// idempotency key that was already used with *different* inputs.
type ErrIdempotencyConflict struct{}

func (e ErrIdempotencyConflict) Error() string {
	return "idempotency conflict: same key used with different inputs"
}

// Redis key patterns.
const (
	jobKeyPrefix         = "jobs:"
	activeSetKey         = "jobs:active"
	idempotencyKeyPrefix = "jobs:idempotency:"
	eventsStreamKey      = "jobs:events"
	eventsStreamMaxLen   = 100000
)

// transitionScript is the Lua script that atomically checks the current
// status before applying a transition. It returns 1 on success and 0 if
// the current status does not match the expected "from" value.
var transitionScript = redis.NewScript(`
local status = redis.call('HGET', KEYS[1], 'status')
if status ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'status', ARGV[2], unpack(ARGV, 3))
return 1
`)

// Store is a Redis-backed implementation of the job CRUD operations
// described in design doc 010.
type Store struct {
	rdb *redis.Client
}

// NewStore returns a Store backed by the given Redis client.
func NewStore(rdb *redis.Client) *Store {
	return &Store{rdb: rdb}
}

// ---------------------------------------------------------------------------
// Create
// ---------------------------------------------------------------------------

// Create persists a new Job record.
//
// If job.IdempotencyKey is non-empty the method first attempts to claim
// the idempotency slot. On replay (same key, same inputs SHA) it returns
// ErrIdempotencyReplay. On conflict (same key, different inputs) it
// returns ErrIdempotencyConflict.
func (s *Store) Create(ctx context.Context, job *Job) error {
	// --- idempotency guard ---
	if job.IdempotencyKey != "" {
		inputsSHA := fmt.Sprintf("%x", sha256.Sum256(job.InputsJSON))
		idemKey := idempotencyKeyPrefix + job.IdempotencyKey
		idemValue := job.ID + ":" + inputsSHA

		ok, err := s.rdb.SetNX(ctx, idemKey, idemValue, 86400*time.Second).Result()
		if err != nil {
			return fmt.Errorf("idempotency SET NX: %w", err)
		}
		if !ok {
			// Key already exists — check whether this is a replay or conflict.
			existing, err := s.rdb.Get(ctx, idemKey).Result()
			if err != nil {
				return fmt.Errorf("idempotency GET: %w", err)
			}
			// existing format: "{jobID}:{sha256}"
			// Find the last colon that separates the 64-char hex SHA.
			if len(existing) < 65 {
				return fmt.Errorf("idempotency key has unexpected value: %s", existing)
			}
			sep := len(existing) - 65 // 1 colon + 64 hex chars
			existingJobID := existing[:sep]
			existingSHA := existing[sep+1:]
			if existingSHA == inputsSHA {
				return ErrIdempotencyReplay{ExistingJobID: existingJobID}
			}
			return ErrIdempotencyConflict{}
		}
	}

	// --- build flat field map for HSET ---
	fields := map[string]interface{}{
		"job_id":          job.ID,
		"workflow":        job.Workflow,
		"workflow_sha256": job.WorkflowSHA256,
		"status":          string(job.Status),
		"created_at":      job.CreatedAt.Format(time.RFC3339),
		"deadline":        job.DeadlineAt.Format(time.RFC3339),
	}

	if job.PoolName != "" {
		fields["pool_name"] = job.PoolName
	}
	if job.PodIP != "" {
		fields["pod_ip"] = job.PodIP
	}
	if job.ComfyUIPromptID != "" {
		fields["comfyui_prompt_id"] = job.ComfyUIPromptID
	}
	if len(job.InputsJSON) > 0 {
		fields["inputs"] = string(job.InputsJSON)
	}
	if len(job.LabelsJSON) > 0 {
		fields["labels"] = string(job.LabelsJSON)
	}
	if job.IdempotencyKey != "" {
		fields["idempotency_key"] = job.IdempotencyKey
	}
	if job.StartedAt != nil {
		fields["started_at"] = job.StartedAt.Format(time.RFC3339)
	}
	if job.CompletedAt != nil {
		fields["completed_at"] = job.CompletedAt.Format(time.RFC3339)
	}
	if job.EffectiveSeed != nil {
		fields["effective_seed"] = strconv.FormatInt(*job.EffectiveSeed, 10)
	}
	if job.Error != nil {
		errBytes, err := json.Marshal(job.Error)
		if err != nil {
			return fmt.Errorf("marshal job error: %w", err)
		}
		fields["error"] = string(errBytes)
	}
	if len(job.InputArtifacts) > 0 {
		b, err := json.Marshal(job.InputArtifacts)
		if err != nil {
			return fmt.Errorf("marshal input artifacts: %w", err)
		}
		fields["inputs_captured"] = string(b)
	}
	if len(job.OutputArtifacts) > 0 {
		b, err := json.Marshal(job.OutputArtifacts)
		if err != nil {
			return fmt.Errorf("marshal output artifacts: %w", err)
		}
		fields["outputs"] = string(b)
	}
	if len(job.RawComfyUIHistory) > 0 {
		fields["raw_comfyui_history"] = string(job.RawComfyUIHistory)
	}
	if job.DurationMS != 0 {
		fields["duration_ms"] = strconv.FormatInt(job.DurationMS, 10)
	}

	// --- build event envelope ---
	evt := NewEvent(job, EventJobCreated, nil)
	evtFields, err := evt.MarshalForStream()
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	// --- pipeline: HSET + ZADD + XADD ---
	pipe := s.rdb.Pipeline()
	pipe.HSet(ctx, jobKeyPrefix+job.ID, fields)
	pipe.ZAdd(ctx, activeSetKey, redis.Z{
		Score:  float64(job.DeadlineAt.Unix()),
		Member: job.ID,
	})
	pipe.XAdd(ctx, &redis.XAddArgs{
		Stream: eventsStreamKey,
		MaxLen: eventsStreamMaxLen,
		Approx: true,
		Values: evtFields,
	})

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("create pipeline: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Get
// ---------------------------------------------------------------------------

// Get fetches a Job by ID. Returns ErrNotFound if the key does not exist.
func (s *Store) Get(ctx context.Context, jobID string) (*Job, error) {
	vals, err := s.rdb.HGetAll(ctx, jobKeyPrefix+jobID).Result()
	if err != nil {
		return nil, fmt.Errorf("hgetall: %w", err)
	}
	if len(vals) == 0 {
		return nil, ErrNotFound
	}
	return unmarshalJob(vals)
}

// ---------------------------------------------------------------------------
// Transition
// ---------------------------------------------------------------------------

// Transition atomically moves a job from one status to another, applying
// any additional hash field updates in the updates map.
//
// It validates the transition against the state machine before touching
// Redis, and uses a Lua script to guarantee that the current status
// matches `from` at the moment of the write.
//
// If `to` is a terminal status the method also removes the job from the
// active set, sets an EXPIRE TTL, and emits a terminal event.
func (s *Store) Transition(ctx context.Context, jobID string, from, to JobStatus, updates map[string]string) error {
	if !ValidTransition(from, to) {
		return fmt.Errorf("invalid transition: %s -> %s", from, to)
	}

	key := jobKeyPrefix + jobID

	// Build ARGV: [from, to, field1, val1, field2, val2, ...]
	args := []interface{}{string(from), string(to)}
	for k, v := range updates {
		args = append(args, k, v)
	}

	result, err := transitionScript.Run(ctx, s.rdb, []string{key}, args...).Int64()
	if err != nil {
		return fmt.Errorf("transition script: %w", err)
	}
	if result == 0 {
		return fmt.Errorf("transition rejected: current status is not %s", from)
	}

	// For terminal states: remove from active set, set TTL, emit event.
	if IsTerminal(to) {
		pipe := s.rdb.Pipeline()

		pipe.ZRem(ctx, activeSetKey, jobID)

		ttl := TTLForStatus(to)
		if ttl > 0 {
			pipe.Expire(ctx, key, time.Duration(ttl)*time.Second)
		}

		// Build a minimal job for the event envelope. We only need the
		// identifying fields that NewEvent copies.
		job, err := s.Get(ctx, jobID)
		if err != nil {
			return fmt.Errorf("get job for terminal event: %w", err)
		}

		evtType := eventTypeForTerminalStatus(to)
		evt := NewEvent(job, evtType, nil)
		evtFields, err := evt.MarshalForStream()
		if err != nil {
			return fmt.Errorf("marshal terminal event: %w", err)
		}
		pipe.XAdd(ctx, &redis.XAddArgs{
			Stream: eventsStreamKey,
			MaxLen: eventsStreamMaxLen,
			Approx: true,
			Values: evtFields,
		})

		if _, err := pipe.Exec(ctx); err != nil {
			return fmt.Errorf("terminal transition pipeline: %w", err)
		}
	}

	return nil
}

// eventTypeForTerminalStatus maps a terminal JobStatus to its event type string.
func eventTypeForTerminalStatus(status JobStatus) string {
	switch status {
	case StatusCompleted:
		return EventJobCompleted
	case StatusFailed:
		return EventJobFailed
	case StatusTimeout:
		return EventJobTimeout
	case StatusCancelled:
		return EventJobCancelled
	default:
		return "comfyui/unknown"
	}
}

// ---------------------------------------------------------------------------
// AppendEvent
// ---------------------------------------------------------------------------

// AppendEvent publishes an event envelope to the Redis events stream.
func (s *Store) AppendEvent(ctx context.Context, envelope EventEnvelope) error {
	fields, err := envelope.MarshalForStream()
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	return s.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: eventsStreamKey,
		MaxLen: eventsStreamMaxLen,
		Approx: true,
		Values: fields,
	}).Err()
}

// ---------------------------------------------------------------------------
// ActiveExpired
// ---------------------------------------------------------------------------

// ActiveExpired returns the IDs of jobs whose deadline has passed.
func (s *Store) ActiveExpired(ctx context.Context, now time.Time) ([]string, error) {
	return s.rdb.ZRangeByScore(ctx, activeSetKey, &redis.ZRangeBy{
		Min: "0",
		Max: strconv.FormatInt(now.Unix(), 10),
	}).Result()
}

// ---------------------------------------------------------------------------
// GetStatus
// ---------------------------------------------------------------------------

// GetStatus returns just the status field for a job. Returns ErrNotFound
// if the job hash does not exist or has no status field.
func (s *Store) GetStatus(ctx context.Context, jobID string) (JobStatus, error) {
	val, err := s.rdb.HGet(ctx, jobKeyPrefix+jobID, "status").Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("hget status: %w", err)
	}
	return JobStatus(val), nil
}

// ---------------------------------------------------------------------------
// unmarshalJob
// ---------------------------------------------------------------------------

// unmarshalJob converts a flat map of hash fields into a Job struct.
func unmarshalJob(vals map[string]string) (*Job, error) {
	job := &Job{}

	job.ID = vals["job_id"]
	job.Workflow = vals["workflow"]
	job.WorkflowSHA256 = vals["workflow_sha256"]
	job.Status = JobStatus(vals["status"])
	job.PoolName = vals["pool_name"]
	job.PodIP = vals["pod_ip"]
	job.ComfyUIPromptID = vals["comfyui_prompt_id"]
	job.IdempotencyKey = vals["idempotency_key"]

	// Required time fields.
	if v, ok := vals["created_at"]; ok && v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("parse created_at: %w", err)
		}
		job.CreatedAt = t
	}
	if v, ok := vals["deadline"]; ok && v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("parse deadline: %w", err)
		}
		job.DeadlineAt = t
	}

	// Optional time fields.
	if v, ok := vals["started_at"]; ok && v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("parse started_at: %w", err)
		}
		job.StartedAt = &t
	}
	if v, ok := vals["completed_at"]; ok && v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("parse completed_at: %w", err)
		}
		job.CompletedAt = &t
	}

	// JSON fields stored as raw strings.
	if v, ok := vals["inputs"]; ok && v != "" {
		job.InputsJSON = json.RawMessage(v)
	}
	if v, ok := vals["labels"]; ok && v != "" {
		job.LabelsJSON = json.RawMessage(v)
	}
	if v, ok := vals["raw_comfyui_history"]; ok && v != "" {
		job.RawComfyUIHistory = json.RawMessage(v)
	}

	// EffectiveSeed.
	if v, ok := vals["effective_seed"]; ok && v != "" {
		seed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse effective_seed: %w", err)
		}
		job.EffectiveSeed = &seed
	}

	// Error.
	if v, ok := vals["error"]; ok && v != "" {
		var jobErr JobError
		if err := json.Unmarshal([]byte(v), &jobErr); err != nil {
			return nil, fmt.Errorf("unmarshal job error: %w", err)
		}
		job.Error = &jobErr
	}

	// Artifact slices.
	if v, ok := vals["inputs_captured"]; ok && v != "" {
		if err := json.Unmarshal([]byte(v), &job.InputArtifacts); err != nil {
			return nil, fmt.Errorf("unmarshal input artifacts: %w", err)
		}
	}
	if v, ok := vals["outputs"]; ok && v != "" {
		if err := json.Unmarshal([]byte(v), &job.OutputArtifacts); err != nil {
			return nil, fmt.Errorf("unmarshal output artifacts: %w", err)
		}
	}

	// DurationMS.
	if v, ok := vals["duration_ms"]; ok && v != "" {
		d, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse duration_ms: %w", err)
		}
		job.DurationMS = d
	}

	return job, nil
}
