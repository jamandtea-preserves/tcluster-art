// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package pool

import (
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/config"
	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/fingerprint"
)

// nonAlphanumDash matches any character that is not alphanumeric or a dash.
var nonAlphanumDash = regexp.MustCompile(`[^a-z0-9-]`)

// ShortPoolClass maps a full pool class name to a short suffix for use in
// K8s resource names. The short form keeps pool names compact while still
// distinguishing priority tiers at a glance in kubectl output.
//
// Any new pool class MUST be registered here before use. An unregistered
// class falls back to its first 3 characters, but this should be treated
// as a bug — add an explicit mapping.
var ShortPoolClass = map[string]string{
	"critical": "cri",
	"standard": "std",
}

// shortClass returns the abbreviated pool class suffix for use in K8s
// resource names. Falls back to the first 3 characters of unknown classes.
func shortClass(poolClass string) string {
	if s, ok := ShortPoolClass[poolClass]; ok {
		return s
	}
	if len(poolClass) > 3 {
		return poolClass[:3]
	}
	return poolClass
}

// SanitizePoolName converts a raw identifier (checkpoint path, workflow name,
// or manual pool name) into a DNS-safe slug. It lowercases, strips the file
// extension, replaces non-alphanumeric/dash characters with dashes, collapses
// runs of dashes, and trims leading/trailing dashes.
//
// maxLen controls truncation. Pass 0 to use the default of 63 (the K8s
// label/name limit). Callers composing a longer name (prefix + base + suffix)
// should pass a maxLen that accounts for those extra parts.
func SanitizePoolName(raw string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 63
	}
	name := strings.ToLower(raw)

	// Strip file extension.
	if idx := strings.LastIndex(name, "."); idx > 0 {
		name = name[:idx]
	}

	// Replace non-alphanumeric-dash characters with dash.
	name = nonAlphanumDash.ReplaceAllString(name, "-")

	// Collapse multiple consecutive dashes.
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}

	// Trim leading and trailing dashes.
	name = strings.Trim(name, "-")

	if len(name) > maxLen {
		name = name[:maxLen]
		name = strings.TrimRight(name, "-")
	}

	return name
}

// k8sNameLimit is the maximum length for a K8s resource name (DNS label).
const k8sNameLimit = 63

// collisionSuffixReserve is the number of characters reserved for a
// collision-avoidance suffix ("-01", "-02", etc.) when the base pool name
// must be truncated. Without this reserve, two different checkpoints that
// sanitize to the same truncated prefix would produce identical pool names.
const collisionSuffixReserve = 3

// ComposePoolName builds a K8s-safe pool name from a sanitized base name
// and pool class, respecting the 63-character limit for the final
// Deployment/Service name (which prepends k8s.ResourcePrefix).
//
// The budget is calculated as:
//
//	63 (k8s limit) - len(ResourcePrefix) - 1 ("-") - len(shortClass) - collisionSuffixReserve
//
// If the base name fits within budget, no collision suffix is appended.
// The existingNames set is checked for collisions; if the candidate name
// is already taken, "-02", "-03", etc. are tried.
//
// Returns the composed pool name (without the k8s ResourcePrefix — that
// is added by DeploymentName/ServiceName).
func ComposePoolName(baseName, poolClass string, existingNames map[string]bool) string {
	sc := shortClass(poolClass)

	// Budget for the base portion of the pool name, reserving room for
	// the resource prefix, separator, class suffix, and collision suffix.
	// Example with cfy- prefix (4), -cri suffix (4), -NN reserve (3):
	//   63 - 4 - 1 - 3 - 3 = 52 chars for the base name.
	baseBudget := k8sNameLimit - len("cfy-") - 1 - len(sc) - collisionSuffixReserve
	if baseBudget < 1 {
		baseBudget = 1
	}

	if len(baseName) > baseBudget {
		baseName = baseName[:baseBudget]
		baseName = strings.TrimRight(baseName, "-")
	}

	candidate := baseName + "-" + sc
	if !existingNames[candidate] {
		return candidate
	}

	// Collision: append -02, -03, ... (01 is implied by the unsuffixed form).
	for i := 2; i <= 99; i++ {
		suffixed := fmt.Sprintf("%s-%02d-%s", baseName, i, sc)
		if !existingNames[suffixed] {
			slog.Warn("pool name collision resolved",
				"original", baseName,
				"suffix", fmt.Sprintf("-%02d", i),
				"resolved", suffixed,
			)
			return suffixed
		}
	}

	// Extremely unlikely: 99 collisions. Log and return the 99th anyway.
	return fmt.Sprintf("%s-99-%s", baseName, sc)
}

