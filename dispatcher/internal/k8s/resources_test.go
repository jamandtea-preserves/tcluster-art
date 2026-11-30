// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"strconv"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestDeploymentName(t *testing.T) {
	tests := []struct {
		name     string
		poolName string
		want     string
	}{
		{
			name:     "simple name",
			poolName: "sdxl",
			want:     "cfy-sdxl",
		},
		{
			name:     "hyphenated name",
			poolName: "flux-dev",
			want:     "cfy-flux-dev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DeploymentName(tt.poolName)
			if got != tt.want {
				t.Errorf("DeploymentName(%q) = %q, want %q", tt.poolName, got, tt.want)
			}
		})
	}
}

func TestServiceName(t *testing.T) {
	tests := []struct {
		name     string
		poolName string
		want     string
	}{
		{
			name:     "simple name",
			poolName: "sdxl",
			want:     "cfy-sdxl",
		},
		{
			name:     "hyphenated name",
			poolName: "flux-dev",
			want:     "cfy-flux-dev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceName(tt.poolName)
			if got != tt.want {
				t.Errorf("ServiceName(%q) = %q, want %q", tt.poolName, got, tt.want)
			}
		})
	}
}

func TestBuildDeployment(t *testing.T) {
	tests := []struct {
		name       string
		spec       pool.PoolSpec
		cfg        DeploymentConfig
		namespace  string
		wantMemory string
		wantCPU    string
		wantImage  string
		wantPVC    string
		wantVRAMGt string // expected Gt value on the nvidia.com/gpu.memory affinity (lower bound, exclusive)
		wantVRAMLt string // expected Lt value on the nvidia.com/gpu.memory affinity (upper bound, exclusive)
	}{
		{
			// qwen-fp8 canonical: measured 2026-04-12.
			// Lower bound > 32255, upper bound < 64512 (32256 * 2).
			// Feasible on A100 40GB (40960); H100 80GB (80550) is
			// excluded by the upper bound — which is the fix.
			name: "qwen fp8 pool (~30 GiB)",
			spec: pool.PoolSpec{
				Name:        "qwen-fp8-cri",
				Checkpoints: []string{"qwen_image_2512_fp8_e4m3fn.safetensors"},
				Workflows:   []string{"t2i-qwen"},
				PeakVRAMMib: 32256,
				VRAMSource:  "measured-2026-04-12",
				PoolClass:   "critical",
				MinReplicas: 2,
				MaxReplicas: 5,
			},
			cfg: DeploymentConfig{
				ComfyUIImage: "ghcr.io/your-org/comfyui:latest",
			},
			namespace:  "comfyui",
			wantMemory: PoolMemoryRequest,
			wantCPU:    PoolCPURequest,
			wantImage:  "ghcr.io/your-org/comfyui:latest",
			wantPVC:    "comfyui-models",
			wantVRAMGt: "32255",
			wantVRAMLt: "64512",
		},
		{
			// qwen-bf16 canonical: measured 2026-04-13.
			// Lower bound > 47615 excludes A100 40GB (40960);
			// upper bound < 95232 (47616 * 2) includes H100 80GB
			// (80550). H100 is the ONLY feasible node for this
			// pool in the current cluster — which is precisely
			// why the placement race on 2026-04-13 was fatal.
			name: "qwen bf16 pool (~46 GiB + margin)",
			spec: pool.PoolSpec{
				Name:        "qwen-bf16-cri",
				Checkpoints: []string{"qwen_image_edit_2511_bf16.safetensors"},
				Workflows:   []string{"component"},
				PeakVRAMMib: 47616,
				VRAMSource:  "measured-2026-04-13",
				PoolClass:   "critical",
				MinReplicas: 1,
				MaxReplicas: 3,
			},
			cfg: DeploymentConfig{
				ComfyUIImage: "ghcr.io/your-org/comfyui:v2",
				ModelsVolume: "fast-models",
			},
			namespace:  "prod",
			wantMemory: PoolMemoryRequest,
			wantCPU:    PoolCPURequest,
			wantImage:  "ghcr.io/your-org/comfyui:v2",
			wantPVC:    "fast-models",
			wantVRAMGt: "47615",
			wantVRAMLt: "95232",
		},
		{
			// Standard pool class: dev/eval traffic gets "standard"
			// KAI queue and priority class instead of "critical".
			name: "standard pool class (dev/eval)",
			spec: pool.PoolSpec{
				Name:        "flux1-dev-std",
				Checkpoints: []string{"flux1-dev.safetensors"},
				Workflows:   []string{"flux-lora-v2"},
				PeakVRAMMib: 29000,
				VRAMSource:  "estimated",
				PoolClass:   "standard",
				MinReplicas: 1,
				MaxReplicas: 3,
			},
			cfg: DeploymentConfig{
				ComfyUIImage: "ghcr.io/your-org/comfyui:latest",
			},
			namespace:  "comfyui",
			wantMemory: PoolMemoryRequest,
			wantCPU:    PoolCPURequest,
			wantImage:  "ghcr.io/your-org/comfyui:latest",
			wantPVC:    "comfyui-models",
			wantVRAMGt: "28999",
			wantVRAMLt: "58000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deploy := BuildDeployment(tt.spec, tt.cfg, tt.namespace)

			// Verify metadata.
			if deploy.Name != DeploymentName(tt.spec.Name) {
				t.Errorf("name = %q, want %q", deploy.Name, DeploymentName(tt.spec.Name))
			}
			if deploy.Namespace != tt.namespace {
				t.Errorf("namespace = %q, want %q", deploy.Namespace, tt.namespace)
			}

			// Verify dispatcher-private labels.
			wantLabels := map[string]string{
				LabelApp:       AppValue,
				LabelManagedBy: ManagedByValue,
				LabelPool:      tt.spec.Name,
			}
			if len(tt.spec.Checkpoints) > 0 {
				wantLabels[LabelCheckpoint] = firstCheckpointLabel(tt.spec.Checkpoints)
			}
			for k, v := range wantLabels {
				if deploy.Labels[k] != v {
					t.Errorf("label %q = %q, want %q", k, deploy.Labels[k], v)
				}
			}

			// Verify tcluster 014 workload labels are present on the Deployment.
			want014 := map[string]string{
				LabelKubernetesManagedBy: LabelKubernetesManagedByValue,
				LabelTClusterCluster:     LabelTClusterClusterValue,
				LabelTClusterComponent:   LabelTClusterComponentValue,
				LabelTClusterGPUWorkload: LabelTClusterGPUWorkloadTrue,
			}
			for k, v := range want014 {
				if deploy.Labels[k] != v {
					t.Errorf("tcluster 014 label %q = %q, want %q", k, deploy.Labels[k], v)
				}
			}
			// Dispatcher must not set gpu-arch — it's architecture-agnostic.
			if _, set := deploy.Labels["tcluster.jamandtea.net/gpu-arch"]; set {
				t.Error("dispatcher must not set gpu-arch label (architecture-agnostic per tcluster 015)")
			}

			// Verify selector is a subset of pod template labels.
			for k, v := range deploy.Spec.Selector.MatchLabels {
				podVal, ok := deploy.Spec.Template.Labels[k]
				if !ok {
					t.Errorf("selector label %q=%q not found in pod template labels", k, v)
				} else if podVal != v {
					t.Errorf("selector label %q=%q does not match pod template label %q=%q", k, v, k, podVal)
				}
			}

			// Verify pod template also carries the tcluster 014 labels.
			for k, v := range want014 {
				if deploy.Spec.Template.Labels[k] != v {
					t.Errorf("pod label %q = %q, want %q", k, deploy.Spec.Template.Labels[k], v)
				}
			}

			// Verify replicas.
			if *deploy.Spec.Replicas != tt.spec.MinReplicas {
				t.Errorf("replicas = %d, want %d", *deploy.Spec.Replicas, tt.spec.MinReplicas)
			}

			// Verify Recreate strategy. Pool Deployments must use
			// Recreate so rolling updates don't deadlock waiting
			// for a second VRAM-matching node that doesn't exist
			// (see BuildDeployment comment and tcluster 015 follow-up).
			if deploy.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
				t.Errorf("Strategy.Type = %q, want %q", deploy.Spec.Strategy.Type, appsv1.RecreateDeploymentStrategyType)
			}

			// Verify container.
			if len(deploy.Spec.Template.Spec.Containers) != 1 {
				t.Fatalf("expected 1 container, got %d", len(deploy.Spec.Template.Spec.Containers))
			}
			container := deploy.Spec.Template.Spec.Containers[0]

			if container.Image != tt.wantImage {
				t.Errorf("image = %q, want %q", container.Image, tt.wantImage)
			}

			// Verify GPU resources.
			gpuReq := container.Resources.Requests["nvidia.com/gpu"]
			if gpuReq.Cmp(resource.MustParse("1")) != 0 {
				t.Errorf("GPU request = %s, want 1", gpuReq.String())
			}
			gpuLim := container.Resources.Limits["nvidia.com/gpu"]
			if gpuLim.Cmp(resource.MustParse("1")) != 0 {
				t.Errorf("GPU limit = %s, want 1", gpuLim.String())
			}

			// Verify memory request matches the static constant.
			memReq := container.Resources.Requests[corev1.ResourceMemory]
			if memReq.Cmp(resource.MustParse(tt.wantMemory)) != 0 {
				t.Errorf("memory request = %s, want %s", memReq.String(), tt.wantMemory)
			}
			memLim := container.Resources.Limits[corev1.ResourceMemory]
			if memLim.Cmp(resource.MustParse(PoolMemoryLimit)) != 0 {
				t.Errorf("memory limit = %s, want %s", memLim.String(), PoolMemoryLimit)
			}

			// Verify CPU request.
			cpuReq := container.Resources.Requests[corev1.ResourceCPU]
			if cpuReq.Cmp(resource.MustParse(tt.wantCPU)) != 0 {
				t.Errorf("cpu request = %s, want %s", cpuReq.String(), tt.wantCPU)
			}
			// Verify NO CPU limit.
			if _, set := container.Resources.Limits[corev1.ResourceCPU]; set {
				t.Error("expected no CPU limit (tcluster 015 Decision 9)")
			}

			// Verify PVC.
			if len(deploy.Spec.Template.Spec.Volumes) != 1 {
				t.Fatalf("expected 1 volume, got %d", len(deploy.Spec.Template.Spec.Volumes))
			}
			vol := deploy.Spec.Template.Spec.Volumes[0]
			if vol.PersistentVolumeClaim == nil {
				t.Fatal("expected PVC volume source")
			}
			if vol.PersistentVolumeClaim.ClaimName != tt.wantPVC {
				t.Errorf("PVC claim = %q, want %q", vol.PersistentVolumeClaim.ClaimName, tt.wantPVC)
			}

			// Verify readiness probe.
			if container.ReadinessProbe == nil {
				t.Fatal("expected readiness probe")
			}
			if container.ReadinessProbe.HTTPGet == nil {
				t.Fatal("expected HTTP GET readiness probe")
			}
			if container.ReadinessProbe.HTTPGet.Path != "/system_stats" {
				t.Errorf("readiness path = %q, want /system_stats", container.ReadinessProbe.HTTPGet.Path)
			}

			// Default config: pool pods tolerate the preemptible taint
			// (exactly one toleration; the device plugin injects the
			// nvidia.com/gpu one itself).
			gotTolerations := deploy.Spec.Template.Spec.Tolerations
			if len(gotTolerations) != 1 {
				t.Fatalf("expected 1 toleration, got %d (%v)", len(gotTolerations), gotTolerations)
			}
			tol := gotTolerations[0]
			if tol.Key != NodeTaintPreemptibleKey {
				t.Errorf("toleration key = %q, want %q", tol.Key, NodeTaintPreemptibleKey)
			}
			if tol.Operator != corev1.TolerationOpExists {
				t.Errorf("toleration operator = %q, want Exists", tol.Operator)
			}
			if tol.Effect != corev1.TaintEffectNoSchedule {
				t.Errorf("toleration effect = %q, want NoSchedule", tol.Effect)
			}

			// Verify node selector is architecture-only (no custom cluster labels).
			ns := deploy.Spec.Template.Spec.NodeSelector
			if got := ns["kubernetes.io/arch"]; got != "amd64" {
				t.Errorf("node selector kubernetes.io/arch = %q, want amd64", got)
			}
			if _, set := ns["node.jamandtea.net/node-type"]; set {
				t.Error("node.jamandtea.net/node-type should not be set (removed per tcluster 014/015)")
			}

			// Verify Kai Scheduler integration. Queue and priority class
			// are derived from PoolSpec.PoolClass (defaults to "critical").
			if deploy.Spec.Template.Spec.SchedulerName != KaiSchedulerName {
				t.Errorf("schedulerName = %q, want %q", deploy.Spec.Template.Spec.SchedulerName, KaiSchedulerName)
			}
			wantPriority := KaiPriorityClassForPoolClass(tt.spec.PoolClass)
			if deploy.Spec.Template.Spec.PriorityClassName != wantPriority {
				t.Errorf("priorityClassName = %q, want %q", deploy.Spec.Template.Spec.PriorityClassName, wantPriority)
			}
			wantQueue := KaiQueueForPoolClass(tt.spec.PoolClass)
			if deploy.Spec.Template.Labels[LabelKaiQueue] != wantQueue {
				t.Errorf("pod label %q = %q, want %q", LabelKaiQueue, deploy.Spec.Template.Labels[LabelKaiQueue], wantQueue)
			}

			// Verify VRAM-aware node affinity. The affinity must
			// express a hard range on nvidia.com/gpu.memory:
			// Gt (peak-1) AND Lt (peak * vramTightFitMultiplier).
			// Both expressions must live in the same NodeSelectorTerm
			// so the scheduler ANDs them — splitting across terms
			// would OR them and break the upper bound.
			aff := deploy.Spec.Template.Spec.Affinity
			if aff == nil {
				t.Fatal("expected Affinity to be set")
			}
			if aff.NodeAffinity == nil {
				t.Fatal("expected NodeAffinity to be set")
			}
			req := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			if req == nil || len(req.NodeSelectorTerms) == 0 {
				t.Fatal("expected required node affinity on gpu.memory")
			}
			matchedGt := false
			matchedLt := false
			var gtTermIdx, ltTermIdx int
			for ti, term := range req.NodeSelectorTerms {
				for _, expr := range term.MatchExpressions {
					if expr.Key != NodeLabelGPUMemoryMiB {
						continue
					}
					switch expr.Operator {
					case corev1.NodeSelectorOpGt:
						if len(expr.Values) != 1 || expr.Values[0] != tt.wantVRAMGt {
							t.Errorf("gpu.memory Gt values = %v, want [%s]", expr.Values, tt.wantVRAMGt)
						}
						matchedGt = true
						gtTermIdx = ti
					case corev1.NodeSelectorOpLt:
						if len(expr.Values) != 1 || expr.Values[0] != tt.wantVRAMLt {
							t.Errorf("gpu.memory Lt values = %v, want [%s]", expr.Values, tt.wantVRAMLt)
						}
						matchedLt = true
						ltTermIdx = ti
					}
				}
			}
			if !matchedGt {
				t.Error("expected matchExpression on nvidia.com/gpu.memory with Gt operator")
			}
			if !matchedLt {
				t.Error("expected matchExpression on nvidia.com/gpu.memory with Lt operator (tight-fit upper bound)")
			}
			if matchedGt && matchedLt && gtTermIdx != ltTermIdx {
				t.Errorf("Gt and Lt expressions must be in the same NodeSelectorTerm (got term indices %d and %d); otherwise the scheduler ORs them and the upper bound is ineffective", gtTermIdx, ltTermIdx)
			}

			// Verify soft capacity-type preference.
			pref := aff.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			if len(pref) == 0 {
				t.Error("expected preferred node affinity on capacityType")
			} else {
				prefMatched := false
				for _, p := range pref {
					for _, expr := range p.Preference.MatchExpressions {
						if expr.Key == NodeLabelCapacityType && expr.Operator == corev1.NodeSelectorOpIn {
							prefMatched = true
							wantVals := map[string]bool{"CAPACITY_BLOCK": true, "ON_DEMAND": true}
							for _, v := range expr.Values {
								if !wantVals[v] {
									t.Errorf("unexpected capacityType preference value: %q", v)
								}
							}
						}
					}
				}
				if !prefMatched {
					t.Error("expected capacityType preference on Affinity")
				}
			}
		})
	}
}

