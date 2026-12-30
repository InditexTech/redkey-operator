// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

func TestRedkeyReconciler_ResolvesScaleDownPolicyForRobin(t *testing.T) {
	for _, tt := range []struct {
		legacy, scale, deletion, want bool
	}{
		{false, false, false, false},
		{false, true, false, true},
		{false, false, true, false},
		{true, false, false, true},
	} {
		cluster := &redisv1.Redkey{
			ObjectMeta: metav1.ObjectMeta{Name: "policies", Namespace: "default"},
			Spec: redisv1.RedkeySpec{
				Ephemeral: true, Primaries: 3, DeletePVC: new(tt.legacy),
				DeletePVCOnScaleDown: new(tt.scale), DeletePVCOnDeletion: new(tt.deletion),
			},
		}
		c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster).
			WithStatusSubresource(cluster, &redisv1.RedkeyConfig{}).Build()
		r := &RedkeyReconciler{Client: c, Scheme: getScheme()}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)
		var configs redisv1.RedkeyConfigList
		require.NoError(t, c.List(t.Context(), &configs))
		require.Len(t, configs.Items, 1)
		require.Equal(t, new(tt.want), configs.Items[0].Spec.DeletePVC)
	}
}

func TestRedkeyReconciler_CreateFirstConfig(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral:    true,
			Primaries:    3,
			Availability: &redisv1.Availability{Readiness: redisv1.ReadinessTCP},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster, &redisv1.RedkeyConfig{}).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	// Check that a RedkeyConfig was created
	var configList redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configList, client.InNamespace("default"))
	require.NoError(t, err)
	require.Len(t, configList.Items, 1)

	config := configList.Items[0]
	var storedConfig redisv1.RedkeyConfig
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: config.Name, Namespace: config.Namespace}, &storedConfig)
	require.NoError(t, err)

	assert.Equal(t, "test-cluster-1", config.Name)
	assert.Equal(t, 1, config.Spec.Sequence)
	assert.Equal(t, cluster.Spec.Availability, config.Spec.Availability)
	assert.Empty(t, storedConfig.Status.Nodes)

	// Check status merged back to Redkey
	var updatedCluster redisv1.Redkey
	err = fakeClient.Get(context.TODO(), req.NamespacedName, &updatedCluster)
	require.NoError(t, err)
	assert.Equal(t, redisv1.PhaseConfiguring, updatedCluster.Status.Phase)
	assert.NotNil(t, updatedCluster.Status.Nodes)
	assert.Empty(t, updatedCluster.Status.Nodes)
}

