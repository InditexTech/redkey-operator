// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
	// evictionRetryInterval is how often a rejected eviction is retried, as kubectl drain does.
	evictionRetryInterval = 2 * time.Second
)

// WorkerNodes returns the nodes that can run workloads: not the control plane.
func WorkerNodes(ctx context.Context, clientset kubernetes.Interface) ([]corev1.Node, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var workers []corev1.Node
	for _, n := range nodes.Items {
		if _, isControlPlane := n.Labels[controlPlaneLabel]; isControlPlane {
			continue
		}
		workers = append(workers, n)
	}
	return workers, nil
}

// SetNodeUnschedulable cordons or uncordons a node.
func SetNodeUnschedulable(ctx context.Context, clientset kubernetes.Interface, name string, unschedulable bool) error {
	patch := fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, unschedulable)
	if _, err := clientset.CoreV1().Nodes().Patch(ctx, name, types.StrategicMergePatchType, []byte(patch),
		metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("setting node %s unschedulable=%t: %w", name, unschedulable, err)
	}
	return nil
}

// EvictPod evicts a pod through the Eviction API, so the PodDisruptionBudget is enforced, and
// retries while the API server rejects it (HTTP 429, as it does when the budget has no disruption
// left) until timeout. It returns how long the eviction was blocked before the API server accepted
// it: zero when it was accepted at once.
func EvictPod(
	ctx context.Context, clientset kubernetes.Interface, namespace, name string, timeout time.Duration,
) (time.Duration, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	rejected := false
	for {
		err := clientset.PolicyV1().Evictions(namespace).Evict(ctx, &policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		})
		switch {
		case err == nil || apierrors.IsNotFound(err):
			if rejected {
				return time.Since(start), nil
			}
			return 0, nil
		case !apierrors.IsTooManyRequests(err):
			return 0, fmt.Errorf("evicting pod %s/%s: %w", namespace, name, err)
		}
		rejected = true
		if time.Now().After(deadline) {
			return time.Since(start), fmt.Errorf("eviction of pod %s/%s still rejected after %s: %w",
				namespace, name, timeout, err)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), ctx.Err()
		case <-time.After(evictionRetryInterval):
		}
	}
}

// PodDisruptionBudget returns the PodDisruptionBudget Robin creates for the cluster.
func PodDisruptionBudget(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) (*policyv1.PodDisruptionBudget, error) {
	return clientset.PolicyV1().PodDisruptionBudgets(namespace).Get(ctx, clusterName+"-pdb", metav1.GetOptions{})
}