func TestBuildDeployment_DefaultSchedulerAndNoPreemptible(t *testing.T) {
	ps := pool.PoolSpec{
		Name:        "qwen-fp8",
		Checkpoints: []string{"model.safetensors"},
		PoolClass:   "critical",
		MinReplicas: 1,
		PeakVRAMMib: 32256,
	}
	cfg := DeploymentConfig{
		ComfyUIImage:                 "example.com/comfyui:v1",
		Scheduler:                    SchedulerDefault,
		DisablePreemptibleToleration: true,
	}
	deploy := BuildDeployment(ps, cfg, "comfyui")
	spec := deploy.Spec.Template.Spec
	if spec.SchedulerName != "" {
		t.Errorf("schedulerName = %q, want empty (default scheduler)", spec.SchedulerName)
	}
	if spec.PriorityClassName != "" {
		t.Errorf("priorityClassName = %q, want empty", spec.PriorityClassName)
	}
	if _, set := deploy.Spec.Template.Labels[LabelKaiQueue]; set {
		t.Errorf("%s label should not be set with the default scheduler", LabelKaiQueue)
	}
	if len(spec.Tolerations) != 0 {
		t.Errorf("expected no tolerations, got %v", spec.Tolerations)
	}
}

func TestBuildDeployment_CheckpointTruncation(t *testing.T) {
	longCheckpoint := "this-is-a-very-long-checkpoint-name-that-exceeds-sixty-three-characters-limit.safetensors"
	ps := pool.PoolSpec{
		Name:        "long-cp",
		Checkpoints: []string{longCheckpoint},
		PeakVRAMMib: 24000,
		MinReplicas: 1,
		MaxReplicas: 1,
	}
	cfg := DeploymentConfig{ComfyUIImage: "img:latest"}

	deploy := BuildDeployment(ps, cfg, "default")

	cpLabel := deploy.Labels[LabelCheckpoint]
	if len(cpLabel) > 63 {
		t.Errorf("checkpoint label length = %d, want <= 63", len(cpLabel))
	}
	// Should be sanitized: no slashes, no extension, max 63 chars
	if cpLabel == "" {
		t.Error("checkpoint label should not be empty")
	}
}