func TestRedkeyReconciler_CreateNewConfig_WithRobinConfig(t *testing.T) {
	s := getScheme()
	reconcileInterval := 15
	reconcileIntervalOnError := 7
	reconcileIntervalOnWait := 10
	connectionMaxRetries := 10
	connectionBackOffSeconds := 4
	collectionIntervalSeconds := 60
	redisInfoKeys := []string{"connected_clients", "total_commands_processed"}
	metricsLabels := map[string]string{"env": "prod", "team": "platform"}

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster-robin-config",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
			Robin: redisv1.RobinSpec{
				Image: "redkey-robin:latest",
				Config: &redisv1.RobinConfig{
					Reconciler: &redisv1.RobinConfigReconciler{
						IntervalSeconds:        &reconcileInterval,
						IntervalOnErrorSeconds: &reconcileIntervalOnError,
						IntervalOnWaitSeconds:  &reconcileIntervalOnWait,
					},
					Cluster: &redisv1.RobinConfigCluster{
						ConnectionMaxRetries:     &connectionMaxRetries,
						ConnectionBackOffSeconds: &connectionBackOffSeconds,
					},
					Metrics: &redisv1.RobinConfigMetrics{
						CollectionIntervalSeconds: &collectionIntervalSeconds,
						RedisInfoKeys:             redisInfoKeys,
						MetricsLabels:             metricsLabels,
					},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	err := r.createNewConfig(context.TODO(), cluster, &redisv1.RedkeyConfig{
		Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
	})
	require.NoError(t, err)

	var stored redisv1.RedkeyConfig
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-robin-config-2", Namespace: "default"}, &stored)
	require.NoError(t, err)
	require.NotNil(t, stored.Spec.RobinConfig)
	require.NotNil(t, stored.Spec.RobinConfig.Reconciler)
	require.NotNil(t, stored.Spec.RobinConfig.Cluster)
	require.NotNil(t, stored.Spec.RobinConfig.Metrics)
	assert.Equal(t, reconcileInterval, *stored.Spec.RobinConfig.Reconciler.IntervalSeconds)
	assert.Equal(t, reconcileIntervalOnError, *stored.Spec.RobinConfig.Reconciler.IntervalOnErrorSeconds)
	assert.Equal(t, reconcileIntervalOnWait, *stored.Spec.RobinConfig.Reconciler.IntervalOnWaitSeconds)
	assert.Equal(t, connectionMaxRetries, *stored.Spec.RobinConfig.Cluster.ConnectionMaxRetries)
	assert.Equal(t, connectionBackOffSeconds, *stored.Spec.RobinConfig.Cluster.ConnectionBackOffSeconds)
	assert.Equal(t, collectionIntervalSeconds, *stored.Spec.RobinConfig.Metrics.CollectionIntervalSeconds)
	assert.Equal(t, redisInfoKeys, stored.Spec.RobinConfig.Metrics.RedisInfoKeys)
	assert.Equal(t, metricsLabels, stored.Spec.RobinConfig.Metrics.MetricsLabels)
}

// The no-progress threshold travels in the RobinConfig of the configuration: omitted it stays out (Robin uses its
// flag) and 0, which turns the report off, is not lost.
func TestRedkeyReconciler_CreateNewConfig_NoProgressThreshold(t *testing.T) {
	zero := 0
	for name, tc := range map[string]struct {
		threshold *int
	}{
		"omitted": {threshold: nil},
		"zero":    {threshold: &zero},
	} {
		t.Run(name, func(t *testing.T) {
			s := getScheme()
			interval := 15
			cluster := &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-threshold", Namespace: "default"},
				Spec: redisv1.RedkeySpec{
					Ephemeral: true,
					Primaries: 3,
					Robin: redisv1.RobinSpec{
						Image: "redkey-robin:latest",
						Config: &redisv1.RobinConfig{
							Reconciler: &redisv1.RobinConfigReconciler{
								IntervalSeconds:            &interval,
								NoProgressThresholdSeconds: tc.threshold,
							},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().WithScheme(s).Build()
			r := &RedkeyReconciler{Client: fakeClient, Scheme: s}
			require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))

			var stored redisv1.RedkeyConfig
			require.NoError(t, fakeClient.Get(context.TODO(),
				types.NamespacedName{Name: "test-cluster-threshold-1", Namespace: "default"}, &stored))
			require.NotNil(t, stored.Spec.RobinConfig)
			require.NotNil(t, stored.Spec.RobinConfig.Reconciler)
			assert.Equal(t, tc.threshold, stored.Spec.RobinConfig.Reconciler.NoProgressThresholdSeconds)
		})
	}
}

func TestRedkeyReconciler_CreateNewConfig_WithLabelsAndAnnotations(t *testing.T) {
	s := getScheme()

	labels := map[string]string{"team": "platform", "env": "prod"}
	annotations := map[string]string{"prometheus.io/scrape": "true", "prometheus.io/port": "9121"}

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-la",
			Namespace: "default",
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral:   true,
			Primaries:   3,
			Labels:      &labels,
			Annotations: &annotations,
			Robin:       redisv1.RobinSpec{Image: "redkey-robin:latest"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	err := r.createNewConfig(context.TODO(), cluster, nil)
	require.NoError(t, err)

	var stored redisv1.RedkeyConfig
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-la-1", Namespace: "default"}, &stored)
	require.NoError(t, err)

	require.NotNil(t, stored.Spec.Labels)
	assert.Equal(t, labels, *stored.Spec.Labels)
	require.NotNil(t, stored.Spec.Annotations)
	assert.Equal(t, annotations, *stored.Spec.Annotations)
}

// TestRedkeyReconciler_CreateNewConfig_MetadataBaseWins verifies that
// spec.labels / spec.annotations are propagated to the RedkeyConfig
// ObjectMeta, but the internal base labels/annotations (cluster identity and
// generation) always win on a key collision.
func TestRedkeyReconciler_CreateNewConfig_MetadataBaseWins(t *testing.T) {
	s := getScheme()

	// User tries to override the internal cluster + generation keys.
	labels := map[string]string{
		"team":       "platform",
		ClusterLabel: "hijacked",
	}
	annotations := map[string]string{
		"prometheus.io/scrape":                  "true",
		"redkey.inditex.dev/cluster-generation": "999",
	}

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster-bw",
			Namespace:  "default",
			Generation: 7,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral:   true,
			Primaries:   3,
			Labels:      &labels,
			Annotations: &annotations,
			Robin:       redisv1.RobinSpec{Image: "redkey-robin:latest"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	err := r.createNewConfig(context.TODO(), cluster, nil)
	require.NoError(t, err)

	var stored redisv1.RedkeyConfig
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-bw-1", Namespace: "default"}, &stored)
	require.NoError(t, err)

	// User label propagated, but base cluster label wins on collision.
	assert.Equal(t, "platform", stored.Labels["team"])
	assert.Equal(t, "test-cluster-bw", stored.Labels[ClusterLabel])
	// User annotation propagated, but base generation annotation wins on collision.
	assert.Equal(t, "true", stored.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "7", stored.Annotations["redkey.inditex.dev/cluster-generation"])
}

func TestRedkeyReconciler_CreateNewConfig_SetControllerReferenceError(t *testing.T) {
	r := &RedkeyReconciler{
		Client: fake.NewClientBuilder().WithScheme(getScheme()).Build(),
		Scheme: runtime.NewScheme(),
	}

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	err := r.createNewConfig(context.TODO(), cluster, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no kind is registered")
}

func forceApplyCluster(name string, annotations map[string]string) *redisv1.Redkey {
	return &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Generation: 2, Annotations: annotations},
		Spec:       redisv1.RedkeySpec{Ephemeral: true, Primaries: 3, Robin: redisv1.RobinSpec{Image: "redkey-robin:latest"}},
	}
}

func getConfig(t *testing.T, c client.Client, name string) redisv1.RedkeyConfig {
	t.Helper()
	var config redisv1.RedkeyConfig
	require.NoError(t, c.Get(context.TODO(), types.NamespacedName{Name: name, Namespace: "default"}, &config))
	return config
}

func getRedkey(t *testing.T, c client.Client, name string) redisv1.Redkey {
	t.Helper()
	var cluster redisv1.Redkey
	require.NoError(t, c.Get(context.TODO(), types.NamespacedName{Name: name, Namespace: "default"}, &cluster))
	return cluster
}

func TestRedkeyReconciler_CreateNewConfig_ForceApplyMarksTheConfigAndIsConsumed(t *testing.T) {
	s := getScheme()
	cluster := forceApplyCluster("force", map[string]string{
		redisv1.ConfigForceApplyAnnotation: "true",
		"example.com/keep":                 "me",
	})
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))

	config := getConfig(t, fakeClient, "force-1")
	assert.Equal(t, "true", config.Annotations[redisv1.ConfigForcedAnnotation])
	assert.Equal(t, "2", config.Annotations["redkey.inditex.dev/cluster-generation"])

	stored := getRedkey(t, fakeClient, "force")
	assert.NotContains(t, stored.Annotations, redisv1.ConfigForceApplyAnnotation)
	assert.Equal(t, "me", stored.Annotations["example.com/keep"], "only the force annotation is removed")
	assert.NotContains(t, cluster.Annotations, redisv1.ConfigForceApplyAnnotation, "the snapshot of the reconcile agrees")
	assert.Equal(t, int64(2), cluster.Generation, "the snapshot keeps its generation")
}

func TestRedkeyReconciler_CreateNewConfig_WithoutForceApplyIsNotForced(t *testing.T) {
	for name, annotations := range map[string]map[string]string{
		"no annotation":         nil,
		"another value":         {redisv1.ConfigForceApplyAnnotation: "yes"},
		"the value is not true": {redisv1.ConfigForceApplyAnnotation: "false"},
	} {
		t.Run(name, func(t *testing.T) {
			s := getScheme()
			cluster := forceApplyCluster("plain", annotations)
			fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).Build()
			r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

			require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))

			assert.NotContains(t, getConfig(t, fakeClient, "plain-1").Annotations, redisv1.ConfigForcedAnnotation)
			assert.Equal(t, annotations, getRedkey(t, fakeClient, "plain").Annotations, "the Redkey is not touched")
		})
	}
}

func TestRedkeyReconciler_CreateNewConfig_ForceApplyForcesOnlyTheFirstOfTwoChanges(t *testing.T) {
	s := getScheme()
	cluster := forceApplyCluster("twice", map[string]string{redisv1.ConfigForceApplyAnnotation: "true"})
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))
	first := getConfig(t, fakeClient, "twice-1")

	cluster.Generation = 3
	require.NoError(t, r.createNewConfig(context.TODO(), cluster, &first))

	assert.Equal(t, "true", getConfig(t, fakeClient, "twice-1").Annotations[redisv1.ConfigForcedAnnotation], "the first keeps the record")
	assert.NotContains(t, getConfig(t, fakeClient, "twice-2").Annotations, redisv1.ConfigForcedAnnotation)
}

