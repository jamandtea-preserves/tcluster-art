// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package argo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var workflowGVR = schema.GroupVersionResource{
	Group:    "argoproj.io",
	Version:  "v1alpha1",
	Resource: "workflows",
}

// WorkflowStatus represents the status of an Argo Workflow.
type WorkflowStatus struct {
	Name       string
	Phase      string
	StartedAt  string
	FinishedAt string
	Message    string
	Labels     map[string]string
	Parameters map[string]string
	Nodes      map[string]NodeStatus
}

// NodeStatus represents the status of a single node/step in a workflow.
type NodeStatus struct {
	Name         string
	Phase        string
	DisplayName  string
	TemplateName string
	StartedAt    string
	FinishedAt   string
	Message      string
	// Outputs holds the node's Argo output parameters by name. Populated for
	// nodes whose template declares `outputs.parameters` in the WorkflowTemplate.
	Outputs map[string]string
}

// WorkflowSummary is a brief view of a workflow for list operations.
type WorkflowSummary struct {
	Name       string
	Phase      string
	StartedAt  string
	FinishedAt string
	Labels     map[string]string
}

// Client interacts with Argo Workflows via the Kubernetes dynamic client.
type Client struct {
	dynamicClient dynamic.Interface
	namespace     string
}

// NewClient creates a new Argo Workflow client for the given namespace.
func NewClient(namespace string) (*Client, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		kubeconfig := os.Getenv("KUBECONFIG")
		if kubeconfig == "" {
			home, _ := os.UserHomeDir()
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("building kubeconfig: %w", err)
		}
	}

	dynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("creating dynamic client: %w", err)
	}

	return &Client{
		dynamicClient: dynClient,
		namespace:     namespace,
	}, nil
}

// SubmitFromTemplate creates a new Argo Workflow that references a WorkflowTemplate.
// It returns the name of the created workflow.
func (c *Client) SubmitFromTemplate(ctx context.Context, templateName string, params map[string]string, labels map[string]string) (string, error) {
	// Build the arguments.parameters list
	var arguments []interface{}
	for k, v := range params {
		arguments = append(arguments, map[string]interface{}{
			"name":  k,
			"value": v,
		})
	}

	// Generate a unique workflow name
	workflowName := fmt.Sprintf("%s-%d", templateName, time.Now().Unix())

	// Build labels map
	workflowLabels := map[string]interface{}{
		"app.kubernetes.io/managed-by": "platform-service",
	}
	for k, v := range labels {
		workflowLabels[k] = v
	}

	workflow := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Workflow",
			"metadata": map[string]interface{}{
				"name":         workflowName,
				"namespace":    c.namespace,
				"labels":       workflowLabels,
				"generateName": templateName + "-",
			},
			"spec": map[string]interface{}{
				"workflowTemplateRef": map[string]interface{}{
					"name": templateName,
				},
				"arguments": map[string]interface{}{
					"parameters": arguments,
				},
			},
		},
	}

	result, err := c.dynamicClient.Resource(workflowGVR).Namespace(c.namespace).Create(ctx, workflow, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("submitting workflow from template %s: %w", templateName, err)
	}

	return result.GetName(), nil
}

