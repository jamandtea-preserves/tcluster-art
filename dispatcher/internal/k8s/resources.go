// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// NodeTaintPreemptibleKey is the taint key carried by preemptible GPU nodes
// on the reference cluster. Pool pods tolerate it unless
// DeploymentConfig.DisablePreemptibleToleration is set
// (POOL_TOLERATE_PREEMPTIBLE=false). The design in tcluster 015 Decision 5 keeps
// critical pools off preemptible capacity; tolerating the taint trades that
// reliability for availability when reserved GPUs are scarce.
const NodeTaintPreemptibleKey = "node.jamandtea.net/preemptible"

const (
	// LabelManagedBy identifies resources managed by the dispatcher.
	LabelManagedBy = "comfyui.jamandtea.net/managed-by"
	// LabelPool identifies which pool a resource belongs to.
	LabelPool = "comfyui.jamandtea.net/pool"
	// LabelCheckpoint records the primary checkpoint loaded by the pool.
	LabelCheckpoint = "comfyui.jamandtea.net/checkpoint"
	// LabelApp is the standard Kubernetes app name label.
	LabelApp = "app.kubernetes.io/name"

	// ManagedByValue is the value used for the dispatcher-internal
	// managed-by label. This is the dispatcher's private provenance
	// marker, distinct from the tcluster 014 cluster-wide
	// app.kubernetes.io/managed-by label (which the dispatcher also sets
	// to "dynamic" via LabelKubernetesManagedByValue below).
	ManagedByValue = "dispatcher"
	// AppValue is the value used for the app name label.
	AppValue = "comfyui"

	// LabelKaiQueue is the Kai Scheduler queue label. Per tcluster design doc 015
	// Decision 6, pool pods go on the "critical" queue (renamed from
	// "production" by tcluster 014).
	LabelKaiQueue = "kai.scheduler/queue"
	// KaiQueueValue is the queue name used for pool-pod workloads.
	KaiQueueValue = "critical"
	// KaiSchedulerName is the scheduler name for Kai Scheduler.
	KaiSchedulerName = "kai-scheduler"
	// KaiPriorityClassName is the priority class for pool pods. Renamed
	// from "prod-serving" to "critical" by tcluster 014/015 Decision 5.
	KaiPriorityClassName = "critical"

	// tcluster 014 workload label schema (see tcluster design doc 014 §Labels). All
	// dispatcher-created resources carry these to let the cluster identify
	// dynamically-created pool workloads for cost / operational tooling.
	// The dispatcher is architecture-agnostic by design (tcluster 015 Decision 3),
	// so it does NOT set tcluster.jamandtea.net/gpu-arch.
	LabelKubernetesManagedBy      = "app.kubernetes.io/managed-by"
	LabelKubernetesManagedByValue = "dynamic"
	LabelTClusterCluster          = "tcluster.jamandtea.net/cluster"
	LabelTClusterClusterValue     = "dev"
	LabelTClusterComponent        = "tcluster.jamandtea.net/component"
	// Pool pods serve image-generation inference traffic; "inference" is
	// the correct tcluster 014 component value. "workflow" is reserved for Argo
	// Workflow jobs like LoRA training.
	LabelTClusterComponentValue  = "inference"
	LabelTClusterGPUWorkload     = "tcluster.jamandtea.net/gpu-workload"
	LabelTClusterGPUWorkloadTrue = "true"

	// NodeLabelGPUMemoryMiB is the NVIDIA GPU Operator auto-label whose
	// value is the per-GPU VRAM in MiB. Used as the hard node affinity
	// filter for pool pods — see tcluster design doc 015 Decision 3. Applied as
	// a range: Gt (peak-1) AND Lt (peak * vramTightFitMultiplier).
	NodeLabelGPUMemoryMiB = "nvidia.com/gpu.memory"
	// NodeLabelCapacityType is the EKS capacity-type auto-label. Pool
	// pods soft-prefer CAPACITY_BLOCK / ON_DEMAND over SPOT.
	NodeLabelCapacityType = "eks.amazonaws.com/capacityType"

	// vramTightFitMultiplier bounds the VRAM-aware node affinity from
	// above. A pool with peak VRAM P is restricted to nodes whose
	// nvidia.com/gpu.memory label is strictly less than
	// P * vramTightFitMultiplier. Combined with the existing Gt (P-1)
	// lower bound, this creates a hard range on nvidia.com/gpu.memory
	// — the two expressions in the same matchExpressions list are
	// ANDed by the k8s scheduler.
	//
	// Why 2: 100% headroom on measured peak. With current GPU tiers
	// this cleanly separates pools onto the right hardware:
	//
	//   pool         peak    upper (peak*2)   A100 40GB (40960)   H100 80GB (80550)
	//   qwen-fp8    32256        64512           feasible            EXCLUDED
	//   qwen-bf16   47616        95232           EXCLUDED            feasible
	//
	// Without this upper bound, the qwen-fp8 pool can land on H100
	// (which satisfies its lower bound), starving the qwen-bf16 pool
	// that has H100 as its ONLY feasible node. Observed 2026-04-13
	// during simultaneous Recreate-strategy pool rollouts — bf16
	// stuck Pending 60+ min; manual cordon-and-relocate workaround
	// was applied but is not a real fix.
	//
	// Failure mode: if a future pool declares peak_vram_mib larger
	// than the largest GPU in the cluster, the filter becomes
	// infeasible and the pod stays Pending. This is the intended
	// signal — a clear operator alert is strictly better than silent
	// oversubscription onto a GPU that will OOM at inference time.
	//
	// Revisit this constant if new GPU SKUs are added that it doesn't
	// separate cleanly (e.g., a 60GB tier that fp8 could share with
	// bf16 without blocking it — in which case a different multiplier
	// might be desirable).
	vramTightFitMultiplier = 2

	// Pool-pod CPU / memory requests are static (tcluster 015 Decision 9). The
	// old tier-based resourcesForTier() was cargo-culted from a Karpenter
	// pattern that no longer applies — pool pods on an H100 don't use
	// more host memory than the same pool on an L40S, because the
	// workload sits in VRAM, not RAM. Measured memory usage on both
	// running pool pods is ~8-12 GiB RSS; 16 GiB request with 24 GiB
	// limit leaves safe headroom. CPU intentionally has no limit —
	// CPU throttling on ComfyUI has been problematic in the past.
	PoolCPURequest    = "2"
	PoolMemoryRequest = "16Gi"
	PoolMemoryLimit   = "24Gi"

	comfyuiPort = 8188

	// Provenance annotations — carry the full, untruncated information
	// that the short K8s resource name may lose. Use these for debugging
	// and tracing pool identity back to its source checkpoint/workflow.
	AnnotationCheckpoint = "comfyui.jamandtea.net/checkpoint-source"
	AnnotationPoolClass  = "comfyui.jamandtea.net/pool-class"
	AnnotationWorkflows  = "comfyui.jamandtea.net/workflows"
)