func TestRedkeyReconciler_CreateNewConfig_AlreadyExistingConfigDoesNotConsumeTheAnnotation(t *testing.T) {
	s := getScheme()
	cluster := forceApplyCluster("stale", map[string]string{redisv1.ConfigForceApplyAnnotation: "true"})
	existing := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "stale-1", Namespace: "default"},
		Spec:       redisv1.RedkeyConfigSpec{Sequence: 1},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, existing).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	// A stale list that does not show stale-1 makes the reconcile try to create it again.
	require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))

	assert.NotContains(t, getConfig(t, fakeClient, "stale-1").Annotations, redisv1.ConfigForcedAnnotation, "the config that exists is not changed")
	assert.Contains(t, getRedkey(t, fakeClient, "stale").Annotations, redisv1.ConfigForceApplyAnnotation,
		"the config that exists may not have been created for this annotation")
}

func TestRedkeyReconciler_CreateNewConfig_ForceApplyRetriesTheRemovalAndFailsLoudly(t *testing.T) {
	s := getScheme()
	patches := 0
	failures := 1
	newReconciler := func(cluster *redisv1.Redkey) (*RedkeyReconciler, client.Client) {
		patches = 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).
			WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
				patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if patches <= failures {
					return errors.New("the API server is not available")
				}
				return c.Patch(ctx, obj, patch, opts...)
			}}).Build()
		return &RedkeyReconciler{Client: c, Scheme: s}, c
	}

	t.Run("a transient failure is retried", func(t *testing.T) {
		failures = 1
		cluster := forceApplyCluster("retry", map[string]string{redisv1.ConfigForceApplyAnnotation: "true"})
		r, c := newReconciler(cluster)

		require.NoError(t, r.createNewConfig(context.TODO(), cluster, nil))

		assert.Equal(t, 2, patches)
		assert.NotContains(t, getRedkey(t, c, "retry").Annotations, redisv1.ConfigForceApplyAnnotation)
	})

	t.Run("a persistent failure is returned and the config stays forced", func(t *testing.T) {
		failures = 100
		cluster := forceApplyCluster("fails", map[string]string{redisv1.ConfigForceApplyAnnotation: "true"})
		r, c := newReconciler(cluster)

		err := r.createNewConfig(context.TODO(), cluster, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "the API server is not available")
		assert.Contains(t, err.Error(), "fails-1")
		assert.Equal(t, "true", getConfig(t, c, "fails-1").Annotations[redisv1.ConfigForcedAnnotation])
		assert.Contains(t, getRedkey(t, c, "fails").Annotations, redisv1.ConfigForceApplyAnnotation)
	})
}

func TestRedkeyReconciler_UpdateConfigGeneration(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 5, // Updated
		},
	}

	existingConfig := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{
			Sequence: 1,
		},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterStatusReady,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster, existingConfig).
		WithStatusSubresource(cluster, existingConfig).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Empty(t, res)

	// Check that a new RedkeyConfig was created (sequence 2)
	var configList redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configList, client.InNamespace("default"))
	require.NoError(t, err)
	require.Len(t, configList.Items, 2)

	// The newer config should be sequence 2, while the previous Applied config remains
	// as the last stable baseline until the new one reaches Applied.
	var newConfig redisv1.RedkeyConfig
	var existingConfigFound bool
	for _, c := range configList.Items {
		if c.Spec.Sequence == 1 {
			existingConfigFound = true
		}
		if c.Spec.Sequence == 2 {
			newConfig = c
		}
	}
	assert.True(t, existingConfigFound)
	assert.Equal(t, "test-cluster-2", newConfig.Name)
	assert.Equal(t, 2, newConfig.Spec.Sequence)
}

func TestRedkeyReconciler_CleanupSupersededConfigs(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 3,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
		},
	}

	config1 := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
		},
	}

	config2 := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-2",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 2},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhasePending,
		},
	}

	config3 := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-3",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
			Annotations: map[string]string{
				"redkey.inditex.dev/cluster-generation": "3", // matches cluster generation
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 3},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
		},
	}

	config4 := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-4",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
			Annotations: map[string]string{
				"redkey.inditex.dev/cluster-generation": "3",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 4},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhasePending,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster, config1, config2, config3, config4).
		WithStatusSubresource(cluster, config1, config2, config3, config4).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	_, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)

	// Check if the older applied config (config1) was deleted
	var configList redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configList, client.InNamespace("default"))
	require.NoError(t, err)
	// We expect the last Applied config and any later configs to remain.
	require.Len(t, configList.Items, 2)
	assert.ElementsMatch(t, []string{"test-cluster-3", "test-cluster-4"}, []string{configList.Items[0].Name, configList.Items[1].Name})
}

func TestRedkeyReconciler_AggregateStatus(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
		},
	}

	config := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster",
			},
			Annotations: map[string]string{
				"redkey.inditex.dev/cluster-generation": "1", // matches cluster generation
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterPhaseError, // Mock error reported by Robin
			Substatus: redisv1.RedkeySubstatus{
				Status:             "RollingBack",
				UpgradingPartition: 2,
			},
			Nodes: map[string]*redisv1.RedisNode{
				"redis-0": {
					Role:              "master",
					IP:                "10.0.0.10",
					ReplicationStatus: "synced",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster, config).
		WithStatusSubresource(cluster, config).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cluster",
			Namespace: "default",
		},
	}

	_, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)

	// Verify Redkey status updated to Error phase
	var updatedCluster redisv1.Redkey
	err = fakeClient.Get(context.TODO(), req.NamespacedName, &updatedCluster)
	require.NoError(t, err)
	assert.Equal(t, redisv1.PhaseError, updatedCluster.Status.Phase)
	assert.Equal(t, redisv1.ClusterPhaseError, updatedCluster.Status.Status)
	assert.Equal(t, config.Status.Substatus, updatedCluster.Status.Substatus)
	assert.Equal(t, config.Status.Nodes, updatedCluster.Status.Nodes)

	// Has Error condition
	var hasErrorCond bool
	for _, cond := range updatedCluster.Status.Conditions {
		if cond.Type == "Error" && cond.Status == metav1.ConditionTrue {
			hasErrorCond = true
		}
	}
	assert.True(t, hasErrorCond, "Expected Error condition to be true")
}

func TestRedkeyReconciler_AggregateStatus_EmptyStatus(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster-empty-status",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
		},
	}

	config := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-empty-status-1",
			Namespace: "default",
			Labels: map[string]string{
				ClusterLabel: "test-cluster-empty-status",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
		// Deliberately pass NO status (equivalent to empty struct)
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster, config).
		WithStatusSubresource(cluster, config).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cluster-empty-status",
			Namespace: "default",
		},
	}

	_, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err, "Reconciler should handle missing config status gracefully without panics")

	// Verify Redkey aggregated an empty status safely
	var updatedCluster redisv1.Redkey
	err = fakeClient.Get(context.TODO(), req.NamespacedName, &updatedCluster)
	require.NoError(t, err)

	assert.Equal(t, redisv1.PhaseConfiguring, updatedCluster.Status.Phase, "Should default to Pending configuration")
	assert.Equal(t, "", updatedCluster.Status.Status)
	assert.Empty(t, updatedCluster.Status.Nodes, "Nodes map should be safely initialized to an empty map")

	var hasPendingCond bool
	for _, cond := range updatedCluster.Status.Conditions {
		if cond.Type == "ConfigPending" && cond.Status == metav1.ConditionTrue {
			hasPendingCond = true
		}
	}
	assert.True(t, hasPendingCond, "Expected ConfigPending condition to be true because phase is not Applied/Superseded")
}

