// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"fmt"
	"os"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

type InstanceInfo struct {
	Workspace string
	Status    string
	URL       string
}

func (c *Client) ListInstances(ctx context.Context) ([]InstanceInfo, error) {
	deployments, err := c.clientset.AppsV1().Deployments(Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelApp + "=" + AppName + "," + LabelType + "=dev",
	})
	if err != nil {
		return nil, err
	}

	var instances []InstanceInfo
	for _, d := range deployments.Items {
		ws := d.Labels[LabelWorkspace]
		status := getDeploymentStatus(&d)
		url, _ := c.GetInstanceURL(ctx, ws)
		instances = append(instances, InstanceInfo{
			Workspace: ws,
			Status:    status,
			URL:       url,
		})
	}
	return instances, nil
}

// renderDeploymentFromTemplate reads the deployment template from templateDir,
// substitutes {WORKSPACE} and the template vars, and decodes it into a Deployment.
// The returned Deployment has whatever replicas value is set in the template
// (typically 0) — callers are responsible for adjusting replicas as needed.
func renderDeploymentFromTemplate(workspace, templateDir string) (*appsv1.Deployment, error) {
	deployTmpl, err := os.ReadFile(templateDir + "/deployment.yaml")
	if err != nil {
		return nil, fmt.Errorf("reading deployment template: %w", err)
	}
	deployManifest, err := renderTemplate(deployTmpl, workspace)
	if err != nil {
		return nil, fmt.Errorf("rendering deployment template: %w", err)
	}

	deploy := &appsv1.Deployment{}
	if err := decodeYAML(deployManifest, deploy); err != nil {
		return nil, fmt.Errorf("decoding deployment template: %w", err)
	}
	return deploy, nil
}

// renderServiceFromTemplate reads the service template from templateDir,
// substitutes {WORKSPACE} and the template vars, and decodes it into a Service.
func renderServiceFromTemplate(workspace, templateDir string) (*corev1.Service, error) {
	svcTmpl, err := os.ReadFile(templateDir + "/service.yaml")
	if err != nil {
		return nil, fmt.Errorf("reading service template: %w", err)
	}
	svcManifest, err := renderTemplate(svcTmpl, workspace)
	if err != nil {
		return nil, fmt.Errorf("rendering service template: %w", err)
	}

	svc := &corev1.Service{}
	if err := decodeYAML(svcManifest, svc); err != nil {
		return nil, fmt.Errorf("decoding service template: %w", err)
	}
	return svc, nil
}

// SyncInstance re-renders the deployment template from the configmap-backed
// templateDir and applies it to the live Deployment, preserving fields that
// must not be clobbered:
//
//   - Spec.Selector is immutable on a Deployment, so the existing selector is
//     carried over verbatim (the template's selector is ignored).
//   - Spec.Replicas is preserved from the existing deployment so a sync does
//     not start or stop a workspace — the caller can adjust replicas before
//     or after the sync as needed (StartInstance does so).
//   - metadata.ResourceVersion is copied from the existing deployment for
//     optimistic concurrency on Update.
//
// All other fields (PodSpec scheduling, tolerations, affinity, container
// images, labels, annotations, volumes) come from the template — the
// configmap is the single source of truth and any manual kubectl edits are
// intentionally reverted.
//
// Returns an errors.IsNotFound error if the deployment does not exist; the
// caller should handle that case separately (typically by creating a new
// deployment from scratch).
//
// Note: the companion Service is NOT synced. Services in this template are
// effectively immutable in practice (Tailscale hostname annotations, ELB
// bindings), and reconciling them risks disrupting established connections.
// If template changes ever need to reach the Service, extend this method.
//
// Sync is unconditional: even if the rendered spec is byte-identical to the
// live spec, an Update is still issued. This is cheap at the apiserver level
// (no-op when the object hasn't changed semantically) and keeps the code
// simple — we avoid a deep-equal comparison that would need to account for
// server-populated defaults.
func (c *Client) SyncInstance(ctx context.Context, workspace, templateDir string) error {
	deployName := "comfyui-" + workspace

	rendered, err := renderDeploymentFromTemplate(workspace, templateDir)
	if err != nil {
		return err
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
		if err != nil {
			return err
		}

		// Preserve identity and immutable fields.
		rendered.Name = existing.Name
		rendered.Namespace = existing.Namespace
		rendered.ResourceVersion = existing.ResourceVersion

		// Preserve Spec.Selector — it is immutable once a Deployment is created.
		rendered.Spec.Selector = existing.Spec.Selector

		// Preserve Spec.Replicas so a sync never changes scale.
		rendered.Spec.Replicas = existing.Spec.Replicas

		_, err = c.clientset.AppsV1().Deployments(Namespace).Update(ctx, rendered, metav1.UpdateOptions{})
		return err
	})
}