func TestBuildDeployment_NoCheckpoints(t *testing.T) {
	ps := pool.PoolSpec{
		Name:        "empty-cp",
		Checkpoints: nil,
		PeakVRAMMib: 24000,
		MinReplicas: 1,
		MaxReplicas: 1,
	}
	cfg := DeploymentConfig{ComfyUIImage: "img:latest"}

	deploy := BuildDeployment(ps, cfg, "default")

	if _, ok := deploy.Labels[LabelCheckpoint]; ok {
		t.Error("expected no checkpoint label when checkpoints list is empty")
	}
}

func TestBuildDeployment_ZeroPeakVRAMReturnsNilAffinity(t *testing.T) {
	// Defensive: if a pool somehow reaches the builder with PeakVRAMMib == 0,
	// affinity should be nil rather than emit a nonsensical "Gt -1" filter.
	// This also safely sidesteps the tight-fit upper bound, which would
	// otherwise compute to 0 and exclude every node.
	ps := pool.PoolSpec{
		Name:        "bad",
		Checkpoints: []string{"x.safetensors"},
		PeakVRAMMib: 0,
		MinReplicas: 1,
		MaxReplicas: 1,
	}
	cfg := DeploymentConfig{ComfyUIImage: "img:latest"}
	deploy := BuildDeployment(ps, cfg, "default")
	if deploy.Spec.Template.Spec.Affinity != nil {
		t.Error("expected nil affinity for zero peak VRAM, got non-nil")
	}
}