// KaiQueueForPoolClass returns the KAI scheduler queue name for a pool
// class. The pool_class value maps 1:1 to the queue name. An empty value
// defaults to "critical" for backward compatibility.
func KaiQueueForPoolClass(poolClass string) string {
	if poolClass == "" {
		return "critical"
	}
	return poolClass
}

// KaiPriorityClassForPoolClass returns the K8s PriorityClassName for a
// pool class. Currently a 1:1 mapping with the queue name.
func KaiPriorityClassForPoolClass(poolClass string) string {
	if poolClass == "" {
		return "critical"
	}
	return poolClass
}

// DeploymentConfig holds configuration needed to build a Deployment spec
// that is not part of the PoolSpec itself.
type DeploymentConfig struct {
	ComfyUIImage string
	ModelsVolume string // PVC name; defaults to "comfyui-models" if empty.

	// Scheduler selects how pool pods are scheduled. "" or SchedulerKAI
	// sets schedulerName, the KAI queue label and a PriorityClass per
	// pool class (the PriorityClasses must exist). SchedulerDefault uses
	// the cluster's default scheduler with none of those fields.
	Scheduler string

	// DisablePreemptibleToleration stops pool pods from tolerating the
	// NodeTaintPreemptibleKey taint. The zero value keeps the toleration.
	DisablePreemptibleToleration bool
}

// Scheduler modes for DeploymentConfig.Scheduler (env POOL_SCHEDULER).
const (
	SchedulerKAI     = "kai"
	SchedulerDefault = "default"
)

