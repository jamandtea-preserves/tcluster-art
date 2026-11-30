// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/datapipe"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/handler"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobs"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/jobworker"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/k8s"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/metrics"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/podwatcher"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/reaper"
	redispkg "github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/redis"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/router"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/tracing"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// 0. Init OpenTelemetry tracing (configured via OTEL_* env vars).
	shutdownTracer, err := tracing.Init(context.Background())
	if err != nil {
		logger.Warn("failed to init tracing, continuing without", "error", err)
	} else {
		defer shutdownTracer(context.Background())
	}

	// 1. Parse env vars.
	namespace := envOrDefault("NAMESPACE", "comfyui")
	workflowsDir := envOrDefault("WORKFLOWS_DIR", "/app/workflows")
	poolConfigPath := envOrDefault("POOL_CONFIG", "/app/config/pool-config.yaml")
	comfyuiImage := os.Getenv("COMFYUI_IMAGE")
	modelsVolume := envOrDefault("MODELS_VOLUME", "comfyui-models")
	hotReload := envOrDefault("HOT_RELOAD", "true") == "true"
	addr := envOrDefault("ADDR", ":8080")
	// POOL_SCHEDULER: "kai" (default) or "default" (cluster default scheduler,
	// no KAI queue label or PriorityClass on pool pods).
	poolScheduler := envOrDefault("POOL_SCHEDULER", k8s.SchedulerKAI)
	// POOL_TOLERATE_PREEMPTIBLE: "true" (default) lets pool pods tolerate the
	// preemptible-node taint; "false" keeps them off preemptible nodes.
	toleratePreemptible := envOrDefault("POOL_TOLERATE_PREEMPTIBLE", "true") != "false"
	if poolScheduler != k8s.SchedulerKAI && poolScheduler != k8s.SchedulerDefault {
		logger.Error("invalid POOL_SCHEDULER (want \"kai\" or \"default\")", "value", poolScheduler)
		os.Exit(1)
	}

	// 2. Load initial state.
	workflows, err := config.LoadWorkflows(workflowsDir)
	if err != nil {
		logger.Warn("failed to load workflows, continuing with empty map", "error", err)
		workflows = make(map[string]json.RawMessage)
	}

	poolCfg, err := config.LoadPoolConfig(poolConfigPath)
	if err != nil {
		logger.Warn("failed to load pool config, using defaults", "error", err)
		poolCfg = config.DefaultPoolConfig()
	}

	manifests, err := fingerprint.FingerprintAll(workflows)
	if err != nil {
		logger.Warn("failed to fingerprint workflows, continuing with empty map", "error", err)
		manifests = make(map[string]*fingerprint.WorkflowManifest)
	}

	metadata, err := config.LoadMetadata(workflowsDir)
	if err != nil {
		logger.Warn("failed to load workflow metadata, continuing with empty map", "error", err)
		metadata = make(map[string]*config.WorkflowMetadata)
	}

	// Per tcluster design doc 015 Decisions 1 and 7, peak VRAM comes from the
	// workflow's .meta.json file (config.WorkflowMetadata.Resources), not
	// from a heuristic. Inject declared peak VRAM + source into manifests,
	// or fall back to the DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB envvar
	// if set. Workflows that end up with PeakVRAMMib == 0 are excluded
	// from pool generation (see pool.annotatedManifests) and return 503
	// when someone hits /workflows/{name}/prompt (see handler.submitPrompt
	// missing-VRAM check).
	fallbackPeakVRAM := parseFallbackPeakVRAM(logger)
	injectPeakVRAMFromMetadata(manifests, metadata, fallbackPeakVRAM, logger)
	injectPoolClassFromMetadata(manifests, metadata, logger)
	injectManualPoolFromMetadata(manifests, metadata, logger)
	checkOverrideTargets(poolCfg, manifests, logger)

	advisor := pool.ComputeAll(manifests, poolCfg)
	active := pool.ActivePools(manifests, poolCfg)
	metrics.UpdatePoolInfo(active, poolCfg.Policy)

	// 3. Create K8s client + reconciler (only if COMFYUI_IMAGE is set).
	var reconciler *k8s.Reconciler
	var k8sClient *k8s.Client
	if comfyuiImage != "" {
		var err error
		k8sClient, err = k8s.NewClient(namespace, logger)
		if err != nil {
			logger.Error("failed to create k8s client", "error", err)
			// Continue without K8s -- dispatcher can still serve API endpoints
			// but won't manage pools.
		} else {
			deployCfg := k8s.DeploymentConfig{
				ComfyUIImage:                 comfyuiImage,
				ModelsVolume:                 modelsVolume,
				Scheduler:                    poolScheduler,
				DisablePreemptibleToleration: !toleratePreemptible,
			}
			reconciler = k8s.NewReconciler(k8sClient, deployCfg, logger)

			// 4. Initial reconciliation.
			if _, err := reconciler.Reconcile(context.Background(), active); err != nil {
				logger.Error("initial reconciliation failed", "error", err)
			}
		}
	} else {
		logger.Warn("COMFYUI_IMAGE not set, skipping K8s pool management")
	}

	// 5. Create router + initial routing table.
	warmupData, err := config.LoadWarmupData(workflowsDir)
	if err != nil {
		logger.Warn("failed to load warmup data, continuing without", "error", err)
		warmupData = make(map[string]*config.WarmupData)
	} else if len(warmupData) > 0 {
		logger.Info("loaded warmup data", "workflows", len(warmupData))
	}

	rtr := router.NewRouter(namespace, logger)
	rtr.SetWorkflows(workflows)
	rtr.SetWarmupData(warmupData)
	rtr.Update(active, manifests)

	// 5b. Create data pipeline (S3 image upload).
	imagesBucket := os.Getenv("IMAGES_BUCKET")
	var pipe *datapipe.Pipeline
	if imagesBucket != "" {
		pipe = datapipe.New(datapipe.Config{
			ImagesBucket: imagesBucket,
		}, logger)
	}

	// 5c. Redis connection (Phase 1: health check only).
	redisEndpoint := os.Getenv("REDIS_ENDPOINT")
	redisPort := envOrDefault("REDIS_PORT", "6379")
	var redisClient *redispkg.Client
	if redisEndpoint != "" {
		var err error
		redisClient, err = redispkg.New(redispkg.Config{
			Endpoint: redisEndpoint,
			Port:     redisPort,
		})
		if err != nil {
			logger.Error("failed to create Redis client", "error", err)
		} else {
			if err := redisClient.Ping(context.Background()); err != nil {
				logger.Error("Redis ping failed at startup", "error", err)
			} else {
				logger.Info("Redis connection established", "endpoint", redisEndpoint)
				metrics.RedisConnected.Set(1)
			}
		}
	}

	// 6. State holders using atomic.Pointer for lock-free reads.
	var (
		currentWorkflows atomic.Pointer[map[string]json.RawMessage]
		currentManifests atomic.Pointer[map[string]*fingerprint.WorkflowManifest]
		currentAdvisor   atomic.Pointer[pool.AdvisorResponse]
		currentActive    atomic.Pointer[[]pool.PoolSpec]
		currentPoolCfg   atomic.Pointer[config.PoolConfig]
		currentMetadata  atomic.Pointer[map[string]*config.WorkflowMetadata]
	)
	currentWorkflows.Store(&workflows)
	currentManifests.Store(&manifests)
	currentAdvisor.Store(&advisor)
	currentActive.Store(&active)
	currentPoolCfg.Store(poolCfg)
	currentMetadata.Store(&metadata)

	// 7. Job-oriented API (design doc 010), feature-gated.
	enableJobsAPI := os.Getenv("ENABLE_JOBS_API") == "true"
	var (
		jobStore *jobs.Store
		jobWork  *jobworker.Worker
		s3Client *s3.Client
	)
	if enableJobsAPI && redisClient != nil {
		logger.Info("jobs API enabled, initializing job subsystem")
		jobStore = jobs.NewStore(redisClient.Underlying())

		// Create S3 client for job artifact capture. The job worker stores
		// every job's inputs and outputs, so the jobs API needs object
		// storage: refuse to start without it rather than fail on the
		// first job.
		if imagesBucket == "" {
			logger.Error("ENABLE_JOBS_API=true requires IMAGES_BUCKET (job inputs and outputs are stored there)")
			os.Exit(1)
		}
		awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
		if err != nil {
			logger.Error("failed to load AWS config for jobs S3 client", "error", err)
			os.Exit(1)
		}
		s3Client = s3.NewFromConfig(awsCfg)

		jobWork = jobworker.New(jobworker.Config{
			Store:       jobStore,
			Router:      rtr,
			S3Client:    s3Client,
			Bucket:      imagesBucket,
			Workflows:   func() map[string]json.RawMessage { return *currentWorkflows.Load() },
			Metadata:    func() map[string]*config.WorkflowMetadata { return *currentMetadata.Load() },
			Manifests:   func() map[string]*fingerprint.WorkflowManifest { return *currentManifests.Load() },
			Concurrency: 4,
			Logger:      logger,
		})
	} else if enableJobsAPI && redisClient == nil {
		logger.Error("ENABLE_JOBS_API=true but REDIS_ENDPOINT not configured or unreachable, jobs API disabled")
	}

	// 7b. Create handler with live-state closures.
	deps := handler.Deps{
		Router:        rtr,
		Workflows:     func() map[string]json.RawMessage { return *currentWorkflows.Load() },
		Manifests:     func() map[string]*fingerprint.WorkflowManifest { return *currentManifests.Load() },
		Advisor:       func() *pool.AdvisorResponse { return currentAdvisor.Load() },
		PoolSpecs:     func() []pool.PoolSpec { return *currentActive.Load() },
		PoolConfig:    func() *config.PoolConfig { return currentPoolCfg.Load() },
		Metadata:      func() map[string]*config.WorkflowMetadata { return *currentMetadata.Load() },
		DataPipe:      pipe,
		Logger:        logger,
		Redis:         redisClient,
		JobStore:      jobStore,
		JobWorker:     jobWork,
		S3Client:      s3Client,
		ImagesBucket:  imagesBucket,
		EnableJobsAPI: enableJobsAPI && redisClient != nil,
	}
	h := handler.New(deps)

	// 8. Start router background polling (DNS resolution + queue depth).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go rtr.Start(ctx)

	// Start EndpointSlice watcher for push-based pod lifecycle events.
	// Supplements DNS polling with sub-second detection of pod termination
	// (spot preemption, scale-down) and new pod readiness.
	if k8sClient != nil {
		pw := podwatcher.New(k8sClient.Clientset, namespace, func(e podwatcher.Event) {
			rtr.HandlePodEvent(router.PodEvent{
				PoolName:    e.PoolName,
				IP:          e.IP,
				Serving:     e.Serving,
				Terminating: e.Terminating,
			})
		}, logger)
		go pw.Start(ctx)
	}

	// Start data pipeline workers (if enabled).
	if pipe != nil {
		go pipe.Start(ctx)
	}

	// Start Redis health check ticker (if connected).
	if redisClient != nil {
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := redisClient.Ping(ctx); err != nil {
						metrics.RedisConnected.Set(0)
						logger.Warn("Redis health check failed", "error", err)
					} else {
						metrics.RedisConnected.Set(1)
					}
				}
			}
		}()
	}

	// Start job subsystem background goroutines (if enabled).
	if jobWork != nil {
		go jobWork.Start(ctx)

		instanceID, _ := os.Hostname()
		if instanceID == "" {
			instanceID = "dispatcher-0"
		}

		reaperInstance := reaper.New(reaper.Config{
			RedisClient: redisClient.Underlying(),
			Store:       jobStore,
			InstanceID:  instanceID,
			Logger:      logger,
		})
		go reaperInstance.Start(ctx)

		logger.Info("job subsystem started",
			"concurrency", 4,
			"instance_id", instanceID,
		)
	}

	// 8a. Start periodic reconciliation loop.
	//
	// Without this, any out-of-band mutation to a pool Deployment (manual
	// `kubectl patch`, ad-hoc Argo Workflows, a fat-fingered `kubectl scale`,
	// etc.) persists indefinitely — the only other Reconcile call sites are
	// startup (main.go:~105) and the fsnotify hot-reload callback below,
	// neither of which fires on pure cluster drift. A 60-second ticker walks
	// the current desired pool specs and converges any drift back to spec.
	//
	// The goroutine deliberately does NOT exit on Reconcile errors — a
	// transient API server hiccup must not silently disable drift correction.
	// Errors are logged and the next tick retries. Parent context cancellation
	// is the only exit path.
	if reconciler != nil {
		reconcileInterval, err := parseReconcileInterval(logger)
		if err != nil {
			logger.Error("invalid RECONCILE_INTERVAL, exiting", "error", err)
			os.Exit(1)
		}
		go func() {
			ticker := time.NewTicker(reconcileInterval)
			defer ticker.Stop()
			logger.Info("starting periodic reconcile loop",
				"interval", reconcileInterval,
			)
			for {
				select {
				case <-ctx.Done():
					logger.Info("periodic reconcile loop stopped")
					return
				case <-ticker.C:
					activePtr := currentActive.Load()
					if activePtr == nil {
						continue
					}
					if _, err := reconciler.Reconcile(ctx, *activePtr); err != nil {
						logger.Error("periodic reconcile failed", "error", err)
					}
				}
			}
		}()
	}

	if hotReload {
		reloadFn := func() {
			logger.Info("reloading configuration")

			newWorkflows, err := config.LoadWorkflows(workflowsDir)
			if err != nil {
				logger.Error("failed to reload workflows", "error", err)
				return
			}
			newPoolCfg, err := config.LoadPoolConfig(poolConfigPath)
			if err != nil {
				logger.Error("failed to reload pool config", "error", err)
				return
			}
			newManifests, err := fingerprint.FingerprintAll(newWorkflows)
			if err != nil {
				logger.Error("failed to re-fingerprint workflows", "error", err)
				return
			}
			newMetadata, err := config.LoadMetadata(workflowsDir)
			if err != nil {
				logger.Error("failed to reload metadata", "error", err)
				return
			}
			// Re-inject peak VRAM from metadata on hot reload so operators
			// can add / adjust annotations without restarting the pod.
			reloadFallback := parseFallbackPeakVRAM(logger)
			injectPeakVRAMFromMetadata(newManifests, newMetadata, reloadFallback, logger)
			injectPoolClassFromMetadata(newManifests, newMetadata, logger)
			injectManualPoolFromMetadata(newManifests, newMetadata, logger)
			checkOverrideTargets(newPoolCfg, newManifests, logger)
			newAdvisor := pool.ComputeAll(newManifests, newPoolCfg)
			newActive := pool.ActivePools(newManifests, newPoolCfg)

			// Reconcile K8s if available.
			if reconciler != nil {
				if _, err := reconciler.Reconcile(ctx, newActive); err != nil {
					logger.Error("reconciliation failed during reload", "error", err)
				}
			}

			// Reload warmup data.
			newWarmupData, err := config.LoadWarmupData(workflowsDir)
			if err != nil {
				logger.Warn("failed to reload warmup data", "error", err)
			} else {
				rtr.SetWarmupData(newWarmupData)
			}

			// Update router.
			rtr.SetWorkflows(newWorkflows)
			rtr.Update(newActive, newManifests)

			// Update pool metrics.
			metrics.UpdatePoolInfo(newActive, newPoolCfg.Policy)

			// Swap state atomically.
			currentWorkflows.Store(&newWorkflows)
			currentManifests.Store(&newManifests)
			currentAdvisor.Store(&newAdvisor)
			currentActive.Store(&newActive)
			currentPoolCfg.Store(newPoolCfg)
			currentMetadata.Store(&newMetadata)

			logger.Info("configuration reloaded",
				"workflows", len(newWorkflows),
				"metadata", len(newMetadata),
				"policy", newPoolCfg.Policy,
				"pools", len(newActive),
			)
		}

		watchPaths := []string{workflowsDir, poolConfigPath}
		watcher, err := config.NewWatcher(watchPaths, reloadFn, logger)
		if err != nil {
			logger.Error("failed to create watcher", "error", err)
		} else {
			go watcher.Start(ctx)
			defer watcher.Close()
		}
	}

	// 9. Start HTTP server with graceful shutdown.
	server := &http.Server{Addr: addr, Handler: otelhttp.NewHandler(h, "dispatcher")}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		<-sigCh
		logger.Info("shutting down")
		cancel()
		if redisClient != nil {
			redisClient.Close()
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		server.Shutdown(shutdownCtx)
	}()

	logger.Info("starting dispatcher",
		"addr", addr,
		"workflows", len(workflows),
		"policy", poolCfg.Policy,
		"pools", len(active),
		"hot_reload", hotReload,
	)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("server error", "error", err)
		os.Exit(1)
	}
}

func envOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

// defaultReconcileInterval is the cadence of the periodic reconcile loop
// when RECONCILE_INTERVAL is not set. 60s is intentionally relaxed — the
// loop is a drift-correction safety net, not a hot-path control loop. Hot
// reload (fsnotify) still fires instantly for config changes, so this only
// catches out-of-band cluster mutations (manual patches, rogue Argo
// Workflows, accidental kubectl scale).
const defaultReconcileInterval = 60 * time.Second

// parseReconcileInterval returns the periodic reconcile interval configured
// via the RECONCILE_INTERVAL envvar, or the default if unset. The envvar is
// parsed with time.ParseDuration (e.g. "30s", "2m", "90s"). An unparseable or
// non-positive value is a fatal startup error — the operator explicitly asked
// for a bad value and silently falling back to the default would hide that.
func parseReconcileInterval(logger *slog.Logger) (time.Duration, error) {
	v := os.Getenv("RECONCILE_INTERVAL")
	if v == "" {
		return defaultReconcileInterval, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("RECONCILE_INTERVAL=%q: %w", v, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("RECONCILE_INTERVAL=%q must be > 0", v)
	}
	logger.Info("reconcile interval overridden from envvar",
		"interval", d,
	)
	return d, nil
}

// parseFallbackPeakVRAM returns the value of the
// DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB envvar if set and > 0.
// Unset is the default (per tcluster design doc 015 RESOLVED question): without
// the envvar, unannotated workflows refuse to pool.
func parseFallbackPeakVRAM(logger *slog.Logger) int {
	v := os.Getenv("DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB")
	if v == "" {
		return 0
	}
	parsed, err := strconv.Atoi(v)
	if err != nil || parsed <= 0 {
		logger.Warn("invalid DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB, ignoring",
			"value", v, "error", err)
		return 0
	}
	logger.Warn("DISPATCHER_ALLOW_UNANNOTATED_PEAK_VRAM_MIB is set — unannotated workflows will receive this value",
		"mib", parsed)
	return parsed
}

// injectPeakVRAMFromMetadata populates each manifest's PeakVRAMMib and
// VRAMSource fields from the corresponding WorkflowMetadata.Resources
// block. Workflows that have no metadata or no resources.peak_vram_mib
// field emit the dispatcher_workflow_missing_vram_annotation_total metric
// and are left with PeakVRAMMib == 0 (which excludes them from pool
// generation per tcluster 015 Decision 7), unless fallbackPeakVRAM > 0, in which
// case they receive the fallback value and an "envvar-fallback" source.
func injectPeakVRAMFromMetadata(
	manifests map[string]*fingerprint.WorkflowManifest,
	metadata map[string]*config.WorkflowMetadata,
	fallbackPeakVRAM int,
	logger *slog.Logger,
) {
	for name, m := range manifests {
		meta, hasMeta := metadata[name]
		if hasMeta && meta.Resources != nil && meta.Resources.PeakVRAMMib > 0 {
			m.PeakVRAMMib = meta.Resources.PeakVRAMMib
			m.VRAMSource = meta.Resources.PeakVRAMSource
			if m.VRAMSource == "" {
				m.VRAMSource = "declared"
			}
			continue
		}
		metrics.WorkflowMissingVRAMAnnotationTotal.WithLabelValues(name).Inc()
		if fallbackPeakVRAM > 0 {
			logger.Warn("workflow missing peak_vram_mib annotation, using envvar fallback",
				"workflow", name,
				"fallback_mib", fallbackPeakVRAM,
			)
			m.PeakVRAMMib = fallbackPeakVRAM
			m.VRAMSource = "envvar-fallback:" + strconv.Itoa(fallbackPeakVRAM)
			continue
		}
		logger.Warn("workflow missing peak_vram_mib annotation — excluded from pool generation",
			"workflow", name,
			"hint", "add resources.peak_vram_mib to "+name+".meta.json",
		)
	}
}

// injectPoolClassFromMetadata populates each manifest's PoolClass field
// from the corresponding WorkflowMetadata.Resources block. Workflows that
// have no metadata, no resources block, or an empty pool_class field
// default to "critical" for backward compatibility.
func injectPoolClassFromMetadata(
	manifests map[string]*fingerprint.WorkflowManifest,
	metadata map[string]*config.WorkflowMetadata,
	logger *slog.Logger,
) {
	for name, m := range manifests {
		meta, hasMeta := metadata[name]
		if hasMeta && meta.Resources != nil && meta.Resources.PoolClass != "" {
			m.PoolClass = meta.Resources.PoolClass
		} else {
			m.PoolClass = "critical"
		}
		logger.Debug("injected pool_class",
			"workflow", name,
			"pool_class", m.PoolClass,
		)
	}
}

// injectManualPoolFromMetadata populates each manifest's ManualPool field
// from the corresponding WorkflowMetadata.Resources.Pool value. Used by
// the "manual" pool policy to group workflows into operator-named pools.
// Workflows without a metadata pool assignment keep ManualPool == "" and
// are placed in a generic fallback pool by the manual policy.
func injectManualPoolFromMetadata(
	manifests map[string]*fingerprint.WorkflowManifest,
	metadata map[string]*config.WorkflowMetadata,
	logger *slog.Logger,
) {
	for name, m := range manifests {
		meta, hasMeta := metadata[name]
		if hasMeta && meta.Resources != nil && meta.Resources.Pool != "" {
			m.ManualPool = meta.Resources.Pool
		} else {
			m.ManualPool = ""
		}
		logger.Debug("injected manual_pool",
			"workflow", name,
			"manual_pool", m.ManualPool,
		)
	}
}

// checkOverrideTargets warns (but does not fail) when a
// checkpointOverrides key in pool-config.yaml does not match any checkpoint
// referenced by the loaded workflow manifests. This catches stale override
// entries after workflow churn.
func checkOverrideTargets(
	cfg *config.PoolConfig,
	manifests map[string]*fingerprint.WorkflowManifest,
	logger *slog.Logger,
) {
	if len(cfg.CheckpointOverrides) == 0 {
		return
	}
	active := make(map[string]bool)
	for _, m := range manifests {
		if m.Checkpoint != "" {
			active[m.Checkpoint] = true
		}
	}
	for key := range cfg.CheckpointOverrides {
		if !active[key] {
			logger.Warn("checkpointOverrides entry does not match any active checkpoint",
				"checkpoint", key,
				"hint", "remove the entry from pool-config.yaml or add a workflow that uses this checkpoint",
			)
		}
	}
}
