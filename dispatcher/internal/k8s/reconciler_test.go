// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"log/slog"
	"os"
	"sort"
	"testing"

	"github.com/jamandtea-preserves/tcluster-art/dispatcher/internal/pool"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

const testNamespace = "comfyui-test"

var testDeployCfg = DeploymentConfig{
	ComfyUIImage: "ghcr.io/your-org/comfyui:v1",
	ModelsVolume: "comfyui-models",
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func newTestReconciler(objects ...runtime.Object) *Reconciler {
	clientset := fake.NewSimpleClientset(objects...)
	client := NewClientForTesting(clientset, testNamespace, testLogger())
	return NewReconciler(client, testDeployCfg, testLogger())
}

func makePoolSpec(name string, peakVRAMMib int, minReplicas int32) pool.PoolSpec {
	return pool.PoolSpec{
		Name:        name,
		Checkpoints: []string{name + "-model.safetensors"},
		Workflows:   []string{"txt2img"},
		PeakVRAMMib: peakVRAMMib,
		VRAMSource:  "measured-test",
		MinReplicas: minReplicas,
		MaxReplicas: minReplicas * 3,
	}
}

// getDeployments lists all deployments in the test namespace.
func getDeployments(t *testing.T, r *Reconciler, ctx context.Context) []appsv1.Deployment {
	t.Helper()
	list, err := r.client.Clientset.AppsV1().Deployments(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing deployments: %v", err)
	}
	return list.Items
}

// getServices lists all services in the test namespace.
func getServices(t *testing.T, r *Reconciler, ctx context.Context) []corev1.Service {
	t.Helper()
	list, err := r.client.Clientset.CoreV1().Services(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing services: %v", err)
	}
	return list.Items
}

func TestReconcile_CreateFromEmpty(t *testing.T) {
	r := newTestReconciler()
	ctx := context.Background()

	desired := []pool.PoolSpec{
		makePoolSpec("sdxl", 12000, 2),
		makePoolSpec("flux", 40000, 1),
	}

	activeNames, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	// Verify active names.
	sort.Strings(activeNames)
	wantNames := []string{"flux", "sdxl"}
	if len(activeNames) != len(wantNames) {
		t.Fatalf("active names = %v, want %v", activeNames, wantNames)
	}
	for i, name := range activeNames {
		if name != wantNames[i] {
			t.Errorf("active name[%d] = %q, want %q", i, name, wantNames[i])
		}
	}

	// Verify deployments were created.
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 2 {
		t.Fatalf("expected 2 deployments, got %d", len(deploys))
	}

	// Verify services were created.
	svcs := getServices(t, r, ctx)
	if len(svcs) != 2 {
		t.Fatalf("expected 2 services, got %d", len(svcs))
	}

	// Verify deployment details.
	for _, d := range deploys {
		poolName := d.Labels[LabelPool]
		if poolName != "sdxl" && poolName != "flux" {
			t.Errorf("unexpected pool label: %q", poolName)
		}
		if d.Labels[LabelManagedBy] != ManagedByValue {
			t.Errorf("managed-by label = %q, want %q", d.Labels[LabelManagedBy], ManagedByValue)
		}
	}
}

func TestReconcile_UpdateExistingPool(t *testing.T) {
	ctx := context.Background()

	// Pre-populate with an existing deployment and service using a different image.
	ps := makePoolSpec("sdxl", 12000, 2)
	oldCfg := DeploymentConfig{
		ComfyUIImage: "ghcr.io/your-org/comfyui:old",
		ModelsVolume: "comfyui-models",
	}
	existingDeploy := BuildDeployment(ps, oldCfg, testNamespace)
	existingSvc := BuildHeadlessService(ps, testNamespace)

	r := newTestReconciler(existingDeploy, existingSvc)

	// Reconcile with the same pool but the reconciler has a new image in its config.
	desired := []pool.PoolSpec{ps}

	activeNames, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	if len(activeNames) != 1 || activeNames[0] != "sdxl" {
		t.Errorf("active names = %v, want [sdxl]", activeNames)
	}

	// Verify deployment was updated with new image.
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 1 {
		t.Fatalf("expected 1 deployment, got %d", len(deploys))
	}
	container := deploys[0].Spec.Template.Spec.Containers[0]
	if container.Image != testDeployCfg.ComfyUIImage {
		t.Errorf("image = %q, want %q", container.Image, testDeployCfg.ComfyUIImage)
	}
}

func TestReconcile_DeleteUnwantedPool(t *testing.T) {
	ctx := context.Background()

	// Pre-populate with two pools.
	ps1 := makePoolSpec("sdxl", 12000, 2)
	ps2 := makePoolSpec("flux", 40000, 1)

	deploy1 := BuildDeployment(ps1, testDeployCfg, testNamespace)
	svc1 := BuildHeadlessService(ps1, testNamespace)
	deploy2 := BuildDeployment(ps2, testDeployCfg, testNamespace)
	svc2 := BuildHeadlessService(ps2, testNamespace)

	r := newTestReconciler(deploy1, svc1, deploy2, svc2)

	// Reconcile with only one pool desired (removing "flux").
	desired := []pool.PoolSpec{ps1}

	activeNames, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	if len(activeNames) != 1 || activeNames[0] != "sdxl" {
		t.Errorf("active names = %v, want [sdxl]", activeNames)
	}

	// Verify only one deployment remains.
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 1 {
		t.Fatalf("expected 1 deployment, got %d", len(deploys))
	}
	if deploys[0].Labels[LabelPool] != "sdxl" {
		t.Errorf("remaining pool = %q, want sdxl", deploys[0].Labels[LabelPool])
	}

	// Verify only one service remains.
	svcs := getServices(t, r, ctx)
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}
	if svcs[0].Labels[LabelPool] != "sdxl" {
		t.Errorf("remaining service pool = %q, want sdxl", svcs[0].Labels[LabelPool])
	}
}