// usesKAI reports whether pool pods should carry KAI scheduler fields.
func (c DeploymentConfig) usesKAI() bool {
	return c.Scheduler == "" || c.Scheduler == SchedulerKAI
}

// ResourcePrefix is the short prefix applied to all dispatcher-managed
// K8s Deployment and Service names. Chosen to be findable via label
// selectors and kubectl filtering while leaving maximum room for the
// pool name within the 63-character K8s name limit.
//
// History: was "comfyui-pool-" (13 chars) which left only 50 chars for
// pool name + class suffix. The Flux 2 Klein 4B checkpoint produced a
// 72-char service name that K8s rejected (2026-05-08 incident). Shortened
// to "cfy-" (4 chars) to give pool names 59 chars of budget. The full
// provenance is preserved in annotations (see AnnotationCheckpoint et al).
const ResourcePrefix = "cfy-"

// DeploymentName returns the canonical Deployment name for a pool.
func DeploymentName(poolName string) string {
	return ResourcePrefix + poolName
}

// ServiceName returns the canonical headless Service name for a pool.
func ServiceName(poolName string) string {
	return ResourcePrefix + poolName
}

// BuildDeployment constructs a Kubernetes Deployment for the given PoolSpec.
func BuildDeployment(ps pool.PoolSpec, cfg DeploymentConfig, namespace string) *appsv1.Deployment {
	modelsVolume := cfg.ModelsVolume
	if modelsVolume == "" {
		modelsVolume = "comfyui-models"
	}

	checkpoint := firstCheckpointLabel(ps.Checkpoints)
	name := DeploymentName(ps.Name)

	// Provenance annotations preserve the full, untruncated source
	// information that the compact K8s resource name may have lost
	// during sanitization/truncation. Use these when debugging pool
	// identity or tracing back to the originating checkpoint/workflow.
	annotations := map[string]string{
		AnnotationPoolClass: ps.PoolClass,
		AnnotationWorkflows: strings.Join(ps.Workflows, ","),
	}
	if len(ps.Checkpoints) > 0 {
		annotations[AnnotationCheckpoint] = strings.Join(ps.Checkpoints, ",")
	}

	// Top-level object labels — applied to Deployment, Service, and used
	// as base for pod template labels. Includes both the dispatcher's
	// private provenance labels (comfyui.jamandtea.net/*) and tcluster 014's
	// cluster-wide workload schema (tcluster.jamandtea.net/* and
	// app.kubernetes.io/managed-by=dynamic).
	allLabels := map[string]string{
		LabelApp:                 AppValue,
		LabelManagedBy:           ManagedByValue,
		LabelPool:                ps.Name,
		LabelKubernetesManagedBy: LabelKubernetesManagedByValue,
		LabelTClusterCluster:     LabelTClusterClusterValue,
		LabelTClusterComponent:   LabelTClusterComponentValue,
		LabelTClusterGPUWorkload: LabelTClusterGPUWorkloadTrue,
	}
	if checkpoint != "" {
		allLabels[LabelCheckpoint] = checkpoint
	}

	// Selector labels are the minimal set used for matching. Must be a
	// subset of pod-template labels and must be immutable across Updates
	// (Kubernetes rejects selector changes on existing Deployments).
	// Keep this set narrow — it references only the dispatcher's private
	// pool identifier.
	selectorLabels := map[string]string{
		LabelManagedBy: ManagedByValue,
		LabelPool:      ps.Name,
	}

	// Pod template labels include everything from allLabels plus the KAI
	// queue label (which steers KAI Scheduler per pool class — "critical"
	// for production, "standard" for dev/eval, per tcluster design doc 015).
	// Deployments don't need the kai.scheduler/queue label on their own
	// metadata — it's a pod-level concern.
	podLabels := make(map[string]string, len(allLabels)+1)
	for k, v := range allLabels {
		podLabels[k] = v
	}
	schedulerName, priorityClassName := "", ""
	if cfg.usesKAI() {
		podLabels[LabelKaiQueue] = KaiQueueForPoolClass(ps.PoolClass)
		schedulerName = KaiSchedulerName
		priorityClassName = KaiPriorityClassForPoolClass(ps.PoolClass)
	}

	replicas := ps.MinReplicas

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      allLabels,
			Annotations: annotations,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			// Recreate strategy, not RollingUpdate. Pool Deployments
			// are single-replica in the common case and target a
			// single-hardware-type node via hard VRAM nodeAffinity
			// (tcluster 015 Decision 3). When there is exactly one node that
			// satisfies the affinity (e.g., one H100 for the bf16
			// pool), RollingUpdate deadlocks: maxSurge=25% rounds to
			// 1 on a 1-replica deployment, so k8s tries to admit a
			// new pod before evicting the old one, the new pod stays
			// Pending because the only H100 is already occupied, and
			// the reconcile loop retries forever. Recreate kills the
			// old pod first, then schedules the new one.
			//
			// Even for pools that grow past 1 replica, Recreate is
			// the right default: KEDA scales pool replicas directly
			// via spec.replicas (not template changes), so this
			// strategy only fires on template drift (image bumps,
			// label / affinity changes), which is already disruptive
			// and infrequent. A brief availability dip during template
			// updates is an acceptable trade against chronic deadlock.
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RecreateDeploymentStrategyType,
			},
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
				},
				Spec: corev1.PodSpec{
					SchedulerName:     schedulerName,
					PriorityClassName: priorityClassName,
					// Node selector is architecture-only. Per tcluster 014's
					// cleanup, no custom node.jamandtea.net/* labels
					// exist for the dispatcher to match. VRAM
					// filtering is expressed via Affinity below.
					NodeSelector: map[string]string{
						"kubernetes.io/arch": "amd64",
					},
					Affinity: buildPoolAffinity(ps.PeakVRAMMib),
					// Tolerations. The device plugin admission controller
					// auto-injects a toleration for nvidia.com/gpu:NoSchedule
					// when a pod requests nvidia.com/gpu: 1, so we don't
					// emit that manually.
					//
					// Pool pods also tolerate the preemptible taint
					// unless cfg.DisablePreemptibleToleration is set.
					Tolerations: buildPoolTolerations(cfg),
					Containers: []corev1.Container{
						{
							Name:  "comfyui",
							Image: cfg.ComfyUIImage,
							Env: []corev1.EnvVar{
								{
									Name:  "COMFYUI_MODE",
									Value: "api",
								},
							},
							Ports: []corev1.ContainerPort{
								{
									ContainerPort: comfyuiPort,
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"nvidia.com/gpu":      resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse(PoolMemoryRequest),
									corev1.ResourceCPU:    resource.MustParse(PoolCPURequest),
								},
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":      resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse(PoolMemoryLimit),
									// No CPU limit — CPU throttling
									// on ComfyUI has caused perf
									// regressions. See tcluster 015 Decision 9.
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path: "/system_stats",
										Port: intstr.FromInt32(comfyuiPort),
									},
								},
								InitialDelaySeconds: 30,
								PeriodSeconds:       10,
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "models",
									MountPath: "/models",
								},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "models",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: modelsVolume,
								},
							},
						},
					},
				},
			},
		},
	}
}