// annotatedManifests filters out workflows without a declared peak VRAM
// (PeakVRAMMib == 0). Per tcluster design doc 015 Decision 7 and TC-015-10, missing
// annotation is a hard refuse-to-pool: the workflow is omitted from the
// advisor's pool set, and HTTP requests against it return 503.
//
// The caller is responsible for logging/metric-emitting the skipped
// workflows; this function only returns the filtered view.
func annotatedManifests(manifests map[string]*fingerprint.WorkflowManifest) map[string]*fingerprint.WorkflowManifest {
	out := make(map[string]*fingerprint.WorkflowManifest, len(manifests))
	for name, m := range manifests {
		if m.PeakVRAMMib > 0 {
			out[name] = m
		}
	}
	return out
}

// applyCheckpointOverrides returns the effective PeakVRAMMib for a pool,
// taking the max of the workflow-derived value and any operator-supplied
// CheckpointOverride matching one of the pool's checkpoints. The resulting
// VRAMSource is augmented with "+override" when the override took effect.
// If an override applies, matchedKey is set to the checkpoint filename that
// matched; callers may use it for logging or tracking.
func applyCheckpointOverrides(basePeak int, baseSource string, checkpoints []string, overrides map[string]config.CheckpointOverride) (peak int, source string, matchedKey string) {
	peak = basePeak
	source = baseSource
	if len(overrides) == 0 {
		return peak, source, ""
	}
	for _, ckpt := range checkpoints {
		ov, ok := overrides[ckpt]
		if !ok {
			continue
		}
		if ov.PeakVramMib > peak {
			peak = ov.PeakVramMib
			if source == "" {
				source = "checkpoint-override"
			} else {
				source = source + "+override"
			}
			matchedKey = ckpt
		}
	}
	return peak, source, matchedKey
}

// ComputeSingle produces a single-pool layout where all workflows share one
// pool. The pool's peak VRAM is the maximum across all workflows' declared
// peak_vram_mib values. Workflows without annotation are excluded.
//
// Pool class: because all workflows land in a single Deployment, only one
// KAI queue label can be applied. If all workflows share the same
// pool_class, that value is used. If workflows have mixed pool classes,
// the pool defaults to "critical" — the highest-priority queue — so that
// production traffic is never accidentally deprioritized. In practice,
// mixed pool classes should use the "optimized" policy which splits by
// (checkpoint, pool_class); "single" is a fallback/debug mode.
func ComputeSingle(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) PolicyResult {
	annotated := annotatedManifests(manifests)
	if len(annotated) == 0 {
		return PolicyResult{Pools: []PoolSpec{}}
	}

	maxPeak := 0
	vramSource := ""
	checkpointSet := make(map[string]bool)
	poolClassSet := make(map[string]bool)
	workflowNames := make([]string, 0, len(annotated))

	for name, m := range annotated {
		workflowNames = append(workflowNames, name)
		if m.PeakVRAMMib > maxPeak {
			maxPeak = m.PeakVRAMMib
			vramSource = m.VRAMSource
		}
		if m.Checkpoint != "" {
			checkpointSet[m.Checkpoint] = true
		}
		pc := m.PoolClass
		if pc == "" {
			pc = "critical"
		}
		poolClassSet[pc] = true
	}

	sort.Strings(workflowNames)

	checkpoints := make([]string, 0, len(checkpointSet))
	for ckpt := range checkpointSet {
		checkpoints = append(checkpoints, ckpt)
	}
	sort.Strings(checkpoints)

	// If all workflows agree on pool class, use it; otherwise default
	// to "critical" so production traffic is never deprioritized.
	poolClass := "critical"
	if len(poolClassSet) == 1 {
		for pc := range poolClassSet {
			poolClass = pc
		}
	}

	effectivePeak, effectiveSource, overrideKey := applyCheckpointOverrides(maxPeak, vramSource, checkpoints, cfg.CheckpointOverrides)

	replicas := cfg.ReplicasForPoolClass(poolClass)
	// For single-pool mode, resolve warmup from the first checkpoint if available.
	warmupWf := ""
	if len(checkpoints) > 0 {
		warmupWf = cfg.WarmupWorkflowForCheckpoint(checkpoints[0], poolClass)
	}
	pool := PoolSpec{
		Name:           "default",
		Checkpoints:    checkpoints,
		Workflows:      workflowNames,
		PeakVRAMMib:    effectivePeak,
		VRAMSource:     effectiveSource,
		PoolClass:      poolClass,
		WarmupWorkflow: warmupWf,
		MinReplicas:    replicas,
		MaxReplicas:    replicas,
	}

	slog.Info("computed single pool policy",
		"pool", pool.Name,
		"workflows", len(workflowNames),
		"peak_vram_mib", effectivePeak,
		"vram_source", effectiveSource,
		"override_key", overrideKey,
	)

	return PolicyResult{Pools: []PoolSpec{pool}}
}

