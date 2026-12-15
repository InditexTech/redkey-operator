// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The chaos specs prove that the cluster ends up right after a fault, not that the control plane
// behaved on the way: Robin recovers a panic and goes on, and a container of the operator or of Robin
// that is killed (an OOM kill, a crash, a failed liveness probe) comes back and the cluster converges
// anyway. The checks here find both, so the specs can fail on them.

const (
	// robinPanicsMetric is the counter of panics that Robin recovered, labelled by component.
	robinPanicsMetric = "redkey_robin_panics_total"
	// robinMetricsPort is the port of the metrics endpoint of Robin.
	robinMetricsPort = "8080"
	// previousLogLines is how many lines of the log of the previous container a problem shows.
	previousLogLines = 20
)

// ParsePanicCounters returns the value of redkey_robin_panics_total of every component in the text of a
// Prometheus exposition.
func ParsePanicCounters(exposition string) map[string]float64 {
	out := map[string]float64{}
	scanner := bufio.NewScanner(strings.NewReader(exposition))
	for scanner.Scan() {
		line := scanner.Text()
		rest, found := strings.CutPrefix(line, robinPanicsMetric+"{")
		if !found {
			continue
		}
		labels, value, found := strings.Cut(rest, "}")
		if !found {
			continue
		}
		component := "unknown"
		for _, l := range strings.Split(labels, ",") {
			if name, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(name) == "component" {
				component = strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			out[component] = n
		}
	}
	return out
}

// restartProblems describes the containers of a pod that were restarted or killed by themselves. A pod
// that a spec deletes is replaced by a new one, with a restart count of 0, so a restart is never the
// result of a deletion.
func restartProblems(what string, pod *corev1.Pod) []string {
	var problems []string
	for _, cs := range pod.Status.ContainerStatuses {
		last := cs.LastTerminationState.Terminated
		if cs.RestartCount == 0 && (last == nil || last.Reason != "OOMKilled") {
			continue
		}
		msg := fmt.Sprintf("a container of %s was restarted: pod %s, container %s, %d restarts", what, pod.Name,
			cs.Name, cs.RestartCount)
		if last != nil {
			msg += fmt.Sprintf(", last termination %q with exit code %d", last.Reason, last.ExitCode)
		}
		problems = append(problems, msg)
	}
	return problems
}

// OperatorProblems returns what shows that the operator of the namespace misbehaved: a container that
// was restarted by itself.
func OperatorProblems(ctx context.Context, clientset kubernetes.Interface, namespace string) ([]string, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: OperatorPodsSelector()})
	if err != nil {
		return nil, fmt.Errorf("listing the operator pods: %w", err)
	}
	var problems []string
	for i := range pods.Items {
		for _, p := range restartProblems("the operator", &pods.Items[i]) {
			problems = append(problems, p+previousLog(ctx, clientset, &pods.Items[i]))
		}
	}
	return problems, nil
}

// RobinProblems returns what shows that Robin misbehaved: a container that was restarted by itself and
// a panic that it recovered, read from its metrics through the pod proxy of the API server, which needs
// no tool in the image. A pod that is not running yet, or that does not answer, is skipped: there is
// nothing to read from it.
func RobinProblems(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) ([]string, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: RobinPodsSelector(clusterName),
	})
	if err != nil {
		return nil, fmt.Errorf("listing the Robin pods: %w", err)
	}
	var problems []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, p := range restartProblems("Robin", pod) {
			problems = append(problems, p+previousLog(ctx, clientset, pod))
		}
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		raw, err := clientset.CoreV1().Pods(namespace).ProxyGet("http", pod.Name, robinMetricsPort, "metrics", nil).DoRaw(ctx)
		if err != nil {
			continue
		}
		for component, n := range ParsePanicCounters(string(raw)) {
			if n > 0 {
				problems = append(problems, fmt.Sprintf("Robin recovered %g panics in the %s: pod %s", n, component, pod.Name))
			}
		}
	}
	return problems, nil
}

// ControlPlaneProblems returns every sign that the operator or Robin misbehaved (see OperatorProblems and
// RobinProblems), one line each.
func ControlPlaneProblems(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) ([]string, error) {
	problems, err := OperatorProblems(ctx, clientset, namespace)
	if err != nil {
		return nil, err
	}
	robin, err := RobinProblems(ctx, clientset, namespace, clusterName)
	if err != nil {
		return nil, err
	}
	return append(problems, robin...), nil
}

// previousLog returns the last lines of the log of the previous container of a pod that restarted, ready to
// be appended to a problem, or the empty string when there is none to read.
func previousLog(ctx context.Context, clientset kubernetes.Interface, pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.RestartCount == 0 {
			continue
		}
		tail := int64(previousLogLines)
		stream, err := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: cs.Name, Previous: true, TailLines: &tail,
		}).Stream(ctx)
		if err != nil {
			continue
		}
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, stream)
		_ = stream.Close()
		return fmt.Sprintf("\n  last lines of the previous container %s:\n%s", cs.Name,
			strings.TrimRight(buf.String(), "\n"))
	}
	return ""
}

// RequireControlPlaneHealthy fails when the operator or Robin show a problem (see ControlPlaneProblems).
func RequireControlPlaneHealthy(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) error {
	problems, err := ControlPlaneProblems(ctx, clientset, namespace, clusterName)
	return problemsError(problems, err)
}

// RequireOperatorHealthy fails when the operator shows a problem. A spec that deletes it on purpose calls it
// first: the new pod starts with a clean record, so the evidence of the old one would be lost.
func RequireOperatorHealthy(ctx context.Context, clientset kubernetes.Interface, namespace string) error {
	problems, err := OperatorProblems(ctx, clientset, namespace)
	return problemsError(problems, err)
}

// RequireRobinHealthy is RequireOperatorHealthy for Robin.
func RequireRobinHealthy(ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string) error {
	problems, err := RobinProblems(ctx, clientset, namespace, clusterName)
	return problemsError(problems, err)
}

func problemsError(problems []string, err error) error {
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("the control plane misbehaved:\n- %s", strings.Join(problems, "\n- "))
	}
	return nil
}
