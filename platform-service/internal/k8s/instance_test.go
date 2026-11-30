// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The current production template (as of the scheduler migration).
// Tests use this to assert that SyncInstance produces a spec matching it.
const testDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: comfyui-{WORKSPACE}
  labels:
    app.kubernetes.io/name: comfyui
    comfyui.jamandtea.net/workspace: "{WORKSPACE}"
    comfyui.jamandtea.net/type: dev
spec:
  replicas: 0
  selector:
    matchLabels:
      app.kubernetes.io/name: comfyui
      comfyui.jamandtea.net/workspace: "{WORKSPACE}"
  template:
    metadata:
      labels:
        app.kubernetes.io/name: comfyui
        comfyui.jamandtea.net/workspace: "{WORKSPACE}"
        comfyui.jamandtea.net/type: dev
        kai.scheduler/queue: standard
    spec:
      schedulerName: kai-scheduler
      priorityClassName: standard
      tolerations:
        - key: nvidia.com/gpu
          operator: Exists
          effect: NoSchedule
        - key: node.jamandtea.net/preemptible
          operator: Exists
          effect: NoSchedule
      containers:
        - name: comfyui
          image: test.example.com/comfyui:new-sha
          ports:
            - containerPort: 8188
`

const testServiceTemplate = `apiVersion: v1
kind: Service
metadata:
  name: comfyui-{WORKSPACE}
  labels:
    app.kubernetes.io/name: comfyui
    comfyui.jamandtea.net/workspace: "{WORKSPACE}"
spec:
  selector:
    app.kubernetes.io/name: comfyui
    comfyui.jamandtea.net/workspace: "{WORKSPACE}"
  ports:
    - port: 80
      targetPort: 8188