func TestRedkeyReconciler_AggregateStatus_EmptyConfigs(t *testing.T) {
	s := getScheme()
	r := &RedkeyReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme: s,
	}
	cluster := &redisv1.Redkey{}

	err := r.aggregateStatus(context.TODO(), cluster, nil)
	assert.NoError(t, err)
	assert.Empty(t, cluster.Status.Conditions)
}

func TestRedkeyReconciler_AggregateStatus_PatchErrorIsReturned(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 1,
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()
	r := &RedkeyReconciler{
		Client: &statusUpdateErrClient{
			Client: fakeClient,
			updateErr: k8serrors.NewConflict(
				schema.GroupResource{Group: "redkey.inditex.dev", Resource: "redkeys"},
				"test-cluster",
				errors.New("conflict"),
			),
		},
		Scheme: s,
	}

	configs := []redisv1.RedkeyConfig{{
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhasePending,
		},
	}}

	// A persistent conflict should be retried and ultimately propagated to the caller.
	err := r.aggregateStatus(context.TODO(), cluster, configs)
	assert.Error(t, err)
	assert.True(t, k8serrors.IsConflict(err))
}

// TestRedkeyReconciler_AggregateStatus_ObservedGenerationUsesSnapshot guards against a
// regression where aggregateStatus stamped ObservedGeneration with the live object's generation
// instead of the reconcile-start snapshot generation. During rapid spec changes (e.g. a
// superseding scale-up 3→5→7→9) the live object can be several generations ahead of the config
// we just created; claiming to have observed it would make needsNewConfig skip the intermediate
// configs and stall the cluster at an intermediate topology.
func TestRedkeyReconciler_AggregateStatus_ObservedGenerationUsesSnapshot(t *testing.T) {
	s := getScheme()

	// The live object stored in the API server is already at generation 4 (the final spec),
	// while the reconcile-start snapshot we pass to aggregateStatus is still at generation 2.
	liveCluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 4,
		},
		Spec: redisv1.RedkeySpec{Primaries: 9},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(liveCluster).
		WithStatusSubresource(liveCluster).
		Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	snapshot := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{Primaries: 5},
	}
	configs := []redisv1.RedkeyConfig{{
		Spec:   redisv1.RedkeyConfigSpec{Sequence: 2},
		Status: redisv1.RedkeyConfigStatus{ConfigPhase: redisv1.ConfigPhaseApplied},
	}}

	err := r.aggregateStatus(context.TODO(), snapshot, configs)
	require.NoError(t, err)

	var updated redisv1.Redkey
	require.NoError(t, fakeClient.Get(context.TODO(),
		types.NamespacedName{Name: "test-cluster", Namespace: "default"}, &updated))

	// ObservedGeneration must reflect the snapshot (2), not the live generation (4), so that
	// needsNewConfig still triggers creation of the configs for generations 3 and 4.
	assert.Equal(t, int64(2), updated.Status.ObservedGeneration)
}

func TestAggregateConditions_PreserveUnchangedTransitionTimes(t *testing.T) {
	initialTransitionTime := metav1.NewTime(time.Date(2024, time.January, 1, 10, 0, 0, 0, time.UTC))
	conditions := []metav1.Condition{
		{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			LastTransitionTime: initialTransitionTime,
			Reason:             "StatusAggregated",
		},
		{
			Type:               "ConfigPending",
			Status:             metav1.ConditionTrue,
			LastTransitionTime: initialTransitionTime,
			Reason:             "StatusAggregated",
		},
		{
			Type:               "Error",
			Status:             metav1.ConditionFalse,
			LastTransitionTime: initialTransitionTime,
			Reason:             "StatusAggregated",
		},
	}

	config := &redisv1.RedkeyConfig{
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterStatusReady,
		},
	}

	aggregated := aggregateConditions(conditions, config, config, 1)

	readyCondition := meta.FindStatusCondition(aggregated, "Ready")
	require.NotNil(t, readyCondition)
	assert.Equal(t, metav1.ConditionTrue, readyCondition.Status)
	assert.True(t, readyCondition.LastTransitionTime.After(initialTransitionTime.Time))

	configPendingCondition := meta.FindStatusCondition(aggregated, "ConfigPending")
	require.NotNil(t, configPendingCondition)
	assert.Equal(t, metav1.ConditionFalse, configPendingCondition.Status)
	assert.True(t, configPendingCondition.LastTransitionTime.After(initialTransitionTime.Time))

	errorCondition := meta.FindStatusCondition(aggregated, "Error")
	require.NotNil(t, errorCondition)
	assert.Equal(t, metav1.ConditionFalse, errorCondition.Status)
	assert.True(t, errorCondition.LastTransitionTime.Time.Equal(initialTransitionTime.Time))
}

func TestAggregateConditions_HealthConditions_CopiedWhenSettled(t *testing.T) {
	config := &redisv1.RedkeyConfig{
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterStatusReady,
			Conditions: []metav1.Condition{
				{Type: redisv1.ConditionHealthy, Status: metav1.ConditionFalse, Reason: "SomeChecksFailed"},
				{Type: redisv1.ConditionSlotsBalanced, Status: metav1.ConditionFalse, Reason: "SlotsUnbalanced"},
				{Type: redisv1.ConditionSlotsCovered, Status: metav1.ConditionTrue, Reason: "AllSlotsAssigned"},
			},
		},
	}

	aggregated := aggregateConditions(nil, config, config, 3)

	healthy := meta.FindStatusCondition(aggregated, redisv1.ConditionHealthy)
	require.NotNil(t, healthy)
	assert.Equal(t, metav1.ConditionFalse, healthy.Status)
	assert.Equal(t, "SomeChecksFailed", healthy.Reason)
	assert.Equal(t, int64(3), healthy.ObservedGeneration)

	ready := meta.FindStatusCondition(aggregated, "Ready")
	require.NotNil(t, ready)
	assert.Equal(t, int64(3), ready.ObservedGeneration)

	balanced := meta.FindStatusCondition(aggregated, redisv1.ConditionSlotsBalanced)
	require.NotNil(t, balanced)
	assert.Equal(t, metav1.ConditionFalse, balanced.Status)

	covered := meta.FindStatusCondition(aggregated, redisv1.ConditionSlotsCovered)
	require.NotNil(t, covered)
	assert.Equal(t, metav1.ConditionTrue, covered.Status)

	// A health condition the config did not report is surfaced as Unknown.
	membership := meta.FindStatusCondition(aggregated, redisv1.ConditionMembershipHealthy)
	require.NotNil(t, membership)
	assert.Equal(t, metav1.ConditionUnknown, membership.Status)
	assert.Equal(t, "Reconciling", membership.Reason)
}