// ComputeOptimized groups workflows by their primary checkpoint, producing
// one pool per checkpoint. Each pool's peak VRAM is the max of the declared
// peak_vram_mib values across workflows in the group. Workflows without
// annotation are excluded from pool generation entirely.
func ComputeOptimized(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) PolicyResult {
	annotated := annotatedManifests(manifests)
	if len(annotated) == 0 {
		return PolicyResult{Pools: []PoolSpec{}}
	}

	// Group workflows by (checkpoint, pool_class). Two workflows sharing a
	// checkpoint but with different pool classes need separate pools because
	// their K8s Deployments carry different KAI queue labels.
	type groupData struct {
		workflows  []string
		maxPeak    int
		vramSource string
		checkpoint string
		poolClass  string
	}
	groups := make(map[string]*groupData)

	for name, m := range annotated {
		ckpt := m.Checkpoint
		if ckpt == "" {
			ckpt = "unknown"
		}
		pc := m.PoolClass
		if pc == "" {
			pc = "critical"
		}

		groupKey := ckpt + "\x00" + pc
		g, ok := groups[groupKey]
		if !ok {
			g = &groupData{checkpoint: ckpt, poolClass: pc}
			groups[groupKey] = g
		}
		g.workflows = append(g.workflows, name)
		if m.PeakVRAMMib > g.maxPeak {
			g.maxPeak = m.PeakVRAMMib
			g.vramSource = m.VRAMSource
		}
	}

	// Sort group keys for deterministic output.
	groupKeys := make([]string, 0, len(groups))
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	usedNames := make(map[string]bool)
	pools := make([]PoolSpec, 0, len(groups))
	for _, key := range groupKeys {
		g := groups[key]
		sort.Strings(g.workflows)

		baseName := SanitizePoolName(g.checkpoint, 0)
		if baseName == "" {
			baseName = "default"
		}
		poolName := ComposePoolName(baseName, g.poolClass, usedNames)
		usedNames[poolName] = true

		effectivePeak, effectiveSource, overrideKey := applyCheckpointOverrides(g.maxPeak, g.vramSource, []string{g.checkpoint}, cfg.CheckpointOverrides)

		replicas := cfg.ReplicasForPoolClass(g.poolClass)
		warmupWf := cfg.WarmupWorkflowForCheckpoint(g.checkpoint, g.poolClass)
		pool := PoolSpec{
			Name:           poolName,
			Checkpoints:    []string{g.checkpoint},
			Workflows:      g.workflows,
			PeakVRAMMib:    effectivePeak,
			VRAMSource:     effectiveSource,
			PoolClass:      g.poolClass,
			WarmupWorkflow: warmupWf,
			MinReplicas:    replicas,
			MaxReplicas:    replicas,
		}
		pools = append(pools, pool)

		slog.Info("pool registered",
			"pool", pool.Name,
			"policy", "optimized",
			"checkpoint", g.checkpoint,
			"pool_class", g.poolClass,
			"workflows", g.workflows,
			"peak_vram_mib", effectivePeak,
			"vram_source", effectiveSource,
			"override_key", overrideKey,
		)
	}

	return PolicyResult{Pools: pools}
}

