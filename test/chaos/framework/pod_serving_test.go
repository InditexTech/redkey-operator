// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A pod that an upgrade recycles or a scale removes is not there to be hit by a fault that the soak planned from a
// topology read a moment before (redkey-operator#265, run 50875555115: the upgrade was recreating the pod that the
// soak had chosen to partition).
func TestPodServing(t *testing.T) {
	now := metav1.NewTime(time.Now())
	pod := func(name string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Status:     corev1.PodStatus{Phase: phase},
		}
		if deleting {
			p.DeletionTimestamp = &now
		}
		return p
	}
	cs := fake.NewSimpleClientset(
		pod("running", corev1.PodRunning, false),
		pod("terminating", corev1.PodRunning, true),
		pod("finished", corev1.PodSucceeded, false),
		pod("pending", corev1.PodPending, false),
	)

	for name, want := range map[string]bool{
		"running":     true,
		"terminating": false, // still Running, but being deleted: it is the one that is replaced
		"finished":    false, // the state of the pod that was recycled in the soak
		"pending":     false,
		"not-there":   false,
	} {
		got, err := PodServing(context.Background(), cs, "ns", name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("PodServing(%s) = %v, want %v", name, got, want)
		}
	}
}