func TestAggregateConditions_NodePlacement(t *testing.T) {
	config := func(phase string, conditions ...metav1.Condition) *redisv1.RedkeyConfig {
		status := redisv1.ClusterStatusReady
		if phase == redisv1.ConfigPhaseInProgress {
			status = redisv1.ClusterStatusScalingDown
		}
		return &redisv1.RedkeyConfig{Status: redisv1.RedkeyConfigStatus{ConfigPhase: phase, Status: status, Conditions: conditions}}
	}
	reported := metav1.Condition{
		Type: redisv1.ConditionNodePlacement, Status: metav1.ConditionFalse, Reason: "SharedNodes", Message: "node a",
	}
	placement := func(c []metav1.Condition) *metav1.Condition {
		return meta.FindStatusCondition(c, redisv1.ConditionNodePlacement)
	}

	applied := config(redisv1.ConfigPhaseApplied, reported)
	conditions := aggregateConditions(nil, applied, applied, 1)
	require.NotNil(t, placement(conditions))
	assert.Equal(t, "node a", placement(conditions).Message)

	scaling := config(redisv1.ConfigPhaseInProgress)
	assert.Equal(t, metav1.ConditionUnknown, placement(aggregateConditions(conditions, scaling, scaling, 2)).Status)
	assert.Nil(t, placement(aggregateConditions(nil, scaling, scaling, 2)), "a Redkey that never had it")

	without := config(redisv1.ConfigPhaseApplied)
	assert.Nil(t, placement(aggregateConditions(conditions, without, without, 3)), "no replicas, or an older Robin")

	setHealthConditionsUnknown(&conditions, reasonScaledToZero, "", 4)
	assert.Nil(t, placement(conditions))
}

func TestAggregateConditions_HealthConditions_UnknownWhileReconciling(t *testing.T) {
	config := &redisv1.RedkeyConfig{
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseInProgress,
			Status:      redisv1.ClusterStatusScalingDown,
			Conditions: []metav1.Condition{
				// Stale value from the previous Ready state — must be ignored while reconciling.
				{Type: redisv1.ConditionHealthy, Status: metav1.ConditionTrue, Reason: "AllChecksPassed"},
			},
		},
	}

	aggregated := aggregateConditions(nil, config, config, 1)

	for _, condType := range healthConditionTypes {
		c := meta.FindStatusCondition(aggregated, condType)
		require.NotNil(t, c, condType)
		assert.Equal(t, metav1.ConditionUnknown, c.Status, condType)
		assert.Equal(t, "Reconciling", c.Reason, condType)
	}
}

func TestAggregateConditions_Progressing(t *testing.T) {
	noProgress := metav1.Condition{
		Type:    redisv1.ConditionProgressing,
		Status:  metav1.ConditionFalse,
		Reason:  redisv1.ReasonNoProgress,
		Message: "waiting for pod redis-cluster-3 to be Ready for 10m",
	}
	moving := metav1.Condition{Type: redisv1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: redisv1.ReasonProgressing}

	tests := []struct {
		name      string
		phase     string
		reported  []metav1.Condition
		wantState metav1.ConditionStatus
		want      string
		wantMsg   string
	}{
		{
			name:      "in progress without progress is mirrored with its message",
			phase:     redisv1.ConfigPhaseInProgress,
			reported:  []metav1.Condition{noProgress},
			wantState: metav1.ConditionFalse,
			want:      redisv1.ReasonNoProgress,
			wantMsg:   noProgress.Message,
		},
		{
			name:      "in progress with progress is mirrored",
			phase:     redisv1.ConfigPhaseInProgress,
			reported:  []metav1.Condition{moving},
			wantState: metav1.ConditionTrue,
			want:      redisv1.ReasonProgressing,
		},
		{
			name:      "in progress that Robin has not reported on is Unknown",
			phase:     redisv1.ConfigPhaseInProgress,
			wantState: metav1.ConditionUnknown,
			want:      "Reconciling",
		},
		{
			name:      "applied is Idle even if the last report was NoProgress",
			phase:     redisv1.ConfigPhaseApplied,
			reported:  []metav1.Condition{noProgress},
			wantState: metav1.ConditionTrue,
			want:      "Idle",
			wantMsg:   "No configuration is being applied",
		},
		{
			name:      "pending is Idle",
			phase:     redisv1.ConfigPhasePending,
			reported:  []metav1.Condition{noProgress},
			wantState: metav1.ConditionTrue,
			want:      "Idle",
			wantMsg:   "No configuration is being applied",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := &redisv1.RedkeyConfig{Status: redisv1.RedkeyConfigStatus{ConfigPhase: tc.phase, Conditions: tc.reported}}

			aggregated := aggregateConditions(nil, config, config, 4)

			got := meta.FindStatusCondition(aggregated, redisv1.ConditionProgressing)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantState, got.Status)
			assert.Equal(t, tc.want, got.Reason)
			assert.Equal(t, tc.wantMsg, got.Message)
			assert.Equal(t, int64(4), got.ObservedGeneration)
		})
	}
}

func TestAggregateConditions_Progressing_ClearedWhenTheConfigSettles(t *testing.T) {
	stuck := &redisv1.RedkeyConfig{Status: redisv1.RedkeyConfigStatus{
		ConfigPhase: redisv1.ConfigPhaseInProgress,
		Conditions: []metav1.Condition{
			{Type: redisv1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: redisv1.ReasonNoProgress, Message: "stuck"},
		},
	}}
	conditions := aggregateConditions(nil, stuck, stuck, 1)
	require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(conditions, redisv1.ConditionProgressing).Status)

	stuck.Status.ConfigPhase = redisv1.ConfigPhaseApplied
	conditions = aggregateConditions(conditions, stuck, stuck, 1)

	got := meta.FindStatusCondition(conditions, redisv1.ConditionProgressing)
	assert.Equal(t, metav1.ConditionTrue, got.Status)
	assert.Equal(t, "Idle", got.Reason)
}

