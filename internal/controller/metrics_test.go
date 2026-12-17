// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// gatherConditions returns the redkey_status_condition samples of one Redkey, keyed by
// "condition/status/reason".
func gatherConditions(t *testing.T, c prometheus.Collector, key types.NamespacedName) map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(c))
	families, err := reg.Gather()
	require.NoError(t, err)

	series := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "redkey_status_condition" {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["namespace"] != key.Namespace || labels["name"] != key.Name {
				continue
			}
			series[labels["condition"]+"/"+labels["status"]+"/"+labels["reason"]] = m.GetGauge().GetValue()
		}
	}
	return series
}

func TestConditionCollector_ExportsStateSetPerCondition(t *testing.T) {
	c := newConditionCollector()
	key := types.NamespacedName{Namespace: "example", Name: "cache"}

	c.set(key, []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ScaledToZero", Message: "not exported"},
		{Type: redisv1.ConditionHealthy, Status: metav1.ConditionUnknown, Reason: "ScaledToZero"},
	})

	assert.Equal(t, map[string]float64{
		"Ready/true/ScaledToZero":      1,
		"Ready/false/ScaledToZero":     0,
		"Ready/unknown/ScaledToZero":   0,
		"Healthy/true/ScaledToZero":    0,
		"Healthy/false/ScaledToZero":   0,
		"Healthy/unknown/ScaledToZero": 1,
	}, gatherConditions(t, c, key))
}

func TestConditionCollector_ExportsProgressingWithItsReasons(t *testing.T) {
	c := newConditionCollector()
	key := types.NamespacedName{Namespace: "example", Name: "cache"}

	c.set(key, []metav1.Condition{
		{Type: redisv1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: redisv1.ReasonNoProgress, Message: "not exported"},
	})
	assert.Equal(t, map[string]float64{
		"Progressing/true/NoProgress":    0,
		"Progressing/false/NoProgress":   1,
		"Progressing/unknown/NoProgress": 0,
	}, gatherConditions(t, c, key))

	// The operation ends: the series of the reason NoProgress are replaced, not left behind.
	c.set(key, []metav1.Condition{{Type: redisv1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: "Idle"}})
	assert.Equal(t, map[string]float64{
		"Progressing/true/Idle":    1,
		"Progressing/false/Idle":   0,
		"Progressing/unknown/Idle": 0,
	}, gatherConditions(t, c, key))
}

func TestConditionCollector_ReplacesAndForgetsSeries(t *testing.T) {
	c := newConditionCollector()
	key := types.NamespacedName{Namespace: "example", Name: "cache"}
	other := types.NamespacedName{Namespace: "example", Name: "other"}

	c.set(key, []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ScaledToZero"},
		{Type: redisv1.ConditionHealthy, Status: metav1.ConditionUnknown, Reason: "ScaledToZero"},
	})
	c.set(other, []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "StatusAggregated"}})

	// Status and reason change, Healthy disappears and a duplicated type is ignored.
	c.set(key, []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse, Reason: "ScalingFromZero"},
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Duplicate"},
	})
	assert.Equal(t, map[string]float64{
		"Ready/true/ScalingFromZero":    0,
		"Ready/false/ScalingFromZero":   1,
		"Ready/unknown/ScalingFromZero": 0,
	}, gatherConditions(t, c, key))

	c.set(key, nil)
	assert.Empty(t, gatherConditions(t, c, key))

	c.set(key, []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "StatusAggregated"}})
	c.forget(key)
	assert.Empty(t, gatherConditions(t, c, key))
	assert.Len(t, gatherConditions(t, c, other), 3, "other Redkeys keep their series")
}

// TestReconcile_RebuildsConditionMetricsWithoutActiveConfig covers a Redkey scaled to zero, which
// has no RedkeyConfig, reconciled after an operator restart (empty in-memory metrics).
func TestReconcile_RebuildsConditionMetricsWithoutActiveConfig(t *testing.T) {
	s := getScheme()
	key := types.NamespacedName{Name: "restarted", Namespace: "default"}
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 2},
		Spec:       redisv1.RedkeySpec{Primaries: 0, Ephemeral: true, Robin: redisv1.RobinSpec{Image: "robin:latest"}},
		Status:     redkeyStatusScaledToZero(2),
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()
	r := &RedkeyReconciler{
		Client: fakeClient,
		// The steady state must not list from the API server on every resync.
		APIReader:      &listErrClient{Client: fakeClient},
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}
	redkeyStatusConditions.forget(key)

	_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)

	series := gatherConditions(t, redkeyStatusConditions, key)
	// Four lifecycle conditions and every health condition, each as a state set of three series.
	assert.Len(t, series, (4+len(healthConditionTypes))*3)
	assert.Equal(t, 1.0, series["Ready/true/ScaledToZero"])
	assert.Equal(t, 1.0, series["Progressing/true/ScaledToZero"])
	assert.Equal(t, 1.0, series["Healthy/unknown/ScaledToZero"])
	assert.Equal(t, 0.0, series["Healthy/false/ScaledToZero"])
}

func TestReconcile_NotFoundRemovesConditionMetrics(t *testing.T) {
	s := getScheme()
	key := types.NamespacedName{Name: "deleted", Namespace: "default"}
	redkeyStatusConditions.set(key, []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ScaledToZero"}})
	r := &RedkeyReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}

	_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)

	assert.Empty(t, gatherConditions(t, redkeyStatusConditions, key))
}
