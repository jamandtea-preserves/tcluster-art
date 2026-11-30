// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Client wraps a Kubernetes clientset with a target namespace and structured logger.
type Client struct {
	Clientset kubernetes.Interface
	Namespace string
	Logger    *slog.Logger
}

// NewClient creates a Client by trying in-cluster config first, then falling
// back to the KUBECONFIG environment variable, and finally ~/.kube/config.
func NewClient(namespace string, logger *slog.Logger) (*Client, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		logger.Info("in-cluster config not available, falling back to kubeconfig", "error", err)
		cfg, err = loadKubeconfig()
		if err != nil {
			return nil, fmt.Errorf("building kubernetes config: %w", err)
		}
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating kubernetes clientset: %w", err)
	}

	logger.Info("kubernetes client initialized", "namespace", namespace)
	return &Client{
		Clientset: clientset,
		Namespace: namespace,
		Logger:    logger,
	}, nil
}

// NewClientForTesting creates a Client backed by the provided clientset,
// intended for use with fake.NewSimpleClientset() in unit tests.
func NewClientForTesting(clientset kubernetes.Interface, namespace string, logger *slog.Logger) *Client {
	return &Client{
		Clientset: clientset,
		Namespace: namespace,
		Logger:    logger,
	}
}

// loadKubeconfig attempts to load a kubeconfig file from the KUBECONFIG
// environment variable or the default ~/.kube/config path.
func loadKubeconfig() (*rest.Config, error) {
	kubeconfigPath := os.Getenv("KUBECONFIG")
	if kubeconfigPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("determining home directory: %w", err)
		}
		kubeconfigPath = filepath.Join(home, ".kube", "config")
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig from %s: %w", kubeconfigPath, err)
	}
	return cfg, nil
}