func TestComputePhaseFromConditions(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		expected   string
	}{
		{
			name:       "No conditions returns Configuring",
			conditions: nil,
			expected:   redisv1.PhaseConfiguring,
		},
		{
			name: "Error=True returns Error",
			conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionFalse},
				{Type: "Error", Status: metav1.ConditionTrue},
			},
			expected: redisv1.PhaseError,
		},
		{
			name: "Ready=True and Error=False returns Ready",
			conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue},
				{Type: "Error", Status: metav1.ConditionFalse},
			},
			expected: redisv1.PhaseReady,
		},
		{
			name: "Ready=False and Error=False returns Configuring",
			conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionFalse},
				{Type: "Error", Status: metav1.ConditionFalse},
			},
			expected: redisv1.PhaseConfiguring,
		},
		{
			name: "Error=True takes precedence over Ready=True",
			conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue},
				{Type: "Error", Status: metav1.ConditionTrue},
			},
			expected: redisv1.PhaseError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := computePhaseFromConditions(tt.conditions)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestAggregateConditions_SupersededConfigBehavesLikeApplied(t *testing.T) {
	superseded := &redisv1.RedkeyConfig{
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseSuperseded,
			Status:      redisv1.ClusterPhaseError,
		},
	}
	conditions := aggregateConditions(nil, superseded, superseded, 1)

	readyCondition := meta.FindStatusCondition(conditions, "Ready")
	require.NotNil(t, readyCondition)
	assert.Equal(t, metav1.ConditionFalse, readyCondition.Status)

	configPendingCondition := meta.FindStatusCondition(conditions, "ConfigPending")
	require.NotNil(t, configPendingCondition)
	assert.Equal(t, metav1.ConditionFalse, configPendingCondition.Status)

	errorCondition := meta.FindStatusCondition(conditions, "Error")
	require.NotNil(t, errorCondition)
	assert.Equal(t, metav1.ConditionTrue, errorCondition.Status)
}

func TestNeedsNewConfig(t *testing.T) {
	tests := []struct {
		name         string
		cluster      *redisv1.Redkey
		latestConfig *redisv1.RedkeyConfig
		expected     bool
	}{
		{
			name: "No existing config and unobserved generation",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 0},
			},
			latestConfig: nil,
			expected:     true,
		},
		{
			name: "Config exists with matching generation",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 2},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"redkey.inditex.dev/cluster-generation": "2",
					},
				},
			},
			expected: false,
		},
		{
			name: "Config exists with older generation",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 2},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"redkey.inditex.dev/cluster-generation": "2",
					},
				},
			},
			expected: true,
		},
		{
			name: "Config exists with newer generation (edge case)",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 2},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"redkey.inditex.dev/cluster-generation": "3",
					},
				},
			},
			expected: false,
		},
		{
			name: "Config exists with invalid generation annotation",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 1},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"redkey.inditex.dev/cluster-generation": "not-a-number",
					},
				},
			},
			expected: true,
		},
		{
			name: "Config exists with no generation annotation",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 1},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			expected: true,
		},
		{
			name: "ObservedGeneration matches, no new config needed",
			cluster: &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status:     redisv1.RedkeyStatus{ObservedGeneration: 1},
			},
			latestConfig: &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := needsNewConfig(tt.cluster, tt.latestConfig)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConditionStatus(t *testing.T) {
	assert.Equal(t, metav1.ConditionTrue, conditionStatus(true))
	assert.Equal(t, metav1.ConditionFalse, conditionStatus(false))
}

func TestCleanupSupersededConfigs_EmptyConfigs(t *testing.T) {
	s := getScheme()
	fakeClient := fake.NewClientBuilder().WithScheme(s).Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	result, err := r.cleanupSupersededConfigs(context.Background(), nil)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestAggregateStatus_UsesHighestSequenceConfig(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
		},
		Status: redisv1.RedkeyStatus{
			Phase:  redisv1.PhaseReady,
			Status: redisv1.ClusterStatusReady,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	configs := []redisv1.RedkeyConfig{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhaseApplied,
				Status:      redisv1.ClusterStatusReady,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-2",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 2},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhaseInProgress,
				Status:      "Configuring",
			},
		},
	}

	err := r.aggregateStatus(context.TODO(), cluster, configs)
	require.NoError(t, err)

	// Should use InProgress config (the one being applied) → Phase = Configuring
	assert.Equal(t, redisv1.PhaseConfiguring, cluster.Status.Phase)
	assert.Equal(t, "Configuring", cluster.Status.Status)
}

func TestAggregateStatus_PendingConfigYieldsConfiguring(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 3,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	// Single Pending config (initial creation) → should yield Configuring per architecture doc
	configs := []redisv1.RedkeyConfig{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhasePending,
			},
		},
	}

	err := r.aggregateStatus(context.TODO(), cluster, configs)
	require.NoError(t, err)

	// Per architecture doc: single Pending config → Phase = Configuring, ConfigPending = True
	assert.Equal(t, redisv1.PhaseConfiguring, cluster.Status.Phase)

	var hasPendingCond bool
	for _, cond := range cluster.Status.Conditions {
		if cond.Type == "ConfigPending" && cond.Status == metav1.ConditionTrue {
			hasPendingCond = true
		}
	}
	assert.True(t, hasPendingCond, "Expected ConfigPending condition to be true")
}

func TestAggregateStatus_PendingConfigDoesNotInheritReadyFromAppliedBaseline(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 5,
		},
		Status: redisv1.RedkeyStatus{
			Phase:  redisv1.PhaseReady,
			Status: redisv1.ClusterStatusReady,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	// Applied baseline + Pending (Robin hasn't started yet): the status mirrors the baseline that the cluster runs, but
	// the pending config carries the desired generation, so the Redkey is not Ready
	configs := []redisv1.RedkeyConfig{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-cluster-1",
				Namespace:   "default",
				Annotations: map[string]string{clusterGenerationAnnotation: "1"},
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhaseApplied,
				Status:      redisv1.ClusterStatusReady,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-cluster-2",
				Namespace:   "default",
				Annotations: map[string]string{clusterGenerationAnnotation: "2"},
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 2},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhasePending,
			},
		},
	}

	err := r.aggregateStatus(context.TODO(), cluster, configs)
	require.NoError(t, err)

	// No InProgress config → the status is the one of the Applied baseline, and the Redkey is configuring until the
	// pending config is applied (redkey-operator#253)
	assert.Equal(t, redisv1.PhaseConfiguring, cluster.Status.Phase)
	assert.Equal(t, redisv1.ClusterStatusReady, cluster.Status.Status)
	ready := meta.FindStatusCondition(cluster.Status.Conditions, "Ready")
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, reasonConfigNotApplied, ready.Reason)
}

func TestAggregateStatus_InProgressWithQueuedPending(t *testing.T) {
	s := getScheme()

	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			Generation: 3,
		},
		Spec: redisv1.RedkeySpec{
			Ephemeral: true,
			Primaries: 5,
		},
		Status: redisv1.RedkeyStatus{
			Phase:  redisv1.PhaseReady,
			Status: redisv1.ClusterStatusReady,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client: fakeClient,
		Scheme: s,
	}

	// Applied + InProgress + Pending → use InProgress (ignores queued Pending)
	configs := []redisv1.RedkeyConfig{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 1},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhaseApplied,
				Status:      redisv1.ClusterStatusReady,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-2",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 2},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhaseInProgress,
				Status:      "ScalingUp",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-3",
				Namespace: "default",
			},
			Spec: redisv1.RedkeyConfigSpec{Sequence: 3},
			Status: redisv1.RedkeyConfigStatus{
				ConfigPhase: redisv1.ConfigPhasePending,
			},
		},
	}

	err := r.aggregateStatus(context.TODO(), cluster, configs)
	require.NoError(t, err)

	// Uses InProgress config, not the queued Pending one
	assert.Equal(t, redisv1.PhaseConfiguring, cluster.Status.Phase)
	assert.Equal(t, "ScalingUp", cluster.Status.Status)
}