// buildPoolAffinity constructs a *corev1.Affinity that restricts a pool pod
// to nodes whose nvidia.com/gpu.memory label falls in the half-open range
// (peakVRAMMib - 1, peakVRAMMib * vramTightFitMultiplier), expressed as
// sibling Gt and Lt expressions in the same matchExpressions list (ANDed
// by the scheduler). The lower bound prevents OOM; the upper bound
// prevents a small-VRAM pool from squatting on a large-VRAM node that
// another pool needs — see the vramTightFitMultiplier constant for the
// incident history and math. The builder also soft-prefers reserved
// capacity (CAPACITY_BLOCK or ON_DEMAND) over spot.
//
// The integer-comparison trick is the idiomatic way to express ">=" / "<"
// in a k8s nodeSelectorRequirement: matchExpressions supports Gt and Lt
// on integer-parseable string values as of k8s 1.26+, but has no Gte/Lte.
//
// See tcluster design doc 015 Decisions 3 and 4.
func buildPoolAffinity(peakVRAMMib int) *corev1.Affinity {
	if peakVRAMMib <= 0 {
		// Defensive: a pool with no declared peak VRAM should never
		// reach the builder (the policy layer filters unannotated
		// workflows out). Return nil affinity so the caller at least
		// gets a valid PodSpec, even if scheduling is unconstrained.
		// This also safely sidesteps the tight-fit upper bound, which
		// would compute to 0 here and exclude every node.
		return nil
	}
	vramLowerBound := strconv.Itoa(peakVRAMMib - 1)
	vramUpperBound := strconv.Itoa(peakVRAMMib * vramTightFitMultiplier)
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						// Two expressions ANDed by the scheduler:
						// gpu.memory must be in the half-open range
						// (peak-1, peak*vramTightFitMultiplier).
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      NodeLabelGPUMemoryMiB,
								Operator: corev1.NodeSelectorOpGt,
								Values:   []string{vramLowerBound},
							},
							{
								Key:      NodeLabelGPUMemoryMiB,
								Operator: corev1.NodeSelectorOpLt,
								Values:   []string{vramUpperBound},
							},
						},
					},
				},
			},
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
				{
					Weight: 50,
					Preference: corev1.NodeSelectorTerm{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      NodeLabelCapacityType,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"CAPACITY_BLOCK", "ON_DEMAND"},
							},
						},
					},
				},
			},
		},
	}
}

