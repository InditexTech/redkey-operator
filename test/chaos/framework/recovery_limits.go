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
	"sigs.k8s.io/controller-runtime/pkg/client"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

const (
	// DefaultPodReady is what a pod is taken to need to be Ready when it cannot be measured.
	DefaultPodReady = 15 * time.Second
	// minPodReady keeps a fast environment from making the recovery unit so small that a recovery which
	// is as slow as any other would not fit in it.
	minPodReady = 10 * time.Second
)

// RecoveryUnit is what the time of a recovery is counted in: the cluster-node-timeout, which is how long a
// node takes to be flagged as failing, plus the time a pod takes to be Ready, which is how long it takes to
// be replaced. Both depend on the environment, so the bounds hold in a slower or a faster one.
func RecoveryUnit(nodeTimeout, podReady time.Duration) time.Duration {
	return nodeTimeout + max(podReady, minPodReady)
}

// PodReadyTime returns how long the Redis pods of the cluster took to be Ready since they were created, the
// longest of them, or DefaultPodReady when no pod says when it was.
func PodReadyTime(ctx context.Context, c client.Client, namespace, clusterName string) time.Duration {
	pods := &corev1.PodList{}
	labels := client.MatchingLabels(e2e.RedisPodLabels(clusterName))
	if err := c.List(ctx, pods, client.InNamespace(namespace), labels); err != nil {
		return DefaultPodReady
	}
	var longest time.Duration
	for i := range pods.Items {
		for _, cond := range pods.Items[i].Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				longest = max(longest, cond.LastTransitionTime.Sub(pods.Items[i].CreationTimestamp.Time))
			}
		}
	}
	if longest <= 0 {
		return DefaultPodReady
	}
	return longest
}

// RecoveryBounds bound how long a window takes to recover, in recovery units (see RecoveryUnit). A bound of
// zero leaves that measure out.
type RecoveryBounds struct {
	// Back is the time from the first fault of the window until the cluster is back.
	Back float64
	// Waited is the time the spec waited for the cluster to be back after it had done everything of the window.
	Waited float64
	// Exposure is the time from the first fault until every replica was linked again, an upper bound of how
	// long a shard was without a second copy.
	Exposure float64
	// PerFault multiplies the bounds by the number of faults of the window, for the windows that are a fault or a few of
	// them: each one restarts the recovery. An operation does not scale, because how long it takes is not the faults'.
	PerFault bool
}

// WithRecovery returns the limits with other bounds for the recovery, for a window whose client limits are those of
// a kind of window and whose recovery is that of another: an operation that is much longer than the fault in it.
func (l ClientLimits) WithRecovery(r RecoveryBounds) ClientLimits {
	l.Recovery = r
	return l
}

// RecoveryScaleDownWithCrash are the bounds of a scale-down in which a primary of a kept shard crashes: the pod is
// recreated and the scale-down goes on after it. It recovers in 21 s to 35 s on a hosted runner (four runs, with a
// recovery unit of 19 s to 23 s). Before redkey-robin#132 Robin waited about 90 s for the address of the pod that it
// had deleted and it took from 2 min to 3 min 44 s, 5 to 8 units: 4 units fail a return of that stall and leave the
// worst run at 38 % to 45 % of the bound.
var RecoveryScaleDownWithCrash = RecoveryBounds{Back: 4, Waited: 4, Exposure: 4}

// RecoveryMeasure is what a window took to recover. A zero Back or Exposure is a measure that the window
// does not have: it had no fault, or the cluster has no replicas.
type RecoveryMeasure struct {
	Back, Waited, Exposure time.Duration
}

// RecoveryAllowance is what RecoveryBounds allow for a given recovery unit and factor.
type RecoveryAllowance struct {
	Back, Waited, Exposure time.Duration
}

// Allow computes what the bounds allow with a recovery unit, multiplied by factor and, when the bounds scale with
// them, by the number of faults of the window.
func (b RecoveryBounds) Allow(unit time.Duration, factor float64, faults int) RecoveryAllowance {
	if b.PerFault {
		factor *= float64(max(faults, 1))
	}
	of := func(units float64) time.Duration { return time.Duration(units * factor * float64(unit)) }
	return RecoveryAllowance{Back: of(b.Back), Waited: of(b.Waited), Exposure: of(b.Exposure)}
}

// Violations returns what the window took beyond the allowance, one line each.
func (a RecoveryAllowance) Violations(m RecoveryMeasure) []string {
	var v []string
	check := func(name string, took, allowed time.Duration) {
		if allowed > 0 && took > allowed {
			v = append(v, fmt.Sprintf("%s took %s, above %s", name, RoundDuration(took), RoundDuration(allowed)))
		}
	}
	check("the recovery since the first fault", m.Back, a.Back)
	check("the wait for the cluster", m.Waited, a.Waited)
	check("the exposure of a shard without a linked replica", m.Exposure, a.Exposure)
	return v
}

// Usage describes how much of the allowance the window used, for the logs and for calibrating. The measures that
// the window does not have or the bounds do not cover are left out.
func (a RecoveryAllowance) Usage(m RecoveryMeasure) string {
	var parts []string
	add := func(name string, took, allowed time.Duration) {
		if allowed > 0 && (took > 0 || name == "waited") {
			parts = append(parts, fmt.Sprintf("%s %s of %s", name, RoundDuration(took), RoundDuration(allowed)))
		}
	}
	add("back", m.Back, a.Back)
	add("waited", m.Waited, a.Waited)
	add("exposure", m.Exposure, a.Exposure)
	return strings.Join(parts, ", ")
}
