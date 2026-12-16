// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRedisEventLines(t *testing.T) {
	log := strings.Join([]string{
		"1:M 16 Dec 2026 09:45:08.814 * Connection with replica client id #6 lost.",
		"1:M 16 Dec 2026 09:45:09.796 * Address updated for node 370dbb (), now 10.244.0.43:6379",
		"1:M 16 Dec 2026 09:45:10.000 * Background saving terminated with success",
		"1:S 16 Dec 2026 09:45:36.888 # Cluster state changed: fail",
		"1:S 16 Dec 2026 09:45:40.000 # Something went wrong",
		"1:S 16 Dec 2026 09:45:51.590 * Cluster state changed: ok",
		"1:M 16 Dec 2026 09:45:52.000 # WARNING: Redis does not require authentication and is not protected",
		"",
	}, "\n")

	got := RedisEventLines(log, 10)
	if len(got) != 4 {
		t.Fatalf("got %d lines, want the address change, the two state changes and the warning:\n%s",
			len(got), strings.Join(got, "\n"))
	}
	for _, l := range got {
		if strings.Contains(l, "Background saving") || strings.Contains(l, "Connection with replica") {
			t.Errorf("%q says nothing about the cluster", l)
		}
	}
	if last := RedisEventLines(log, 2); len(last) != 2 || !strings.Contains(last[1], "state changed: ok") {
		t.Errorf("the last lines are kept, got %v", last)
	}
}

func TestTailLines(t *testing.T) {
	if got := TailLines("a\nb\nc\n", 2); len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Errorf("got %v, want the last two lines", got)
	}
	if got := TailLines("a\nb\n", 5); len(got) != 2 {
		t.Errorf("a short text is kept whole, got %v", got)
	}
	if got := TailLines("", 5); got != nil {
		t.Errorf("an empty log has no lines, got %v", got)
	}
}

func TestPodWindowLine(t *testing.T) {
	since := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	pod := func(name string, created time.Time, restarts int32) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(created)},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{RestartCount: restarts}},
			},
		}
	}

	older := pod("redis-cluster-0", since.Add(-time.Hour), 0)
	if got := PodWindowLine(older, since); !strings.Contains(got, "older than the window") {
		t.Errorf("got %q", got)
	}
	replaced := pod("redis-cluster-2", since.Add(95*time.Second), 2)
	got := PodWindowLine(replaced, since)
	if !strings.Contains(got, "created 1m35s into the window") || !strings.Contains(got, "2 restarts") {
		t.Errorf("a replacement says when it was created and its restarts, got %q", got)
	}
}

func TestWindowDiagnosticsNamesEveryPod(t *testing.T) {
	since := time.Now().Add(-time.Minute)
	mk := func(name, component string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "ns",
				CreationTimestamp: metav1.NewTime(since.Add(-time.Hour)),
				Labels:            map[string]string{clusterLabel: "redis-cluster", componentLabel: component},
			},
		}
	}
	clientset := fake.NewSimpleClientset(mk("redis-cluster-0", "redis"), mk("redis-cluster-robin-x", "robin"))

	out := WindowDiagnostics(context.Background(), clientset, "ns", "redis-cluster", since)
	for _, want := range []string{"WINDOW DIAGNOSTICS", "redis-cluster-0", "Robin redis-cluster-robin-x"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report must mention %q:\n%s", want, out)
		}
	}
}
