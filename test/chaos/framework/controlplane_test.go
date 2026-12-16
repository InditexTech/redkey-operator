// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParsePanicCounters(t *testing.T) {
	exposition := `# HELP redkey_robin_panics_total Panics recovered by Robin, by component.
# TYPE redkey_robin_panics_total counter
redkey_robin_panics_total{component="reconciler"} 0
redkey_robin_panics_total{component="metrics-collector"} 3
redkey_robin_panics_total{component="metrics-server", extra="x"} 1
redkey_robin_build_info{version="main"} 1
go_goroutines 42
`
	want := map[string]float64{"reconciler": 0, "metrics-collector": 3, "metrics-server": 1}
	if got := ParsePanicCounters(exposition); !reflect.DeepEqual(got, want) {
		t.Fatalf("ParsePanicCounters = %v, want %v", got, want)
	}
	if got := ParsePanicCounters("go_goroutines 42\n"); len(got) != 0 {
		t.Fatalf("a text without the counter has no component, got %v", got)
	}
}

func podWith(statuses ...corev1.ContainerStatus) *corev1.Pod {
	pod := &corev1.Pod{}
	pod.Name = "robin-0"
	pod.Status.ContainerStatuses = statuses
	return pod
}

func TestRestartProblems(t *testing.T) {
	clean := corev1.ContainerStatus{Name: "robin"}
	if got := restartProblems("Robin", podWith(clean)); len(got) != 0 {
		t.Fatalf("a container that never restarted is not a problem, got %v", got)
	}

	restarted := corev1.ContainerStatus{
		Name: "robin", RestartCount: 2,
		LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 2},
		},
	}
	got := restartProblems("Robin", podWith(clean, restarted))
	if len(got) != 1 || !strings.Contains(got[0], "pod robin-0") || !strings.Contains(got[0], "2 restarts") ||
		!strings.Contains(got[0], `"Error" with exit code 2`) {
		t.Fatalf("a restarted container must be described with its pod, count and last termination, got %v", got)
	}

	oom := corev1.ContainerStatus{
		Name: "manager",
		LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137},
		},
	}
	if got := restartProblems("the operator", podWith(oom)); len(got) != 1 || !strings.Contains(got[0], "OOMKilled") {
		t.Fatalf("an OOM kill is a problem even without a restart count, got %v", got)
	}
}

func TestDeleteRobinPodsRefusesWhenRobinRestarted(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "robin-0", Namespace: "ns",
		Labels: map[string]string{clusterLabel: "c", componentLabel: "robin"},
	}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "robin", RestartCount: 1}}
	clientset := fake.NewSimpleClientset(pod)

	err := DeleteRobinPods(context.Background(), clientset, "ns", "c")
	if err == nil || !strings.Contains(err.Error(), "the control plane misbehaved") {
		t.Fatalf("DeleteRobinPods must fail on a Robin that restarted, got %v", err)
	}
	_, getErr := clientset.CoreV1().Pods("ns").Get(context.Background(), "robin-0", metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("the pod, and the evidence in it, must not be deleted: %v", getErr)
	}
}
