// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Reconciler drives Kubernetes resources toward the desired pool state.
type Reconciler struct {
	client    *Client
	deployCfg DeploymentConfig
	logger    *slog.Logger
}

// NewReconciler creates a Reconciler that will manage Deployments and Services
// in the client's namespace.
func NewReconciler(client *Client, deployCfg DeploymentConfig, logger *slog.Logger) *Reconciler {
	return &Reconciler{
		client:    client,
		deployCfg: deployCfg,
		logger:    logger,
	}
}

// Reconcile compares the desired pool specs against the actual Kubernetes
// resources and creates, updates, or deletes Deployments and Services to
// converge toward the desired state. It returns the list of active pool names.
func (r *Reconciler) Reconcile(ctx context.Context, desired []pool.PoolSpec) ([]string, error) {
	ns := r.client.Namespace
	labelSelector := LabelManagedBy + "=" + ManagedByValue

	// List existing deployments managed by the dispatcher.
	existingDeploys, err := r.client.Clientset.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("listing deployments: %w", err)
	}

	// List existing services managed by the dispatcher.
	existingServices, err := r.client.Clientset.CoreV1().Services(ns).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("listing services: %w", err)
	}

	// Build maps of actual state.
	actualDeploys := make(map[string]*appsv1.Deployment, len(existingDeploys.Items))
	for i := range existingDeploys.Items {
		d := &existingDeploys.Items[i]
		poolName := d.Labels[LabelPool]
		if poolName != "" {
			actualDeploys[poolName] = d
		}
	}

	actualServices := make(map[string]*corev1.Service, len(existingServices.Items))
	for i := range existingServices.Items {
		s := &existingServices.Items[i]
		poolName := s.Labels[LabelPool]
		if poolName != "" {
			actualServices[poolName] = s
		}
	}

	// Build map of desired state.
	desiredMap := make(map[string]pool.PoolSpec, len(desired))
	for _, ps := range desired {
		desiredMap[ps.Name] = ps
	}

	var activeNames []string

	// CREATE and UPDATE: iterate over desired pools.
	for _, ps := range desired {
		activeNames = append(activeNames, ps.Name)

		if err := r.reconcileDeployment(ctx, ps, actualDeploys[ps.Name]); err != nil {
			return nil, fmt.Errorf("reconciling deployment for pool %q: %w", ps.Name, err)
		}

		if err := r.reconcileService(ctx, ps, actualServices[ps.Name]); err != nil {
			return nil, fmt.Errorf("reconciling service for pool %q: %w", ps.Name, err)
		}
	}

	// DELETE: remove pools that are no longer desired.
	for poolName := range actualDeploys {
		if _, wanted := desiredMap[poolName]; !wanted {
			if err := r.deleteDeployment(ctx, poolName); err != nil {
				return nil, fmt.Errorf("deleting deployment for pool %q: %w", poolName, err)
			}
		}
	}

	for poolName := range actualServices {
		if _, wanted := desiredMap[poolName]; !wanted {
			if err := r.deleteService(ctx, poolName); err != nil {
				return nil, fmt.Errorf("deleting service for pool %q: %w", poolName, err)
			}
		}
	}

	return activeNames, nil
}

// reconcileDeployment creates or updates a Deployment for the given pool spec.
func (r *Reconciler) reconcileDeployment(ctx context.Context, ps pool.PoolSpec, existing *appsv1.Deployment) error {
	desired := BuildDeployment(ps, r.deployCfg, r.client.Namespace)

	if existing == nil {
		r.logger.Info("creating deployment",
			"pool", ps.Name,
			"name", desired.Name,
			"peak_vram_mib", ps.PeakVRAMMib,
			"vram_source", ps.VRAMSource,
		)
		_, err := r.client.Clientset.AppsV1().Deployments(r.client.Namespace).Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating deployment: %w", err)
		}
		return nil
	}

	if reason, needs := deploymentNeedsUpdate(existing, desired); needs {
		r.logger.Info("updating deployment",
			"pool", ps.Name,
			"name", desired.Name,
			"reason", reason,
			"peak_vram_mib", ps.PeakVRAMMib,
			"vram_source", ps.VRAMSource,
		)
		// Preserve the resource version for the update.
		desired.ResourceVersion = existing.ResourceVersion
		_, err := r.client.Clientset.AppsV1().Deployments(r.client.Namespace).Update(ctx, desired, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("updating deployment: %w", err)
		}
		return nil
	}

	r.logger.Debug("deployment up to date", "pool", ps.Name, "name", desired.Name)
	return nil
}