func configForGeneration(seq int, phase, status, generation string) redisv1.RedkeyConfig {
	cfg := redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("test-cluster-%d", seq), Namespace: "default"},
		Spec:       redisv1.RedkeyConfigSpec{Sequence: seq},
		Status:     redisv1.RedkeyConfigStatus{ConfigPhase: phase, Status: status},
	}
	if generation != "" {
		cfg.Annotations = map[string]string{clusterGenerationAnnotation: generation}
	}
	return cfg
}

// redkey-operator#253: the config of the desired generation is the one with the highest sequence, provided that it
// carries the generation.
func TestDesiredConfig(t *testing.T) {
	applied1 := configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "1")
	pending2 := configForGeneration(2, redisv1.ConfigPhasePending, "", "2")
	legacy := configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "")
	invalid := configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "not-a-number")

	tests := []struct {
		name     string
		cluster  *redisv1.Redkey
		configs  []redisv1.RedkeyConfig
		wantName string // empty: none
	}{
		{"no configs", &redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 1}}, nil, ""},
		{
			"the highest config carries the generation",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 2}},
			[]redisv1.RedkeyConfig{applied1, pending2}, "test-cluster-2",
		},
		{
			"the config of the generation has not been created yet",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Status: redisv1.RedkeyStatus{ObservedGeneration: 2}},
			[]redisv1.RedkeyConfig{applied1}, "",
		},
		{
			"a config of a later generation carries it too",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 1}},
			[]redisv1.RedkeyConfig{applied1, pending2}, "test-cluster-2",
		},
		{
			"a config without annotation carries the generation that the operator had observed",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Status: redisv1.RedkeyStatus{ObservedGeneration: 3}},
			[]redisv1.RedkeyConfig{legacy}, "test-cluster-1",
		},
		{
			"a config without annotation does not carry a generation that the operator had not observed",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Status: redisv1.RedkeyStatus{ObservedGeneration: 2}},
			[]redisv1.RedkeyConfig{legacy}, "",
		},
		{
			"an invalid annotation is treated as none",
			&redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Status: redisv1.RedkeyStatus{ObservedGeneration: 3}},
			[]redisv1.RedkeyConfig{invalid}, "test-cluster-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := desiredConfig(tt.cluster, tt.configs)
			if tt.wantName == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.wantName, got.Name)
		})
	}
}

// redkey-operator#253: a config that has not been started does not inherit the Ready of the one applied before it, and
// no config at all for the generation is not Ready either. The Error condition keeps following the config that runs.
func TestAggregateConditions_ReadyFollowsTheConfigOfTheDesiredGeneration(t *testing.T) {
	applied := configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "1")
	failed := configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterPhaseError, "1")
	pending := configForGeneration(2, redisv1.ConfigPhasePending, "", "2")
	inProgress := configForGeneration(2, redisv1.ConfigPhaseInProgress, redisv1.ClusterStatusUpgrading, "2")
	applied2 := configForGeneration(2, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "2")

	tests := []struct {
		name            string
		active, desired *redisv1.RedkeyConfig
		ready, pending  metav1.ConditionStatus
		errored         metav1.ConditionStatus
		reason          string
	}{
		{"the config of the generation is applied", &applied2, &applied2,
			metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse, reasonStatusAggregated},
		{"the config of the generation is pending behind the applied one", &applied, &pending,
			metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionFalse, reasonConfigNotApplied},
		{"the config of the generation is in progress", &inProgress, &inProgress,
			metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionFalse, reasonStatusAggregated},
		{"no config carries the generation", &applied, nil,
			metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionFalse, reasonConfigNotCreated},
		{"a failed config that runs is still an error while the next one is pending", &failed, &pending,
			metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionTrue, reasonConfigNotApplied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conditions := aggregateConditions(nil, tt.active, tt.desired, 2)

			ready := meta.FindStatusCondition(conditions, "Ready")
			require.NotNil(t, ready)
			assert.Equal(t, tt.ready, ready.Status)
			assert.Equal(t, tt.reason, ready.Reason)
			assert.Equal(t, int64(2), ready.ObservedGeneration)
			configPending := meta.FindStatusCondition(conditions, "ConfigPending")
			require.NotNil(t, configPending)
			assert.Equal(t, tt.pending, configPending.Status)
			errored := meta.FindStatusCondition(conditions, "Error")
			require.NotNil(t, errored)
			assert.Equal(t, tt.errored, errored.Status)
		})
	}
}

// redkey-operator#253: the Redkey of a spec change is Configuring from the moment its config exists, and the status that
// the cluster is running is still the one of the config that runs.
func TestAggregateStatus_SpecChangeIsNotReadyBeforeRobinStartsItsConfig(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", Generation: 2},
		Spec:       redisv1.RedkeySpec{Primaries: 3},
		Status:     redisv1.RedkeyStatus{ObservedGeneration: 1, Phase: redisv1.PhaseReady},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	t.Run("the config exists and is pending", func(t *testing.T) {
		configs := []redisv1.RedkeyConfig{
			configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "1"),
			configForGeneration(2, redisv1.ConfigPhasePending, "", "2"),
		}
		require.NoError(t, r.aggregateStatus(context.TODO(), cluster.DeepCopy(), configs))

		var got redisv1.Redkey
		require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster", Namespace: "default"}, &got))
		assert.Equal(t, redisv1.PhaseConfiguring, got.Status.Phase)
		assert.Equal(t, redisv1.ClusterStatusReady, got.Status.Status, "the cluster still runs the applied config")
		assert.Equal(t, int64(2), got.Status.ObservedGeneration)
		ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, reasonConfigNotApplied, ready.Reason)
	})

	t.Run("no config carries the generation", func(t *testing.T) {
		configs := []redisv1.RedkeyConfig{configForGeneration(1, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "1")}
		require.NoError(t, r.aggregateStatus(context.TODO(), cluster.DeepCopy(), configs))

		var got redisv1.Redkey
		require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster", Namespace: "default"}, &got))
		assert.Equal(t, redisv1.PhaseConfiguring, got.Status.Phase)
		ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, reasonConfigNotCreated, ready.Reason)
	})

	t.Run("the config is applied", func(t *testing.T) {
		configs := []redisv1.RedkeyConfig{configForGeneration(2, redisv1.ConfigPhaseApplied, redisv1.ClusterStatusReady, "2")}
		require.NoError(t, r.aggregateStatus(context.TODO(), cluster.DeepCopy(), configs))

		var got redisv1.Redkey
		require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: "test-cluster", Namespace: "default"}, &got))
		assert.Equal(t, redisv1.PhaseReady, got.Status.Phase)
		ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
		require.NotNil(t, ready)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)
	})
}

