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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func TestRecoveryUnitNeverShrinksBelowTheSlowestPodOfAFastEnvironment(t *testing.T) {
	if got := RecoveryUnit(5*time.Second, 14*time.Second); got != 19*time.Second {
		t.Errorf("unit = %s, want the node timeout plus the pod Ready time: 19s", got)
	}
	if got := RecoveryUnit(5*time.Second, 2*time.Second); got != 15*time.Second {
		t.Errorf("unit = %s, want 15s: a pod that is Ready in 2 s counts as 10 s", got)
	}
}

func TestRecoveryBoundsAreCountedInUnitsAndAMissingMeasureIsLeftOut(t *testing.T) {
	bounds := RecoveryBounds{Back: 8, Waited: 6.5, Exposure: 8}
	allow := bounds.Allow(20*time.Second, 1, 1)
	if allow.Back != 160*time.Second || allow.Waited != 130*time.Second || allow.Exposure != 160*time.Second {
		t.Fatalf("allowance = %+v, want 160s, 130s and 160s", allow)
	}
	if got := bounds.Allow(20*time.Second, 2, 1).Back; got != 320*time.Second {
		t.Errorf("a factor of 2 gives %s, want 320s", got)
	}
	if got := bounds.Allow(20*time.Second, 1, 3).Back; got != 160*time.Second {
		t.Errorf("an operation, whose bounds do not scale, gives %s with 3 faults, want 160s", got)
	}
	perFault := RecoveryBounds{Back: 8, PerFault: true}
	if got := perFault.Allow(20*time.Second, 1, 3).Back; got != 480*time.Second {
		t.Errorf("3 faults give %s, want 480s: each one restarts the recovery", got)
	}
	if got := perFault.Allow(20*time.Second, 1, 0).Back; got != 160*time.Second {
		t.Errorf("no faults give %s, want the bound of one", got)
	}

	within := RecoveryMeasure{Back: 160 * time.Second, Waited: 130 * time.Second, Exposure: 90 * time.Second}
	if v := allow.Violations(within); len(v) != 0 {
		t.Errorf("a window that is exactly at its bounds has violations: %v", v)
	}
	over := RecoveryMeasure{Back: 161 * time.Second, Waited: 20 * time.Second, Exposure: 200 * time.Second}
	if v := allow.Violations(over); len(v) != 2 {
		t.Errorf("violations = %v, want the recovery since the fault and the exposure", v)
	}

	// A window with no fault has neither of those, and a bound of zero is not a bound.
	noFault := RecoveryMeasure{Waited: 12 * time.Second}
	if v := allow.Violations(noFault); len(v) != 0 {
		t.Errorf("violations of a window with no fault: %v", v)
	}
	if v := (RecoveryBounds{}).Allow(20*time.Second, 1, 1).Violations(over); len(v) != 0 {
		t.Errorf("violations with no bounds: %v", v)
	}
	if got := allow.Usage(noFault); got != "waited 12s of 2m10s" {
		t.Errorf("usage = %q, want only the wait of a window with no fault", got)
	}
	if got := (RecoveryBounds{}).Allow(20*time.Second, 1, 1).Usage(over); got != "" {
		t.Errorf("usage with no bounds = %q, want none", got)
	}
}

func TestPodReadyTimeTakesTheSlowestPod(t *testing.T) {
	created := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)
	pod := func(name string, readyAfter time.Duration) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "ns", Labels: e2e.RedisPodLabels("c"), CreationTimestamp: metav1.NewTime(created),
			},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(created.Add(readyAfter)),
			}}},
		}
	}
	c := fake.NewClientBuilder().WithObjects(pod("c-0", 9*time.Second), pod("c-1", 14*time.Second)).Build()

	if got := PodReadyTime(context.Background(), c, "ns", "c"); got != 14*time.Second {
		t.Errorf("pod Ready time = %s, want 14s, the slowest pod", got)
	}
	if got := PodReadyTime(context.Background(), c, "other", "c"); got != DefaultPodReady {
		t.Errorf("pod Ready time with no pods = %s, want the default %s", got, DefaultPodReady)
	}
}