// TestBuildPoolAffinity_PreventsPlacementRace is the regression test for the
// 2026-04-13 incident where the qwen-bf16 pool was stuck Pending for 60+
// minutes because the qwen-fp8 pool had squatted on the cluster's only H100
// node. Both pools were recreated simultaneously during the dispatcher
// sha-a04dc26 → sha-e832a39 rollout (which introduced the Recreate pool
// strategy); the scheduler broke the tie by placing fp8 on H100, leaving
// bf16 — which has H100 as its ONLY feasible node — with nowhere to go.
//
// The fix is a hard upper bound on nvidia.com/gpu.memory: with
// vramTightFitMultiplier = 2, a pool with peak P cannot land on a node
// whose gpu.memory label is >= 2*P. This test pins the canonical values
// used in the incident and asserts node-feasibility by running the
// exact operator comparison the scheduler would run.
func TestBuildPoolAffinity_PreventsPlacementRace(t *testing.T) {
	// Canonical GPU tier labels (nvidia.com/gpu.memory in MiB, as
	// emitted by the NVIDIA GPU Operator auto-labeler).
	const (
		a100_40GB = 40960
		h100_80GB = 80550
	)

	tests := []struct {
		name        string
		peakVRAMMib int
		// Expected feasibility per GPU tier. true = pod can schedule.
		a100Feasible bool
		h100Feasible bool
	}{
		{
			// qwen-fp8: without the fix, fp8 is feasible on both
			// tiers and the scheduler is free to place it on H100,
			// starving bf16. With the fix, H100 is excluded by the
			// upper bound — this is the whole point.
			name:         "qwen-fp8 tight-fits A100, excludes H100",
			peakVRAMMib:  32256,
			a100Feasible: true,
			h100Feasible: false,
		},
		{
			// qwen-bf16: A100 is too small (lower bound excludes);
			// H100 fits comfortably under the 95232 upper bound.
			name:         "qwen-bf16 excludes A100, tight-fits H100",
			peakVRAMMib:  47616,
			a100Feasible: false,
			h100Feasible: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aff := buildPoolAffinity(tt.peakVRAMMib)
			if aff == nil || aff.NodeAffinity == nil {
				t.Fatal("expected non-nil affinity with NodeAffinity set")
			}
			req := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			if req == nil || len(req.NodeSelectorTerms) != 1 {
				t.Fatalf("expected exactly 1 NodeSelectorTerm, got %v", req)
			}

			// Extract the Gt and Lt expressions on gpu.memory from
			// the single term. Both must be present and parseable.
			var gtThreshold, ltThreshold int
			var gotGt, gotLt bool
			for _, expr := range req.NodeSelectorTerms[0].MatchExpressions {
				if expr.Key != NodeLabelGPUMemoryMiB {
					continue
				}
				if len(expr.Values) != 1 {
					t.Fatalf("expr %v: expected 1 value, got %d", expr.Operator, len(expr.Values))
				}
				v, err := strconv.Atoi(expr.Values[0])
				if err != nil {
					t.Fatalf("expr %v: non-integer value %q: %v", expr.Operator, expr.Values[0], err)
				}
				switch expr.Operator {
				case corev1.NodeSelectorOpGt:
					gtThreshold = v
					gotGt = true
				case corev1.NodeSelectorOpLt:
					ltThreshold = v
					gotLt = true
				}
			}
			if !gotGt || !gotLt {
				t.Fatalf("expected both Gt and Lt on %s; got Gt=%v Lt=%v", NodeLabelGPUMemoryMiB, gotGt, gotLt)
			}

			// Sanity: with vramTightFitMultiplier = 2 and any
			// positive peak, upper bound strictly exceeds lower.
			if ltThreshold <= gtThreshold {
				t.Errorf("upper bound (%d) must exceed lower bound (%d); filter would be infeasible", ltThreshold, gtThreshold)
			}

			// Verify the exact constant values computed by the
			// builder. This locks the math — if someone changes
			// vramTightFitMultiplier without thinking, this test
			// makes them update the expected values here too.
			wantGt := tt.peakVRAMMib - 1
			wantLt := tt.peakVRAMMib * vramTightFitMultiplier
			if gtThreshold != wantGt {
				t.Errorf("Gt threshold = %d, want %d (peak-1)", gtThreshold, wantGt)
			}
			if ltThreshold != wantLt {
				t.Errorf("Lt threshold = %d, want %d (peak*%d)", ltThreshold, wantLt, vramTightFitMultiplier)
			}

			// Run the scheduler's feasibility check for each GPU
			// tier by comparing its gpu.memory label against both
			// bounds (the operators are exclusive on both sides,
			// as implemented in k8s matchExpressions).
			feasible := func(gpuMemMiB int) bool {
				return gpuMemMiB > gtThreshold && gpuMemMiB < ltThreshold
			}
			if got := feasible(a100_40GB); got != tt.a100Feasible {
				t.Errorf("A100 40GB (gpu.memory=%d) feasibility = %v, want %v", a100_40GB, got, tt.a100Feasible)
			}
			if got := feasible(h100_80GB); got != tt.h100Feasible {
				t.Errorf("H100 80GB (gpu.memory=%d) feasibility = %v, want %v", h100_80GB, got, tt.h100Feasible)
			}
		})
	}
}

