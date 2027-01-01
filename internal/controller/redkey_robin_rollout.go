// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

const (
	// robinRolloutPoll is how often a Redkey that waits for its previous Robin is reconciled. The end of a pod is not
	// an event of the operator, which does not watch pods.
	robinRolloutPoll = 3 * time.Second
	// robinTerminationMargin is how long after its deletion deadline a Robin pod is still waited for. The kubelet has
	// killed it by then; a pod that stays is on a node that does not answer, and waiting for it would have no end.
	robinTerminationMargin = time.Minute
)

// previousRobin returns why the configuration of a spec change cannot be created yet, or an empty string when it can: a
// Robin of a previous pod template is still running. It would take the new configuration before the Robin that it is
// for: a rolling upgrade that it starts is one that the new Robin may not be able to go on with, and a field that it
// does not know is marked as applied without being applied (redkey-operator#307).
//
// A Robin that is only down, or whose pod is being replaced by one of the same template, is not waited for: a
// configuration that nobody reads yet does no harm. It reads from the API server, because what it looks for is the
// rollout that the operator may have started a moment ago.
func (r *RedkeyReconciler) previousRobin(ctx context.Context, cluster *redisv1.Redkey) (string, error) {
	// The Deployment is read first: once it says that the rollout is over, the pod that it replaced is being deleted.
	var deployment appsv1.Deployment
	key := types.NamespacedName{Name: cluster.Name + "-robin", Namespace: cluster.Namespace}
	if err := r.apiReader().Get(ctx, key, &deployment); err != nil {
		return "", fmt.Errorf("getting the Robin Deployment: %w", err)
	}
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels(robinBaseLabels(cluster))); err != nil {
		return "", fmt.Errorf("listing the Robin pods: %w", err)
	}
	var live, stopping []corev1.Pod
	for _, pod := range pods.Items {
		switch {
		case pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
		case pod.DeletionTimestamp == nil:
			live = append(live, pod)
		case time.Since(pod.DeletionTimestamp.Time) < robinTerminationMargin:
			stopping = append(stopping, pod)
		}
	}
	if len(live)+len(stopping) == 0 {
		return "", nil
	}

	status := deployment.Status
	if status.ObservedGeneration < deployment.Generation || status.UpdatedReplicas < status.Replicas {
		return "the previous Robin is still running" + notStarted(live), nil
	}
	// The rollout is over, so the pods that are not stopping are the ones of the current template.
	current := map[string]bool{}
	for _, pod := range live {
		current[pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]] = true
	}
	for _, pod := range stopping {
		if !current[pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]] {
			return fmt.Sprintf("the previous Robin (pod %s) is stopping", pod.Name), nil
		}
	}
	return "", nil
}

// notStarted says which of the pods does not start and why, for instance because its image cannot be pulled.
func notStarted(pods []corev1.Pod) string {
	for _, pod := range pods {
		for _, c := range pod.Status.ContainerStatuses {
			if w := c.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" {
				return fmt.Sprintf(", and the new one (pod %s) does not start: %s", pod.Name, w.Reason)
			}
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason != "" {
				return fmt.Sprintf(", and the new one (pod %s) does not start: %s", pod.Name, c.Reason)
			}
		}
	}
	return ""
}