func TestReconcile_NoOpWhenMatching(t *testing.T) {
	ctx := context.Background()

	ps := makePoolSpec("sdxl", 12000, 2)
	existingDeploy := BuildDeployment(ps, testDeployCfg, testNamespace)
	existingSvc := BuildHeadlessService(ps, testNamespace)

	r := newTestReconciler(existingDeploy, existingSvc)

	desired := []pool.PoolSpec{ps}

	activeNames, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	if len(activeNames) != 1 || activeNames[0] != "sdxl" {
		t.Errorf("active names = %v, want [sdxl]", activeNames)
	}

	// Verify deployment still exists and wasn't recreated.
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 1 {
		t.Fatalf("expected 1 deployment, got %d", len(deploys))
	}

	// Verify service still exists.
	svcs := getServices(t, r, ctx)
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}
}

func TestReconcile_MixedCreateUpdateDelete(t *testing.T) {
	ctx := context.Background()

	// Existing: "sdxl" (will be kept/updated), "old-pool" (will be deleted).
	psSDXL := makePoolSpec("sdxl", 12000, 2)
	psOld := makePoolSpec("old-pool", 12000, 1)

	// Use old image for sdxl to trigger an update.
	oldCfg := DeploymentConfig{
		ComfyUIImage: "ghcr.io/your-org/comfyui:old",
		ModelsVolume: "comfyui-models",
	}
	deploySDXL := BuildDeployment(psSDXL, oldCfg, testNamespace)
	svcSDXL := BuildHeadlessService(psSDXL, testNamespace)
	deployOld := BuildDeployment(psOld, oldCfg, testNamespace)
	svcOld := BuildHeadlessService(psOld, testNamespace)

	r := newTestReconciler(deploySDXL, svcSDXL, deployOld, svcOld)

	// Desired: keep sdxl (updated image), add flux, remove old-pool.
	psFlux := makePoolSpec("flux", 40000, 1)
	desired := []pool.PoolSpec{psSDXL, psFlux}

	activeNames, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	sort.Strings(activeNames)
	wantNames := []string{"flux", "sdxl"}
	if len(activeNames) != len(wantNames) {
		t.Fatalf("active names = %v, want %v", activeNames, wantNames)
	}
	for i, name := range activeNames {
		if name != wantNames[i] {
			t.Errorf("active name[%d] = %q, want %q", i, name, wantNames[i])
		}
	}

	// Verify 2 deployments remain: sdxl (updated) and flux (new).
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 2 {
		t.Fatalf("expected 2 deployments, got %d", len(deploys))
	}

	deployNames := make(map[string]string)
	for _, d := range deploys {
		poolName := d.Labels[LabelPool]
		deployNames[poolName] = d.Spec.Template.Spec.Containers[0].Image
	}

	// Verify sdxl was updated with the new image.
	if img, ok := deployNames["sdxl"]; !ok {
		t.Error("sdxl deployment not found")
	} else if img != testDeployCfg.ComfyUIImage {
		t.Errorf("sdxl image = %q, want %q", img, testDeployCfg.ComfyUIImage)
	}

	// Verify flux was created.
	if _, ok := deployNames["flux"]; !ok {
		t.Error("flux deployment not found")
	}

	// Verify old-pool was deleted.
	if _, ok := deployNames["old-pool"]; ok {
		t.Error("old-pool deployment should have been deleted")
	}

	// Verify 2 services remain.
	svcs := getServices(t, r, ctx)
	if len(svcs) != 2 {
		t.Fatalf("expected 2 services, got %d", len(svcs))
	}

	svcPools := make(map[string]bool)
	for _, s := range svcs {
		svcPools[s.Labels[LabelPool]] = true
	}
	if !svcPools["sdxl"] {
		t.Error("sdxl service not found")
	}
	if !svcPools["flux"] {
		t.Error("flux service not found")
	}
	if svcPools["old-pool"] {
		t.Error("old-pool service should have been deleted")
	}
}