// reconcileService creates or updates a headless Service for the given pool spec.
func (r *Reconciler) reconcileService(ctx context.Context, ps pool.PoolSpec, existing *corev1.Service) error {
	desired := BuildHeadlessService(ps, r.client.Namespace)

	if existing == nil {
		r.logger.Info("creating service", "pool", ps.Name, "name", desired.Name)
		_, err := r.client.Clientset.CoreV1().Services(r.client.Namespace).Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating service: %w", err)
		}
		return nil
	}

	// Services are simpler; we only update if labels or selector changed.
	if serviceNeedsUpdate(existing, desired) {
		r.logger.Info("updating service", "pool", ps.Name, "name", desired.Name)
		desired.ResourceVersion = existing.ResourceVersion
		// Preserve clusterIP; K8s won't let us change it.
		desired.Spec.ClusterIP = existing.Spec.ClusterIP
		_, err := r.client.Clientset.CoreV1().Services(r.client.Namespace).Update(ctx, desired, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("updating service: %w", err)
		}
		return nil
	}

	r.logger.Debug("service up to date", "pool", ps.Name, "name", desired.Name)
	return nil
}

// deleteDeployment removes the Deployment for the named pool.
func (r *Reconciler) deleteDeployment(ctx context.Context, poolName string) error {
	name := DeploymentName(poolName)
	r.logger.Info("deleting deployment", "pool", poolName, "name", name)
	err := r.client.Clientset.AppsV1().Deployments(r.client.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

// deleteService removes the Service for the named pool.
func (r *Reconciler) deleteService(ctx context.Context, poolName string) error {
	name := ServiceName(poolName)
	r.logger.Info("deleting service", "pool", poolName, "name", name)
	err := r.client.Clientset.CoreV1().Services(r.client.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

// deploymentNeedsUpdate compares the meaningful spec fields of two Deployments,
// ignoring status and annotations added by K8s controllers. Returns a
// short reason string when an update is needed, for log messages.
//
// Per tcluster design doc 015 §Migration / Cutover Phase C, this function is the
// load-bearing mechanism for the cutover. The new dispatcher binary adopts
// existing pool Deployments via label selector, then relies on this
// comparison to detect schema changes (new affinity, renamed priority
// class, new labels) and emit Updates that trigger rolling restarts. The
// fields compared below intentionally go beyond replicas + image +
// resources — if any are omitted, existing pool Deployments created by
// the old dispatcher will NOT be Updated by the new binary, and the
// cutover silently no-ops while pods keep running the stale spec.
func deploymentNeedsUpdate(actual, desired *appsv1.Deployment) (string, bool) {
	// Replicas.
	actualReplicas := int32(1) // K8s default
	if actual.Spec.Replicas != nil {
		actualReplicas = *actual.Spec.Replicas
	}
	desiredReplicas := int32(1)
	if desired.Spec.Replicas != nil {
		desiredReplicas = *desired.Spec.Replicas
	}
	if actualReplicas != desiredReplicas {
		return "replicas", true
	}

	// Strategy.Type. Single-GPU pool Deployments must use Recreate;
	// RollingUpdate deadlocks when the only VRAM-matching node is
	// already hosting the old pod (observed with the bf16 pool on
	// dispatcher sha-a04dc26 — the new pod sat Pending for 23+ minutes
	// because k8s tried to surge before evicting). Only Type is
	// compared here — the RollingUpdate sub-struct is ignored by k8s
	// when Type=Recreate, and we don't want to fight admission-time
	// defaulting of that sub-struct on existing Deployments.
	if actual.Spec.Strategy.Type != desired.Spec.Strategy.Type {
		return "strategyType", true
	}

	actualPod := actual.Spec.Template.Spec
	desiredPod := desired.Spec.Template.Spec

	// SchedulerName (e.g., "kai-scheduler"). The API server defaults an
	// empty schedulerName to "default-scheduler", so compare normalized.
	if normalizeSchedulerName(actualPod.SchedulerName) != normalizeSchedulerName(desiredPod.SchedulerName) {
		return "schedulerName", true
	}

	// PriorityClassName (renamed prod-serving → critical by tcluster 014/015).
	if actualPod.PriorityClassName != desiredPod.PriorityClassName {
		return "priorityClassName", true
	}

	// NodeSelector (old gpu-spot selector dropped per tcluster 015).
	if !stringMapEqual(actualPod.NodeSelector, desiredPod.NodeSelector) {
		return "nodeSelector", true
	}

	// Affinity (the VRAM-aware nodeAffinity is the whole point of tcluster 015).
	// DeepEqual is appropriate here — Affinity is a small struct with no
	// status/runtime noise.
	if !reflect.DeepEqual(actualPod.Affinity, desiredPod.Affinity) {
		return "affinity", true
	}

	// Tolerations (order-independent set equality).
	if !tolerationsEqual(actualPod.Tolerations, desiredPod.Tolerations) {
		return "tolerations", true
	}

	// Pod template labels — required to detect the tcluster 014 workload label
	// rollout. Use subset comparison (all desired labels must be present
	// on actual with matching values, but actual may carry additional
	// labels from other controllers we don't want to fight about). Also
	// flag when an existing label that we manage has drifted.
	if !managedLabelsMatch(actual.Spec.Template.Labels, desired.Spec.Template.Labels) {
		return "podTemplateLabels", true
	}

	// Containers (image + resources).
	actualContainers := actualPod.Containers
	desiredContainers := desiredPod.Containers
	if len(actualContainers) != len(desiredContainers) {
		return "containerCount", true
	}
	for i := range desiredContainers {
		ac := actualContainers[i]
		dc := desiredContainers[i]
		if ac.Image != dc.Image {
			return "containerImage", true
		}
		if !resourceListsEqual(ac.Resources.Requests, dc.Resources.Requests) {
			return "resourceRequests", true
		}
		if !resourceListsEqual(ac.Resources.Limits, dc.Resources.Limits) {
			return "resourceLimits", true
		}
	}

	return "", false
}

// normalizeSchedulerName maps the empty value to the name the API server
// fills in for it.
func normalizeSchedulerName(name string) string {
	if name == "" {
		return corev1.DefaultSchedulerName
	}
	return name
}

// serviceNeedsUpdate compares the meaningful spec fields of two Services.
func serviceNeedsUpdate(actual, desired *corev1.Service) bool {
	// Compare selector.
	if len(actual.Spec.Selector) != len(desired.Spec.Selector) {
		return true
	}
	for k, v := range desired.Spec.Selector {
		if actual.Spec.Selector[k] != v {
			return true
		}
	}

	// Compare ports.
	if len(actual.Spec.Ports) != len(desired.Spec.Ports) {
		return true
	}
	for i := range desired.Spec.Ports {
		ap := actual.Spec.Ports[i]
		dp := desired.Spec.Ports[i]
		if ap.Port != dp.Port || ap.TargetPort != dp.TargetPort || ap.Protocol != dp.Protocol {
			return true
		}
	}

	// Compare labels.
	for k, v := range desired.Labels {
		if actual.Labels[k] != v {
			return true
		}
	}

	return false
}

// resourceListsEqual compares two resource lists for equality.
func resourceListsEqual(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || av.Cmp(bv) != 0 {
			return false
		}
	}
	return true
}

// stringMapEqual returns true if two string maps have identical key/value
// pairs. nil and empty map are treated as equivalent.
func stringMapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// tolerationsEqual compares two toleration slices as order-independent sets.
// This avoids spurious updates when k8s re-orders tolerations at admission
// time (e.g., the device plugin auto-injects nvidia.com/gpu in an
// unspecified position). An empty and nil slice are equivalent.
func tolerationsEqual(a, b []corev1.Toleration) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	used := make([]bool, len(b))
	for _, ta := range a {
		found := false
		for i, tb := range b {
			if used[i] {
				continue
			}
			if tolerationEqual(ta, tb) {
				used[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func tolerationEqual(a, b corev1.Toleration) bool {
	if a.Key != b.Key || a.Operator != b.Operator || a.Value != b.Value || a.Effect != b.Effect {
		return false
	}
	// TolerationSeconds: nil == nil, else compare.
	if (a.TolerationSeconds == nil) != (b.TolerationSeconds == nil) {
		return false
	}
	if a.TolerationSeconds != nil && *a.TolerationSeconds != *b.TolerationSeconds {
		return false
	}
	return true
}

// managedLabelsMatch checks that every label the dispatcher manages on
// pod templates is present on `actual` with the value we expect from
// `desired`. It does NOT fail when `actual` has additional labels the
// dispatcher doesn't manage (e.g., labels injected by webhooks).
func managedLabelsMatch(actual, desired map[string]string) bool {
	for k, v := range desired {
		if actual[k] != v {
			return false
		}
	}
	return true
}