// ComputePerWorkflow produces one pool per workflow. Each workflow runs in
// complete isolation — no model swaps ever occur within a pool. Pool names
// are ComposePoolName(SanitizePoolName(workflowName), poolClass). Workflows
// without annotation are excluded.
func ComputePerWorkflow(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) PolicyResult {
	annotated := annotatedManifests(manifests)
	if len(annotated) == 0 {
		return PolicyResult{Pools: []PoolSpec{}}
	}

	names := make([]string, 0, len(annotated))
	for name := range annotated {
		names = append(names, name)
	}
	sort.Strings(names)

	usedNames := make(map[string]bool)
	pools := make([]PoolSpec, 0, len(annotated))
	for _, name := range names {
		m := annotated[name]
		pc := m.PoolClass
		if pc == "" {
			pc = "critical"
		}

		baseName := SanitizePoolName(name, 0)
		if baseName == "" {
			baseName = "default"
		}
		poolName := ComposePoolName(baseName, pc, usedNames)
		usedNames[poolName] = true

		checkpoints := []string{}
		if m.Checkpoint != "" {
			checkpoints = []string{m.Checkpoint}
		}

		effectivePeak, effectiveSource, overrideKey := applyCheckpointOverrides(
			m.PeakVRAMMib, m.VRAMSource, checkpoints, cfg.CheckpointOverrides,
		)

		replicas := cfg.ReplicasForPoolClass(pc)
		warmupWf := ""
		if m.Checkpoint != "" {
			warmupWf = cfg.WarmupWorkflowForCheckpoint(m.Checkpoint, pc)
		}

		pool := PoolSpec{
			Name:           poolName,
			Checkpoints:    checkpoints,
			Workflows:      []string{name},
			PeakVRAMMib:    effectivePeak,
			VRAMSource:     effectiveSource,
			PoolClass:      pc,
			WarmupWorkflow: warmupWf,
			MinReplicas:    replicas,
			MaxReplicas:    replicas,
		}
		pools = append(pools, pool)

		slog.Info("pool registered",
			"pool", pool.Name,
			"policy", "per-workflow",
			"workflow", name,
			"checkpoint", m.Checkpoint,
			"pool_class", pc,
			"peak_vram_mib", effectivePeak,
			"vram_source", effectiveSource,
			"override_key", overrideKey,
		)
	}

	return PolicyResult{Pools: pools}
}