func (c *Client) StartInstance(ctx context.Context, workspace, templateDir string) error {
	deployName := "comfyui-" + workspace

	// Check if deployment already exists
	_, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err == nil {
		// Exists — re-template from the configmap BEFORE flipping replicas up,
		// so any template changes since the deployment was created (new
		// schedulerName, priorityClassName, tolerations, image tag, etc.) are
		// picked up on the next start. SyncInstance preserves the current
		// replica count and handles conflict retries internally.
		if err := c.SyncInstance(ctx, workspace, templateDir); err != nil {
			return fmt.Errorf("syncing deployment from template: %w", err)
		}

		// Scale up to 1 replica with conflict retry — ArgoCD selfHeal may
		// modify the deployment between our Get and Update.
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			replicas := int32(1)
			deploy.Spec.Replicas = &replicas
			_, err = c.clientset.AppsV1().Deployments(Namespace).Update(ctx, deploy, metav1.UpdateOptions{})
			return err
		})
	}

	if !errors.IsNotFound(err) {
		return err
	}

	// Create deployment from template
	newDeploy, err := renderDeploymentFromTemplate(workspace, templateDir)
	if err != nil {
		return err
	}
	// Set replicas to 1 (template has 0)
	replicas := int32(1)
	newDeploy.Spec.Replicas = &replicas

	_, err = c.clientset.AppsV1().Deployments(Namespace).Create(ctx, newDeploy, metav1.CreateOptions{})
	if err != nil {
		return err
	}

	// Create service from template
	newSvc, err := renderServiceFromTemplate(workspace, templateDir)
	if err != nil {
		return err
	}

	_, err = c.clientset.CoreV1().Services(Namespace).Create(ctx, newSvc, metav1.CreateOptions{})
	if err != nil && !errors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

func (c *Client) StopInstance(ctx context.Context, workspace string) error {
	deployName := "comfyui-" + workspace
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		replicas := int32(0)
		deploy.Spec.Replicas = &replicas
		_, err = c.clientset.AppsV1().Deployments(Namespace).Update(ctx, deploy, metav1.UpdateOptions{})
		return err
	})
}

func (c *Client) DeleteInstance(ctx context.Context, workspace string) error {
	deployName := "comfyui-" + workspace

	// Ensure instance is stopped before deleting
	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			// No deployment, just clean up the service if it exists
			_ = c.clientset.CoreV1().Services(Namespace).Delete(ctx, deployName, metav1.DeleteOptions{})
			return nil
		}
		return err
	}

	if deploy.Spec.Replicas != nil && *deploy.Spec.Replicas > 0 {
		return fmt.Errorf("cannot delete instance %q: stop it first", workspace)
	}

	if err := c.clientset.AppsV1().Deployments(Namespace).Delete(ctx, deployName, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
		return err
	}

	if err := c.clientset.CoreV1().Services(Namespace).Delete(ctx, deployName, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
		return err
	}

	return nil
}

func (c *Client) GetInstanceStatus(ctx context.Context, workspace string) (string, error) {
	deployName := "comfyui-" + workspace
	deploy, err := c.clientset.AppsV1().Deployments(Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return "stopped", nil
		}
		return "", err
	}
	return getDeploymentStatus(deploy), nil
}

func (c *Client) GetInstanceURL(ctx context.Context, workspace string) (string, error) {
	svcName := "comfyui-" + workspace
	svc, err := c.clientset.CoreV1().Services(Namespace).Get(ctx, svcName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}

	// Tailscale operator: the MagicDNS hostname is set as an annotation.
	if hostname := svc.Annotations["tailscale.com/hostname"]; hostname != "" {
		return "http://" + hostname, nil
	}
	// Any other LoadBalancer: use the first ingress address once assigned.
	for _, ing := range svc.Status.LoadBalancer.Ingress {
		host := ing.Hostname
		if host == "" {
			host = ing.IP
		}
		if host == "" {
			continue
		}
		if len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].Port != 80 {
			host = fmt.Sprintf("%s:%d", host, svc.Spec.Ports[0].Port)
		}
		return "http://" + host, nil
	}
	return "", nil
}

func getDeploymentStatus(d *appsv1.Deployment) string {
	if d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
		return "stopped"
	}
	if d.Status.ReadyReplicas > 0 {
		return "running"
	}
	return "pending"
}