// historyConfigs builds configs 1..len(phases) with the given phases.
func historyConfigs(phases ...string) []redisv1.RedkeyConfig {
	configs := make([]redisv1.RedkeyConfig, len(phases))
	for i, phase := range phases {
		configs[i] = redisv1.RedkeyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("hist-%d", i+1), Namespace: "default"},
			Spec:       redisv1.RedkeyConfigSpec{Sequence: i + 1},
			Status:     redisv1.RedkeyConfigStatus{ConfigPhase: phase},
		}
	}
	return configs
}

func repeatPhase(phase string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = phase
	}
	return out
}

func sequences(configs []redisv1.RedkeyConfig) []int {
	out := make([]int, len(configs))
	for i := range configs {
		out[i] = configs[i].Spec.Sequence
	}
	return out
}

// redkey-operator#86: the cleanup is anchored at the last Applied config, so a cluster that never reaches one, or that
// supersedes configs after it, kept every config. The cap bounds the history, and only with what is terminal.
func TestConfigsOverHistoryCap(t *testing.T) {
	const (
		applied    = redisv1.ConfigPhaseApplied
		superseded = redisv1.ConfigPhaseSuperseded
		inProgress = redisv1.ConfigPhaseInProgress
		pending    = redisv1.ConfigPhasePending
	)
	cases := []struct {
		name   string
		phases []string
		limit  int
		want   []int // indexes, as sequence-1
	}{
		{"under the cap", []string{applied, superseded, inProgress}, 10, nil},
		{"at the cap", append(repeatPhase(superseded, 9), inProgress), 10, nil},
		{
			"no Applied config ever: the oldest go first",
			append(repeatPhase(superseded, 12), inProgress), 10, []int{0, 1, 2},
		},
		{
			"a tail of superseded configs after the last Applied: the Applied one stays",
			append(append([]string{applied}, repeatPhase(superseded, 11)...), inProgress), 10, []int{1, 2, 3},
		},
		{
			"the last config is never deleted, whatever its phase",
			repeatPhase(superseded, 12), 10, []int{0, 1},
		},
		{
			"a config that Robin has not finished is never deleted, nor is the one in progress that is not the last",
			append([]string{applied, inProgress}, repeatPhase(pending, 11)...), 10, nil,
		},
		{
			"only the terminal ones are history when there are queued configs",
			append([]string{superseded, superseded, inProgress}, repeatPhase(pending, 10)...), 10, []int{0, 1},
		},
		{
			"an older Applied one that another Applied one followed is history",
			append([]string{applied, applied, applied}, repeatPhase(superseded, 9)...), 10, []int{0, 1},
		},
		{"a config that was never initialised is not history", append(repeatPhase("", 11), superseded), 10, nil},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := configsOverHistoryCap(historyConfigs(tt.phases...), tt.limit)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMaxConfigHistoryIsTen(t *testing.T) {
	assert.Equal(t, 10, maxConfigHistory)
}

func TestCapConfigHistory_DeletesTheOldestHistoryAndKeepsTheRest(t *testing.T) {
	s := getScheme()
	configs := historyConfigs(append(append([]string{redisv1.ConfigPhaseApplied},
		repeatPhase(redisv1.ConfigPhaseSuperseded, 11)...), redisv1.ConfigPhaseInProgress)...)
	objs := make([]client.Object, 0, len(configs))
	for i := range configs {
		objs = append(objs, configs[i].DeepCopy())
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}
	before := cleanupDeletedConfigs(t)

	kept, err := r.capConfigHistory(context.TODO(), configs)
	require.NoError(t, err)

	// 13 configs, cap 10: the 3 oldest superseded ones (2, 3 and 4) go; the Applied baseline (1) and the last (13) stay.
	assert.Equal(t, []int{1, 5, 6, 7, 8, 9, 10, 11, 12, 13}, sequences(kept))
	var left redisv1.RedkeyConfigList
	require.NoError(t, fakeClient.List(context.TODO(), &left))
	assert.Len(t, left.Items, 10)
	assert.InDelta(t, 3.0, cleanupDeletedConfigs(t)-before, 0.001,
		"the cap deletions are counted by the cleanup metric")
}

func TestCapConfigHistory_NeverDeletesAConfigThatIsNotFinished(t *testing.T) {
	s := getScheme()
	configs := historyConfigs(append([]string{redisv1.ConfigPhaseApplied, redisv1.ConfigPhaseInProgress},
		repeatPhase(redisv1.ConfigPhasePending, 12)...)...)
	objs := make([]client.Object, 0, len(configs))
	for i := range configs {
		objs = append(objs, configs[i].DeepCopy())
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}
	before := cleanupDeletedConfigs(t)

	kept, err := r.capConfigHistory(context.TODO(), configs)
	require.NoError(t, err)

	assert.Len(t, kept, 14, "the 12 queued configs and the one in progress are the work that Robin has left")
	assert.InDelta(t, 0.0, cleanupDeletedConfigs(t)-before, 0.001)
}

// notFoundOnDeleteClient answers a delete as a concurrent reconcile that had already done it.
type notFoundOnDeleteClient struct {
	client.Client
}

func (c *notFoundOnDeleteClient) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	return k8serrors.NewNotFound(schema.GroupResource{Group: "redkey.inditex.dev", Resource: "redkeyconfigs"}, obj.GetName())
}

func TestCapConfigHistory_ADeleteThatFindsNothingIsNotAnErrorNorCounted(t *testing.T) {
	s := getScheme()
	configs := historyConfigs(append(repeatPhase(redisv1.ConfigPhaseSuperseded, 11), redisv1.ConfigPhaseInProgress)...)
	r := &RedkeyReconciler{Client: &notFoundOnDeleteClient{Client: fake.NewClientBuilder().WithScheme(s).Build()}, Scheme: s}
	before := cleanupDeletedConfigs(t)

	kept, err := r.capConfigHistory(context.TODO(), configs)
	require.NoError(t, err)

	assert.Len(t, kept, 10, "what a concurrent reconcile deleted is not in the history any more")
	assert.InDelta(t, 0.0, cleanupDeletedConfigs(t)-before, 0.001, "and is not counted twice")
}

func TestCapConfigHistory_ADeleteErrorIsReturned(t *testing.T) {
	s := getScheme()
	configs := historyConfigs(append(repeatPhase(redisv1.ConfigPhaseSuperseded, 11), redisv1.ConfigPhaseInProgress)...)
	r := &RedkeyReconciler{Client: &deleteErrClient{Client: fake.NewClientBuilder().WithScheme(s).Build()}, Scheme: s}

	_, err := r.capConfigHistory(context.TODO(), configs)
	assert.Error(t, err)
}

// cleanupDeletedConfigs returns the value of the redkey_cleanup_deleted_configs_total counter.
func cleanupDeletedConfigs(t *testing.T) float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(redkeyCleanupDeletedConfigs))
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "redkey_cleanup_deleted_configs_total" {
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return 0
}