func TestBuildHeadlessService(t *testing.T) {
	tests := []struct {
		name      string
		spec      pool.PoolSpec
		namespace string
	}{
		{
			name: "basic service",
			spec: pool.PoolSpec{
				Name:        "sdxl",
				Checkpoints: []string{"sd_xl_base_1.0.safetensors"},
				PeakVRAMMib: 12000,
				MinReplicas: 1,
				MaxReplicas: 3,
			},
			namespace: "comfyui",
		},
		{
			name: "different namespace",
			spec: pool.PoolSpec{
				Name:        "flux",
				Checkpoints: []string{"flux1-dev.safetensors"},
				PeakVRAMMib: 40000,
				MinReplicas: 2,
				MaxReplicas: 5,
			},
			namespace: "prod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := BuildHeadlessService(tt.spec, tt.namespace)

			// Verify metadata.
			if svc.Name != ServiceName(tt.spec.Name) {
				t.Errorf("name = %q, want %q", svc.Name, ServiceName(tt.spec.Name))
			}
			if svc.Namespace != tt.namespace {
				t.Errorf("namespace = %q, want %q", svc.Namespace, tt.namespace)
			}

			// Verify headless (clusterIP: None).
			if svc.Spec.ClusterIP != corev1.ClusterIPNone {
				t.Errorf("clusterIP = %q, want %q", svc.Spec.ClusterIP, corev1.ClusterIPNone)
			}

			// Verify dispatcher labels.
			wantLabels := map[string]string{
				LabelApp:                 AppValue,
				LabelManagedBy:           ManagedByValue,
				LabelPool:                tt.spec.Name,
				LabelKubernetesManagedBy: LabelKubernetesManagedByValue,
				LabelTClusterCluster:     LabelTClusterClusterValue,
				LabelTClusterComponent:   LabelTClusterComponentValue,
				LabelTClusterGPUWorkload: LabelTClusterGPUWorkloadTrue,
			}
			for k, v := range wantLabels {
				if svc.Labels[k] != v {
					t.Errorf("label %q = %q, want %q", k, svc.Labels[k], v)
				}
			}

			// Verify selector.
			wantSelector := map[string]string{
				LabelManagedBy: ManagedByValue,
				LabelPool:      tt.spec.Name,
			}
			for k, v := range wantSelector {
				if svc.Spec.Selector[k] != v {
					t.Errorf("selector %q = %q, want %q", k, svc.Spec.Selector[k], v)
				}
			}

			// Verify port.
			if len(svc.Spec.Ports) != 1 {
				t.Fatalf("expected 1 port, got %d", len(svc.Spec.Ports))
			}
			port := svc.Spec.Ports[0]
			if port.Port != comfyuiPort {
				t.Errorf("port = %d, want %d", port.Port, comfyuiPort)
			}
			if port.TargetPort.IntVal != comfyuiPort {
				t.Errorf("targetPort = %d, want %d", port.TargetPort.IntVal, comfyuiPort)
			}
			if port.Protocol != corev1.ProtocolTCP {
				t.Errorf("protocol = %q, want %q", port.Protocol, corev1.ProtocolTCP)
			}
		})
	}
}
