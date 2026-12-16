// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// windowRobinLines is how many lines of the log of Robin a window report keeps.
	windowRobinLines = 120
	// windowRedisLines is how many lines of cluster events a window report keeps for each Redis pod.
	windowRedisLines = 30
)

// redisEventMarkers are what makes a line of the log of a Redis node say something about the state of the
// cluster, its failures and its failovers, as opposed to the synchronizations, the saves and the rest.
var redisEventMarkers = []string{
	"Cluster state changed",
	"FAIL",
	"failing",
	"ailover",
	"Address updated",
	"Node configuration",
	"Marking node",
	"Clear FAIL",
	"Configuration change",
	"Slot",
	"slot",
}

// RedisEventLines returns the last max lines of the log of a Redis node that say something about the state of
// the cluster, and every warning (the lines with the # level) except the ones that Redis prints at every start
// (# WARNING: ...), in order. A node that was lost has its log gone with its pod, so what is left is what the
// nodes that survived logged.
func RedisEventLines(log string, max int) []string {
	var kept []string
	for _, line := range strings.Split(log, "\n") {
		if line == "" || strings.Contains(line, " # WARNING:") {
			continue
		}
		if strings.Contains(line, " # ") || containsAny(line, redisEventMarkers) {
			kept = append(kept, line)
		}
	}
	if len(kept) > max {
		kept = kept[len(kept)-max:]
	}
	return kept
}

// TailLines returns the last n lines of a text.
func TailLines(text string, n int) []string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func containsAny(line string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// PodWindowLine describes a pod relative to the start of a window: whether it is older than the window or was
// created in it (a pod created in the window is a replacement, and its log starts after the fault), its phase
// and how many times its containers restarted.
func PodWindowLine(pod *corev1.Pod, since time.Time) string {
	age := "older than the window"
	if pod.CreationTimestamp.After(since) {
		age = fmt.Sprintf("created %s into the window", pod.CreationTimestamp.Sub(since).Round(time.Second))
	}
	var restarts int32
	for i := range pod.Status.ContainerStatuses {
		restarts += pod.Status.ContainerStatuses[i].RestartCount
	}
	return fmt.Sprintf("%s: %s, %s, %d restarts", pod.Name, pod.Status.Phase, age, restarts)
}

// WindowDiagnostics describes what is left, after a window in which the client saw more than its limits, of what
// the cluster did: the pods and whether each was replaced, the log of Robin since the window began, and, for each
// Redis pod, the lines of its log that say something about the state of the cluster. The window already ended,
// so this is evidence and not a timeline: a log that was lost with its pod is not here, but the survivors log
// when the cluster state changed, which tells for how long the cluster refused writes. It never fails: what it
// cannot read it says.
func WindowDiagnostics(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string, since time.Time,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== WINDOW DIAGNOSTICS since %s ===\n", since.Format("15:04:05"))
	sinceTime := metav1.NewTime(since)

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", clusterLabel, clusterName),
	})
	if err != nil {
		fmt.Fprintf(&b, "cannot list the pods: %v\n", err)
		return b.String()
	}
	b.WriteString("Pods:\n")
	for i := range pods.Items {
		fmt.Fprintf(&b, "  %s\n", PodWindowLine(&pods.Items[i], since))
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		switch pod.Labels[componentLabel] {
		case "robin":
			raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				SinceTime: &sinceTime,
			}).DoRaw(ctx)
			if err != nil {
				fmt.Fprintf(&b, "Robin %s: cannot read its log: %v\n", pod.Name, err)
				continue
			}
			lines := TailLines(string(raw), windowRobinLines)
			fmt.Fprintf(&b, "Robin %s, the last %d lines since the window began:\n", pod.Name, len(lines))
			for _, l := range lines {
				fmt.Fprintf(&b, "  %s\n", l)
			}
		case "redis":
			raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: RedisContainer, SinceTime: &sinceTime,
			}).DoRaw(ctx)
			if err != nil {
				fmt.Fprintf(&b, "Redis %s: cannot read its log: %v\n", pod.Name, err)
				continue
			}
			lines := RedisEventLines(string(raw), windowRedisLines)
			if len(lines) == 0 {
				continue
			}
			fmt.Fprintf(&b, "Redis %s, cluster events since the window began:\n", pod.Name)
			for _, l := range lines {
				fmt.Fprintf(&b, "  %s\n", l)
			}
		}
	}
	b.WriteString("=== END WINDOW DIAGNOSTICS ===\n")
	return b.String()
}
