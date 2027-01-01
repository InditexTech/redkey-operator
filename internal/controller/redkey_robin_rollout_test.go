// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

func TestPreviousRobin(t *testing.T) {
	cluster := &redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Name: "rk", Namespace: "ns"}}
	pod := func(name, hash string, mutate ...func(*corev1.Pod)) *corev1.Pod {
		labels := robinBaseLabels(cluster)
		labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: labels}}
		p.Status.Phase = corev1.PodRunning
		for _, m := range mutate {
			m(p)
		}
		return p
	}
	deletedIn := func(d time.Duration) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(d)}
			p.Finalizers = []string{"test/keep"}
		}
	}
	waitingFor := func(reason string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodPending
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
			}}
		}
	}
	rollingOut := appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1}
	rolledOut := appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1}

	for name, tc := range map[string]struct {
		status appsv1.DeploymentStatus
		pods   []client.Object
		want   string
	}{
		"no Robin runs": {appsv1.DeploymentStatus{}, nil, ""},
		"the Deployment controller has not seen the change": {
			appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1},
			[]client.Object{pod("old", "a")}, "the previous Robin is still running",
		},
		"the new pod starts": {
			rollingOut, []client.Object{pod("old", "a"), pod("new", "b", waitingFor("ContainerCreating"))},
			"the previous Robin is still running",
		},
		"the image of the new pod does not exist": {
			rollingOut, []client.Object{pod("old", "a"), pod("new", "b", waitingFor("ImagePullBackOff"))},
			"the previous Robin is still running, and the new one (pod new) does not start: ImagePullBackOff",
		},
		"the old pod is stopping": {
			rolledOut, []client.Object{pod("old", "a", deletedIn(20*time.Second)), pod("new", "b")},
			"the previous Robin (pod old) is stopping",
		},
		"the old pod ended": {
			rolledOut, []client.Object{pod("old", "a", deletedIn(20*time.Second), func(p *corev1.Pod) {
				p.Status.Phase = corev1.PodSucceeded
			}), pod("new", "b")}, "",
		},
		"the old pod is on a node that does not answer": {
			rolledOut, []client.Object{pod("old", "a", deletedIn(-2*robinTerminationMargin)), pod("new", "b")}, "",
		},
		"the rollout is over":                           {rolledOut, []client.Object{pod("new", "b")}, ""},
		"a pod is replaced by one of the same template": {rolledOut, []client.Object{pod("x", "b", deletedIn(20*time.Second)), pod("y", "b")}, ""},
		"the current Robin does not start":              {rolledOut, []client.Object{pod("new", "b", waitingFor("CrashLoopBackOff"))}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := runtime.NewScheme()
			require.NoError(t, appsv1.AddToScheme(s))
			require.NoError(t, corev1.AddToScheme(s))
			objects := append([]client.Object{&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "rk-robin", Namespace: "ns", Generation: 2}, Status: tc.status,
			}}, tc.pods...)
			r := &RedkeyReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()}

			got, err := r.previousRobin(context.Background(), cluster)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