// GetStatus returns the detailed status of a workflow.
func (c *Client) GetStatus(ctx context.Context, name string) (*WorkflowStatus, error) {
	wf, err := c.dynamicClient.Resource(workflowGVR).Namespace(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting workflow %s: %w", name, err)
	}

	status := &WorkflowStatus{
		Name:       wf.GetName(),
		Labels:     wf.GetLabels(),
		Parameters: make(map[string]string),
		Nodes:      make(map[string]NodeStatus),
	}

	// Extract spec.arguments.parameters
	if params, found, _ := unstructured.NestedSlice(wf.Object, "spec", "arguments", "parameters"); found {
		for _, p := range params {
			if pm, ok := p.(map[string]interface{}); ok {
				name, _ := pm["name"].(string)
				value, _ := pm["value"].(string)
				if name != "" {
					status.Parameters[name] = value
				}
			}
		}
	}

	statusObj, found, err := unstructured.NestedMap(wf.Object, "status")
	if err != nil || !found {
		status.Phase = "Unknown"
		return status, nil
	}

	if phase, ok := statusObj["phase"].(string); ok {
		status.Phase = phase
	}
	if startedAt, ok := statusObj["startedAt"].(string); ok {
		status.StartedAt = startedAt
	}
	if finishedAt, ok := statusObj["finishedAt"].(string); ok {
		status.FinishedAt = finishedAt
	}
	if message, ok := statusObj["message"].(string); ok {
		status.Message = message
	}

	// Parse individual node statuses
	if nodes, ok := statusObj["nodes"].(map[string]interface{}); ok {
		for nodeID, nodeData := range nodes {
			nodeMap, ok := nodeData.(map[string]interface{})
			if !ok {
				continue
			}
			ns := NodeStatus{}
			if v, ok := nodeMap["name"].(string); ok {
				ns.Name = v
			}
			if v, ok := nodeMap["phase"].(string); ok {
				ns.Phase = v
			}
			if v, ok := nodeMap["displayName"].(string); ok {
				ns.DisplayName = v
			}
			if v, ok := nodeMap["templateName"].(string); ok {
				ns.TemplateName = v
			}
			if v, ok := nodeMap["startedAt"].(string); ok {
				ns.StartedAt = v
			}
			if v, ok := nodeMap["finishedAt"].(string); ok {
				ns.FinishedAt = v
			}
			if v, ok := nodeMap["message"].(string); ok {
				ns.Message = v
			}
			// Extract output parameters (e.g. mlflow-run-id, mlflow-run-url).
			if outputs, ok := nodeMap["outputs"].(map[string]interface{}); ok {
				if params, ok := outputs["parameters"].([]interface{}); ok {
					ns.Outputs = make(map[string]string, len(params))
					for _, p := range params {
						pMap, ok := p.(map[string]interface{})
						if !ok {
							continue
						}
						name, _ := pMap["name"].(string)
						value, _ := pMap["value"].(string)
						if name != "" {
							ns.Outputs[name] = value
						}
					}
				}
			}
			status.Nodes[nodeID] = ns
		}
	}

	return status, nil
}

// List returns workflow summaries matching the given label selector.
func (c *Client) List(ctx context.Context, labelSelector string) ([]WorkflowSummary, error) {
	wfList, err := c.dynamicClient.Resource(workflowGVR).Namespace(c.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("listing workflows: %w", err)
	}

	var summaries []WorkflowSummary
	for _, wf := range wfList.Items {
		summary := WorkflowSummary{
			Name:   wf.GetName(),
			Labels: wf.GetLabels(),
		}

		statusObj, found, _ := unstructured.NestedMap(wf.Object, "status")
		if found {
			if phase, ok := statusObj["phase"].(string); ok {
				summary.Phase = phase
			}
			if startedAt, ok := statusObj["startedAt"].(string); ok {
				summary.StartedAt = startedAt
			}
			if finishedAt, ok := statusObj["finishedAt"].(string); ok {
				summary.FinishedAt = finishedAt
			}
		}

		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// Cancel stops a running workflow by setting its shutdown field to "Stop".
func (c *Client) Cancel(ctx context.Context, name string) error {
	wf, err := c.dynamicClient.Resource(workflowGVR).Namespace(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting workflow %s for cancel: %w", name, err)
	}

	// Set spec.shutdown = "Stop" to gracefully cancel
	if err := unstructured.SetNestedField(wf.Object, "Stop", "spec", "shutdown"); err != nil {
		return fmt.Errorf("setting shutdown field: %w", err)
	}

	_, err = c.dynamicClient.Resource(workflowGVR).Namespace(c.namespace).Update(ctx, wf, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("updating workflow %s to cancel: %w", name, err)
	}

	return nil
}