func TestReconcile_EmptyDesired(t *testing.T) {
	ctx := context.Background()

	// Pre-populate with one pool.
	ps := makePoolSpec("sdxl", 12000, 2)
	deploy := BuildDeployment(ps, testDeployCfg, testNamespace)
	svc := BuildHeadlessService(ps, testNamespace)

	r := newTestReconciler(deploy, svc)

	// Reconcile with empty desired state.
	activeNames, err := r.Reconcile(ctx, nil)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	if len(activeNames) != 0 {
		t.Errorf("active names = %v, want empty", activeNames)
	}

	// Verify everything was deleted.
	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 0 {
		t.Errorf("expected 0 deployments, got %d", len(deploys))
	}

	svcs := getServices(t, r, ctx)
	if len(svcs) != 0 {
		t.Errorf("expected 0 services, got %d", len(svcs))
	}
}

func TestReconcile_ReplicaUpdate(t *testing.T) {
	ctx := context.Background()

	// Create pool with 1 replica.
	ps := makePoolSpec("sdxl", 12000, 1)
	deploy := BuildDeployment(ps, testDeployCfg, testNamespace)
	svc := BuildHeadlessService(ps, testNamespace)

	r := newTestReconciler(deploy, svc)

	// Reconcile with updated replica count.
	psUpdated := makePoolSpec("sdxl", 12000, 3)
	desired := []pool.PoolSpec{psUpdated}

	_, err := r.Reconcile(ctx, desired)
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 1 {
		t.Fatalf("expected 1 deployment, got %d", len(deploys))
	}
	if *deploys[0].Spec.Replicas != 3 {
		t.Errorf("replicas = %d, want 3", *deploys[0].Spec.Replicas)
	}
}

// TestDeploymentNeedsUpdate_StrategyTypeMismatch exercises the narrow
// Strategy.Type comparison directly. A pool Deployment built by the
// current dispatcher has Strategy.Type=Recreate; an older in-cluster
// Deployment created before this fix has Strategy.Type=RollingUpdate
// (the k8s default when unset). The reconciler must detect the
// mismatch so the migration Update runs on cutover.
func TestDeploymentNeedsUpdate_StrategyTypeMismatch(t *testing.T) {
	ps := makePoolSpec("sdxl", 12000, 1)
	desired := BuildDeployment(ps, testDeployCfg, testNamespace)

	// Copy the desired Deployment and override Strategy.Type to
	// simulate an existing Deployment that was created by an older
	// dispatcher binary (default RollingUpdate strategy).
	actual := desired.DeepCopy()
	actual.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
	}

	reason, needs := deploymentNeedsUpdate(actual, desired)
	if !needs {
		t.Fatal("expected deploymentNeedsUpdate to return true for Strategy.Type mismatch")
	}
	if reason != "strategyType" {
		t.Errorf("reason = %q, want %q", reason, "strategyType")
	}
}

// TestDeploymentNeedsUpdate_RecreateMatches confirms that two
// Deployments with matching Strategy.Type=Recreate are NOT flagged
// as drifted. This guards against an accidental regression where a
// DeepEqual on the whole Strategy struct would spuriously fire on
// admission-time defaulting of the RollingUpdate sub-struct.
func TestDeploymentNeedsUpdate_RecreateMatches(t *testing.T) {
	ps := makePoolSpec("sdxl", 12000, 1)
	desired := BuildDeployment(ps, testDeployCfg, testNamespace)
	actual := desired.DeepCopy()

	reason, needs := deploymentNeedsUpdate(actual, desired)
	if needs {
		t.Errorf("expected no update when Strategy.Type matches, got reason=%q", reason)
	}
}

// TestReconcile_UpdatesStrategyFromRollingUpdateToRecreate is the
// load-bearing migration test. It pre-populates the fake client with
// a pool Deployment whose Strategy.Type is RollingUpdate (simulating
// the bf16 pool Deployment left behind by dispatcher sha-a04dc26),
// runs Reconcile, and verifies the reconciler emits an Update that
// flips Strategy.Type to Recreate. Without this migration path, the
// fix would land in the source but existing deployed pools would
// keep deadlocking on every reconcile cycle.
func TestReconcile_UpdatesStrategyFromRollingUpdateToRecreate(t *testing.T) {
	ctx := context.Background()

	ps := makePoolSpec("qwen-image-edit-2511-bf16", 47104, 1)
	existingDeploy := BuildDeployment(ps, testDeployCfg, testNamespace)
	// Stomp the strategy to the pre-fix default.
	existingDeploy.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
	}
	existingSvc := BuildHeadlessService(ps, testNamespace)

	r := newTestReconciler(existingDeploy, existingSvc)

	desired := []pool.PoolSpec{ps}
	if _, err := r.Reconcile(ctx, desired); err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	deploys := getDeployments(t, r, ctx)
	if len(deploys) != 1 {
		t.Fatalf("expected 1 deployment, got %d", len(deploys))
	}
	gotType := deploys[0].Spec.Strategy.Type
	if gotType != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("Strategy.Type after reconcile = %q, want %q",
			gotType, appsv1.RecreateDeploymentStrategyType)
	}
}