// buildPoolTolerations returns the tolerations attached to every pool pod.
//
// The device plugin admission controller auto-injects the
// nvidia.com/gpu:NoSchedule toleration when a container requests
// nvidia.com/gpu: 1, so that one is never emitted here.
//
// By default the pod also tolerates NodeTaintPreemptibleKey, so pools can
// fall back to preemptible GPU nodes when no reserved node fits their VRAM
// range. With cfg.DisablePreemptibleToleration set it returns nil, which is
// the tcluster 015 Decision 5 baseline: pool pods stay off preemptible nodes.
func buildPoolTolerations(cfg DeploymentConfig) []corev1.Toleration {
	if cfg.DisablePreemptibleToleration {
		return nil
	}
	return []corev1.Toleration{
		{
			Key:      NodeTaintPreemptibleKey,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}
}

// BuildHeadlessService constructs a headless Service for the given PoolSpec.
func BuildHeadlessService(ps pool.PoolSpec, namespace string) *corev1.Service {
	name := ServiceName(ps.Name)
	clusterIPNone := corev1.ClusterIPNone

	serviceAnnotations := map[string]string{
		AnnotationPoolClass: ps.PoolClass,
		AnnotationWorkflows: strings.Join(ps.Workflows, ","),
	}
	if len(ps.Checkpoints) > 0 {
		serviceAnnotations[AnnotationCheckpoint] = strings.Join(ps.Checkpoints, ",")
	}

	serviceLabels := map[string]string{
		LabelApp:                 AppValue,
		LabelManagedBy:           ManagedByValue,
		LabelPool:                ps.Name,
		LabelKubernetesManagedBy: LabelKubernetesManagedByValue,
		LabelTClusterCluster:     LabelTClusterClusterValue,
		LabelTClusterComponent:   LabelTClusterComponentValue,
		LabelTClusterGPUWorkload: LabelTClusterGPUWorkloadTrue,
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      serviceLabels,
			Annotations: serviceAnnotations,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIPNone,
			Selector: map[string]string{
				LabelManagedBy: ManagedByValue,
				LabelPool:      ps.Name,
			},
			Ports: []corev1.ServicePort{
				{
					Port:       comfyuiPort,
					TargetPort: intstr.FromInt32(comfyuiPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

// firstCheckpointLabel returns the first checkpoint name from the list,
// truncated to 63 characters to comply with Kubernetes label value limits.
// Returns empty string if no checkpoints are defined.
// invalidLabelChars matches characters not allowed in K8s label values.
var invalidLabelChars = regexp.MustCompile(`[^a-zA-Z0-9_.\-]`)

func firstCheckpointLabel(checkpoints []string) string {
	if len(checkpoints) == 0 {
		return ""
	}
	cp := checkpoints[0]
	// Strip directory prefix and extension for a cleaner label.
	if idx := strings.LastIndex(cp, "/"); idx >= 0 {
		cp = cp[idx+1:]
	}
	cp = strings.TrimSuffix(cp, ".safetensors")
	cp = strings.TrimSuffix(cp, ".ckpt")
	// Replace any remaining invalid characters.
	cp = invalidLabelChars.ReplaceAllString(cp, "-")
	cp = strings.Trim(cp, "-._")
	if len(cp) > 63 {
		cp = cp[:63]
	}
	cp = strings.TrimRight(cp, "-._")
	return cp
}
