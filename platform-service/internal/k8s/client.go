// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"os"
	"path/filepath"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	Namespace      = "comfyui"
	LabelApp       = "app.kubernetes.io/name"
	LabelWorkspace = "comfyui.jamandtea.net/workspace"
	LabelType      = "comfyui.jamandtea.net/type"
	AppName        = "comfyui"
)

type Client struct {
	clientset     kubernetes.Interface
	DynamicClient dynamic.Interface
}

func NewClient() (*Client, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		// Fall back to kubeconfig for local dev
		kubeconfig := os.Getenv("KUBECONFIG")
		if kubeconfig == "" {
			home, _ := os.UserHomeDir()
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, err
		}
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}

	dynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}

	return &Client{clientset: clientset, DynamicClient: dynClient}, nil
}