// ComputeManual groups workflows by operator-assigned pool name (from the
// ManualPool field, sourced from .meta.json resources.pool). Unassigned
// workflows (ManualPool == "") are placed in a generic fallback pool named
// "generic-{poolClass}". Workflows without annotation are excluded.
//
// Returns an error if two workflows assigned to the same named pool have
// different pool_class values — this is an operator configuration error.
func ComputeManual(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) (PolicyResult, error) {
	annotated := annotatedManifests(manifests)
	if len(annotated) == 0 {
		return PolicyResult{Pools: []PoolSpec{}}, nil
	}

	type groupData struct {
		workflows   []string
		maxPeak     int
		vramSource  string
		checkpoints map[string]bool
		poolClass   string
		poolName    string
	}
	groups := make(map[string]*groupData)

	for name, m := range annotated {
		pc := m.PoolClass
		if pc == "" {
			pc = "critical"
		}

		rawPool := m.ManualPool
		if rawPool == "" {
			rawPool = "generic"
		}

		groupKey := rawPool + "\x00" + pc
		g, ok := groups[groupKey]
		if !ok {
			g = &groupData{
				poolClass:   pc,
				poolName:    rawPool,
				checkpoints: make(map[string]bool),
			}
			groups[groupKey] = g
		}
		g.workflows = append(g.workflows, name)
		if m.PeakVRAMMib > g.maxPeak {
			g.maxPeak = m.PeakVRAMMib
			g.vramSource = m.VRAMSource
		}
		if m.Checkpoint != "" {
			g.checkpoints[m.Checkpoint] = true
		}
	}

	// Validate: non-generic pools must not have mixed pool_class.
	poolClassByName := make(map[string]string)
	for _, g := range groups {
		if g.poolName == "generic" {
			continue
		}
		if existing, seen := poolClassByName[g.poolName]; seen {
			if existing != g.poolClass {
				return PolicyResult{}, fmt.Errorf(
					"manual policy: pool %q has workflows with mixed pool_class (%q and %q); "+
						"all workflows in a named pool must share the same pool_class",
					g.poolName, existing, g.poolClass,
				)
			}
		} else {
			poolClassByName[g.poolName] = g.poolClass
		}
	}

	groupKeys := make([]string, 0, len(groups))
	for k := range groups {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	usedNames := make(map[string]bool)
	pools := make([]PoolSpec, 0, len(groups))
	for _, key := range groupKeys {
		g := groups[key]
		sort.Strings(g.workflows)

		baseName := SanitizePoolName(g.poolName, 0)
		if baseName == "" {
			baseName = "default"
		}
		poolName := ComposePoolName(baseName, g.poolClass, usedNames)
		usedNames[poolName] = true

		checkpoints := make([]string, 0, len(g.checkpoints))
		for ckpt := range g.checkpoints {
			checkpoints = append(checkpoints, ckpt)
		}
		sort.Strings(checkpoints)

		effectivePeak, effectiveSource, overrideKey := applyCheckpointOverrides(
			g.maxPeak, g.vramSource, checkpoints, cfg.CheckpointOverrides,
		)

		replicas := cfg.ReplicasForPoolClass(g.poolClass)
		warmupWf := ""
		if len(checkpoints) > 0 {
			warmupWf = cfg.WarmupWorkflowForCheckpoint(checkpoints[0], g.poolClass)
		}

		pool := PoolSpec{
			Name:           poolName,
			Checkpoints:    checkpoints,
			Workflows:      g.workflows,
			PeakVRAMMib:    effectivePeak,
			VRAMSource:     effectiveSource,
			PoolClass:      g.poolClass,
			WarmupWorkflow: warmupWf,
			MinReplicas:    replicas,
			MaxReplicas:    replicas,
		}
		pools = append(pools, pool)

		slog.Info("pool registered",
			"pool", pool.Name,
			"policy", "manual",
			"assigned_name", g.poolName,
			"pool_class", g.poolClass,
			"workflows", g.workflows,
			"peak_vram_mib", effectivePeak,
			"vram_source", effectiveSource,
			"override_key", overrideKey,
		)
	}

	return PolicyResult{Pools: pools}, nil
}

// ComputeAll evaluates all policies and returns the
// full advisor response. The active policy is determined by cfg.Policy.
func ComputeAll(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) AdvisorResponse {
	// Build workflow summaries (all workflows, including unannotated ones, so
	// operators can see which ones are missing peak_vram_mib in the advisor
	// response). Summaries are sorted by name.
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)

	summaries := make([]WorkflowSummary, 0, len(manifests))
	for _, name := range names {
		m := manifests[name]
		summaries = append(summaries, WorkflowSummary{
			Name:        name,
			Checkpoint:  m.Checkpoint,
			PeakVRAMMib: m.PeakVRAMMib,
			VRAMSource:  m.VRAMSource,
			PoolClass:   m.PoolClass,
			ManualPool:  m.ManualPool,
		})
	}

	policies := map[string]PolicyResult{
		"single":       ComputeSingle(manifests, cfg),
		"optimized":    ComputeOptimized(manifests, cfg),
		"per-workflow": ComputePerWorkflow(manifests, cfg),
	}
	// Manual policy can fail; include it only on success.
	if manualResult, err := ComputeManual(manifests, cfg); err != nil {
		slog.Warn("manual policy excluded from advisor response", "error", err)
		policies["manual"] = PolicyResult{Pools: []PoolSpec{}}
	} else {
		policies["manual"] = manualResult
	}

	activePolicy := cfg.Policy

	return AdvisorResponse{
		ActivePolicy: activePolicy,
		Workflows:    summaries,
		Policies:     policies,
	}
}

// ActivePools returns the pool specs for the currently active policy. If the
// policy is "none", an empty slice is returned.
func ActivePools(manifests map[string]*fingerprint.WorkflowManifest, cfg *config.PoolConfig) []PoolSpec {
	switch cfg.Policy {
	case "single":
		result := ComputeSingle(manifests, cfg)
		return result.Pools
	case "optimized":
		result := ComputeOptimized(manifests, cfg)
		return result.Pools
	case "per-workflow":
		result := ComputePerWorkflow(manifests, cfg)
		return result.Pools
	case "manual":
		result, err := ComputeManual(manifests, cfg)
		if err != nil {
			slog.Error("manual pool policy failed, no pools created", "error", err)
			return []PoolSpec{}
		}
		return result.Pools
	case "none":
		return []PoolSpec{}
	default:
		slog.Warn("unknown pool policy, falling back to single", "policy", cfg.Policy)
		result := ComputeSingle(manifests, cfg)
		return result.Pools
	}
}