`

// writeTemplates writes the deployment + service templates to a tempdir and
// returns the path.
func writeTemplates(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(testDeploymentTemplate), 0o644); err != nil {
		t.Fatalf("write deployment template: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "service.yaml"), []byte(testServiceTemplate), 0o644); err != nil {
		t.Fatalf("write service template: %v", err)
	}
	return dir
}

// staleDeployment builds a Deployment that simulates the older spec:
// default scheduler, no priority class, no GPU tolerations, old image tag.
// This is the concrete drift scenario SyncInstance needs to correct.
func staleDeployment(workspace string, replicas int32) *appsv1.Deployment {
	name := "comfyui-" + workspace
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       Namespace,
			ResourceVersion: "42",
			Labels: map[string]string{
				LabelApp:       AppName,
				LabelWorkspace: workspace,
				LabelType:      "dev",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					LabelApp:       AppName,
					LabelWorkspace: workspace,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelApp:       AppName,
						LabelWorkspace: workspace,
						LabelType:      "dev",
					},
				},
				Spec: corev1.PodSpec{
					// Pre-migration values: default scheduler, no priority class,
					// no tolerations. This is what a deployment created before
					// the migration looks like today.
					SchedulerName: "default-scheduler",
					Containers: []corev1.Container{
						{
							Name:  "comfyui",
							Image: "test.example.com/comfyui:stale-sha",
						},
					},
				},
			},
		},
	}
}

func TestStartInstance_CreatesWhenMissing(t *testing.T) {
	ctx := context.Background()
	dir := writeTemplates(t)
	c := &Client{clientset: fake.NewClientset()}

	if err := c.StartInstance(ctx, "new-workspace", dir); err != nil {
		t.Fatalf("StartInstance: %v", err)
	}

	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, "comfyui-new-workspace", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment after create: %v", err)
	}
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 1 {
		t.Errorf("expected replicas=1, got %v", deploy.Spec.Replicas)
	}
	if deploy.Spec.Template.Spec.SchedulerName != "kai-scheduler" {
		t.Errorf("expected schedulerName=kai-scheduler, got %q", deploy.Spec.Template.Spec.SchedulerName)
	}
	// {WORKSPACE} substitution sanity check.
	if deploy.Labels[LabelWorkspace] != "new-workspace" {
		t.Errorf("expected workspace label=new-workspace, got %q", deploy.Labels[LabelWorkspace])
	}

	svc, err := c.clientset.CoreV1().Services(Namespace).Get(ctx, "comfyui-new-workspace", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get service after create: %v", err)
	}
	if svc.Labels[LabelWorkspace] != "new-workspace" {
		t.Errorf("expected service workspace label=new-workspace, got %q", svc.Labels[LabelWorkspace])
	}
}

func TestStartInstance_SyncsExistingStaleSpec(t *testing.T) {
	ctx := context.Background()
	dir := writeTemplates(t)

	// Seed the fake clientset with a deployment that has the old
	// older spec AND replicas=0 (the exact state the backlog task
	// describes for a stopped workspace).
	existing := staleDeployment("demo", 0)
	c := &Client{clientset: fake.NewClientset(existing)}

	if err := c.StartInstance(ctx, "demo", dir); err != nil {
		t.Fatalf("StartInstance: %v", err)
	}

	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, "comfyui-demo", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment after start: %v", err)
	}

	// Sync picked up the new scheduler and priority class.
	if deploy.Spec.Template.Spec.SchedulerName != "kai-scheduler" {
		t.Errorf("expected schedulerName=kai-scheduler after sync, got %q", deploy.Spec.Template.Spec.SchedulerName)
	}
	if deploy.Spec.Template.Spec.PriorityClassName != "standard" {
		t.Errorf("expected priorityClassName=standard after sync, got %q", deploy.Spec.Template.Spec.PriorityClassName)
	}

	// Tolerations from the template are present.
	if len(deploy.Spec.Template.Spec.Tolerations) != 2 {
		t.Errorf("expected 2 tolerations after sync, got %d", len(deploy.Spec.Template.Spec.Tolerations))
	}

	// Container image came from the template, not the stale existing spec.
	if len(deploy.Spec.Template.Spec.Containers) != 1 ||
		deploy.Spec.Template.Spec.Containers[0].Image != "test.example.com/comfyui:new-sha" {
		t.Errorf("expected container image from template, got %+v", deploy.Spec.Template.Spec.Containers)
	}

	// Replicas scaled to 1 by StartInstance after the sync preserved the
	// original 0.
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 1 {
		t.Errorf("expected replicas=1 after start, got %v", deploy.Spec.Replicas)
	}

	// kai.scheduler/queue label from the template's pod metadata is present.
	if got := deploy.Spec.Template.Labels["kai.scheduler/queue"]; got != "standard" {
		t.Errorf("expected pod label kai.scheduler/queue=standard, got %q", got)
	}
}

func TestSyncInstance_PreservesReplicasAndSelector(t *testing.T) {
	ctx := context.Background()
	dir := writeTemplates(t)

	// Seed with replicas=3 (an arbitrary non-default) and a selector that
	// DIFFERS from what the template would render. SyncInstance must keep
	// both.
	existing := staleDeployment("keep", 3)
	// Override the selector to include a label the template does NOT have.
	// If SyncInstance clobbered Spec.Selector, the Update would fail (in
	// real k8s) or at least return a selector without the extra label.
	existing.Spec.Selector = &metav1.LabelSelector{
		MatchLabels: map[string]string{
			LabelApp:       AppName,
			LabelWorkspace: "keep",
			"legacy-tag":   "preserved",
		},
	}

	c := &Client{clientset: fake.NewClientset(existing)}

	if err := c.SyncInstance(ctx, "keep", dir); err != nil {
		t.Fatalf("SyncInstance: %v", err)
	}

	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, "comfyui-keep", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment after sync: %v", err)
	}

	// Replicas unchanged.
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 3 {
		t.Errorf("expected replicas=3 preserved, got %v", deploy.Spec.Replicas)
	}

	// Selector unchanged — still has the legacy-tag label that the template
	// does NOT define.
	if got := deploy.Spec.Selector.MatchLabels["legacy-tag"]; got != "preserved" {
		t.Errorf("expected selector legacy-tag label preserved, got %q", got)
	}

	// Spec fields from template were applied — this is the proof that our
	// Update call ran (the fake clientset doesn't bump ResourceVersion on
	// Update, so we can't use RV as the signal).
	if deploy.Spec.Template.Spec.SchedulerName != "kai-scheduler" {
		t.Errorf("expected schedulerName=kai-scheduler after sync, got %q", deploy.Spec.Template.Spec.SchedulerName)
	}
	if deploy.Spec.Template.Spec.PriorityClassName != "standard" {
		t.Errorf("expected priorityClassName=standard after sync, got %q", deploy.Spec.Template.Spec.PriorityClassName)
	}
}

func TestSyncInstance_NotFound(t *testing.T) {
	ctx := context.Background()
	dir := writeTemplates(t)
	c := &Client{clientset: fake.NewClientset()}

	err := c.SyncInstance(ctx, "does-not-exist", dir)
	if err == nil {
		t.Fatalf("expected not-found error, got nil")
	}
	if !errors.IsNotFound(err) {
		t.Errorf("expected IsNotFound error, got %v", err)
	}
}

func TestStartInstance_TemplateReadError(t *testing.T) {
	ctx := context.Background()

	// Empty tempdir — no deployment.yaml file.
	dir := t.TempDir()

	// Seed with a stale deployment so we hit the SyncInstance code path.
	existing := staleDeployment("broken", 0)
	c := &Client{clientset: fake.NewClientset(existing)}

	err := c.StartInstance(ctx, "broken", dir)
	if err == nil {
		t.Fatalf("expected error when template is missing, got nil")
	}
	if !strings.Contains(err.Error(), "reading deployment template") {
		t.Errorf("expected error to mention template read failure, got %v", err)
	}

	// The existing deployment must be untouched by a failed sync: still has
	// the stale schedulerName, still has replicas=0, same ResourceVersion.
	deploy, getErr := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, "comfyui-broken", metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get deployment after failed start: %v", getErr)
	}
	if deploy.Spec.Template.Spec.SchedulerName != "default-scheduler" {
		t.Errorf("expected stale schedulerName preserved on failure, got %q", deploy.Spec.Template.Spec.SchedulerName)
	}
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 0 {
		t.Errorf("expected replicas=0 preserved on failure, got %v", deploy.Spec.Replicas)
	}
	if deploy.ResourceVersion != "42" {
		t.Errorf("expected ResourceVersion unchanged on failure, got %q", deploy.ResourceVersion)
	}
}
