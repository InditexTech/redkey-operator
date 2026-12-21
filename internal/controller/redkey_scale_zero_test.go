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
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// staleConfigListClient simulates an informer cache that has not yet observed any RedkeyConfig.
type staleConfigListClient struct {
	client.Client
}

func (c *staleConfigListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*redisv1.RedkeyConfigList); ok {
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

// redkeyStatusScaledToZero returns the status of a Redkey that completed a scale to zero at generation.
func redkeyStatusScaledToZero(generation int64) redisv1.RedkeyStatus {
	var conditions []metav1.Condition
	setCondition(&conditions, conditionReady, metav1.ConditionTrue, reasonScaledToZero, generation)
	setCondition(&conditions, conditionConfigPending, metav1.ConditionFalse, reasonScaledToZero, generation)
	setCondition(&conditions, conditionError, metav1.ConditionFalse, reasonScaledToZero, generation)
	setHealthConditionsUnknown(&conditions, reasonScaledToZero, scaledToZeroHealthMessage, generation)
	return redisv1.RedkeyStatus{Phase: redisv1.PhaseReady, ObservedGeneration: generation, Conditions: conditions}
}

// assertScaledToZeroConditions checks the lifecycle and health conditions of a completed scale to zero.
func assertScaledToZeroConditions(t *testing.T, cluster *redisv1.Redkey) {
	t.Helper()
	expected := map[string]metav1.ConditionStatus{
		"Ready":         metav1.ConditionTrue,
		"ConfigPending": metav1.ConditionFalse,
		"Error":         metav1.ConditionFalse,
		"Progressing":   metav1.ConditionTrue,
	}
	for _, condType := range healthConditionTypes {
		expected[condType] = metav1.ConditionUnknown
	}
	require.Len(t, cluster.Status.Conditions, len(expected))
	for condType, status := range expected {
		cond := meta.FindStatusCondition(cluster.Status.Conditions, condType)
		require.NotNil(t, cond, condType)
		assert.Equal(t, status, cond.Status, condType)
		assert.Equal(t, "ScaledToZero", cond.Reason, condType)
		assert.Equal(t, cluster.Generation, cond.ObservedGeneration, condType)
	}
	healthy := meta.FindStatusCondition(cluster.Status.Conditions, redisv1.ConditionHealthy)
	assert.Contains(t, healthy.Message, "not applicable")
}

// TestReconcileScaleToZero_NewClusterZeroPrimaries verifies that creating a Redkey with
// primaries=0 does NOT create any RedkeyConfig, Robin Deployment, or RBAC resources.
func TestReconcileScaleToZero_NewClusterZeroPrimaries(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "zero-new",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: redisv1.RedkeySpec{
			Primaries: 0,
			Ephemeral: true,
			Robin:     redisv1.RobinSpec{Image: "robin:latest"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client:         fakeClient,
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "zero-new", Namespace: "default"}}
	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, res.RequeueAfter)

	// Verify no configs were created
	var configs redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configs, client.InNamespace("default"))
	require.NoError(t, err)
	assert.Empty(t, configs.Items)

	// Verify no deployment was created
	var deploy appsv1.Deployment
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "zero-new-robin", Namespace: "default"}, &deploy)
	assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "Robin deployment should not exist")

	// Verify no ServiceAccount was created
	var sa corev1.ServiceAccount
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "zero-new-robin", Namespace: "default"}, &sa)
	assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "ServiceAccount should not exist")

	// Verify status is updated
	var updated redisv1.Redkey
	err = fakeClient.Get(context.TODO(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, redisv1.PhaseReady, updated.Status.Phase)
	assert.Equal(t, int32(0), updated.Status.Replicas)
	assert.Empty(t, updated.Status.Nodes)
	assertScaledToZeroConditions(t, &updated)
}

// TestReconcileScaleToZero_CreatesConfig verifies that when an existing cluster (with configs)
// is scaled to 0, the operator creates a new RedkeyConfig with primaries=0 while keeping Robin alive.
func TestReconcileScaleToZero_CreatesConfig(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "scale-down",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Primaries: 0,
			Ephemeral: true,
			Robin:     redisv1.RobinSpec{Image: "robin:latest"},
		},
	}
	// Existing config with primaries=3
	existingConfig := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scale-down-1",
			Namespace: "default",
			Labels:    map[string]string{ClusterLabel: "scale-down"},
			Annotations: map[string]string{
				"redkey.inditex.dev/cluster-generation": "1",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{
			Sequence:  1,
			Primaries: 3,
			Ephemeral: true,
		},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterStatusReady,
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cluster, existingConfig).
		WithStatusSubresource(cluster, existingConfig).
		Build()

	r := &RedkeyReconciler{
		Client:         fakeClient,
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "scale-down", Namespace: "default"}}
	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, res.RequeueAfter)

	// Verify a new config with primaries=0 was created
	var configs redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configs, client.InNamespace("default"), client.MatchingLabels{ClusterLabel: "scale-down"})
	require.NoError(t, err)
	assert.Len(t, configs.Items, 2)

	// Find the new config (sequence 2)
	var newConfig *redisv1.RedkeyConfig
	for i := range configs.Items {
		if configs.Items[i].Spec.Sequence == 2 {
			newConfig = &configs.Items[i]
			break
		}
	}
	require.NotNil(t, newConfig, "Should have created a config with sequence 2")
	assert.Equal(t, int32(0), newConfig.Spec.Primaries)

	// Verify Robin deployment exists (needed to process the config)
	var deploy appsv1.Deployment
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "scale-down-robin", Namespace: "default"}, &deploy)
	require.NoError(t, err)

	// Verify RBAC exists
	var role rbacv1.Role
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "scale-down-robin", Namespace: "default"}, &role)
	require.NoError(t, err)
}

// TestReconcileScaleToZero_IncompleteShutdownIsNotReportedAsCompleted verifies that while the
// primaries=0 config is pending, in progress (also how a failing shutdown looks: Robin keeps
// retrying) or failed, the operator keeps Robin and the configs and never reports ScaledToZero.
func TestReconcileScaleToZero_IncompleteShutdownIsNotReportedAsCompleted(t *testing.T) {
	tests := []struct {
		name        string
		configPhase string
		status      string
		wantPhase   string
	}{
		// The previous Applied config is what the cluster runs until Robin picks up the new one, but it does not make
		// the Redkey Ready: the scale to zero has not been applied (redkey-operator#253).
		{name: "pending", configPhase: redisv1.ConfigPhasePending, wantPhase: redisv1.PhaseConfiguring},
		{name: "in progress", configPhase: redisv1.ConfigPhaseInProgress, status: redisv1.ClusterStatusScalingToZero, wantPhase: redisv1.PhaseConfiguring},
		{name: "applied with error", configPhase: redisv1.ConfigPhaseApplied, status: redisv1.ClusterPhaseError, wantPhase: redisv1.PhaseError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := getScheme()
			cluster := &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Name: "waiting", Namespace: "default", Generation: 2},
				Spec:       redisv1.RedkeySpec{Primaries: 0, Ephemeral: true, Robin: redisv1.RobinSpec{Image: "robin:latest"}},
			}
			baseline := &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "waiting-1", Namespace: "default", Labels: map[string]string{ClusterLabel: "waiting"}},
				Spec:       redisv1.RedkeyConfigSpec{Sequence: 1, Primaries: 3, Ephemeral: true},
				Status: redisv1.RedkeyConfigStatus{
					ConfigPhase: redisv1.ConfigPhaseApplied,
					Status:      redisv1.ClusterStatusReady,
					Conditions:  []metav1.Condition{{Type: redisv1.ConditionHealthy, Status: metav1.ConditionTrue, Reason: "AllChecksPassed"}},
				},
			}
			zeroConfig := &redisv1.RedkeyConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: "waiting-2", Namespace: "default", Labels: map[string]string{ClusterLabel: "waiting"},
					Annotations: map[string]string{clusterGenerationAnnotation: "2"},
				},
				Spec:   redisv1.RedkeyConfigSpec{Sequence: 2, Primaries: 0, Ephemeral: true},
				Status: redisv1.RedkeyConfigStatus{ConfigPhase: tt.configPhase, Status: tt.status},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(s).
				WithObjects(cluster, baseline, zeroConfig).
				WithStatusSubresource(cluster, baseline, zeroConfig).
				Build()
			r := &RedkeyReconciler{Client: fakeClient, Scheme: s, ResyncInterval: 30 * time.Second}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "waiting", Namespace: "default"}}
			_, err := r.Reconcile(context.TODO(), req)
			require.NoError(t, err)

			var deploy appsv1.Deployment
			require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: "waiting-robin", Namespace: "default"}, &deploy))
			var configs redisv1.RedkeyConfigList
			require.NoError(t, fakeClient.List(context.TODO(), &configs, client.InNamespace("default")))
			assert.Len(t, configs.Items, 2)

			var updated redisv1.Redkey
			require.NoError(t, fakeClient.Get(context.TODO(), req.NamespacedName, &updated))
			assert.False(t, hasScaledToZeroCondition(&updated))
			assert.Equal(t, tt.wantPhase, updated.Status.Phase)
			ready := meta.FindStatusCondition(updated.Status.Conditions, "Ready")
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status, "a scale to zero that is not applied is not Ready")
		})
	}
}

// TestReconcileScaleToZero_ConfirmsWithAPIServerBeforeCompleting verifies that an empty cache is
// not taken as a completed scale to zero while the API server still has a scale-to-zero config.
func TestReconcileScaleToZero_ConfirmsWithAPIServerBeforeCompleting(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: "uncached", Namespace: "default", Generation: 2},
		Spec:       redisv1.RedkeySpec{Primaries: 0, Ephemeral: true, Robin: redisv1.RobinSpec{Image: "robin:latest"}},
	}
	zeroConfig := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "uncached-2", Namespace: "default", Labels: map[string]string{ClusterLabel: "uncached"}},
		Spec:       redisv1.RedkeyConfigSpec{Sequence: 2, Primaries: 0, Ephemeral: true},
		Status:     redisv1.RedkeyConfigStatus{ConfigPhase: redisv1.ConfigPhaseInProgress, Status: redisv1.ClusterStatusScalingToZero},
	}
	cachedClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	apiServer := fake.NewClientBuilder().WithScheme(s).WithObjects(zeroConfig).Build()
	r := &RedkeyReconciler{Client: cachedClient, APIReader: apiServer, Scheme: s, ResyncInterval: 30 * time.Second}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "uncached", Namespace: "default"}}
	_, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)

	var updated redisv1.Redkey
	require.NoError(t, cachedClient.Get(context.TODO(), req.NamespacedName, &updated))
	assert.False(t, hasScaledToZeroCondition(&updated))
	assert.Equal(t, redisv1.PhaseConfiguring, updated.Status.Phase)
	var deploy appsv1.Deployment
	require.NoError(t, cachedClient.Get(context.TODO(), types.NamespacedName{Name: "uncached-robin", Namespace: "default"}, &deploy))
}

// TestUpdateStatusScaledToZero_ConflictKeepsNewerSpec verifies that a status computed for
// primaries=0 is rejected once the spec has changed, instead of overwriting it as scaled to zero.
func TestUpdateStatusScaledToZero_ConflictKeepsNewerSpec(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: "racing", Namespace: "default", Generation: 2},
		Spec:       redisv1.RedkeySpec{Primaries: 0, Ephemeral: true, Robin: redisv1.RobinSpec{Image: "robin:latest"}},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	r := &RedkeyReconciler{Client: fakeClient, Scheme: s}

	var snapshot redisv1.Redkey
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(cluster), &snapshot))
	scaledUp := snapshot.DeepCopy()
	scaledUp.Spec.Primaries = 3
	require.NoError(t, fakeClient.Update(context.TODO(), scaledUp))

	err := r.updateStatusScaledToZero(context.TODO(), &snapshot)
	require.True(t, k8serrors.IsConflict(err), "expected conflict, got %v", err)

	var stored redisv1.Redkey
	require.NoError(t, fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(cluster), &stored))
	assert.False(t, hasScaledToZeroCondition(&stored))
}

// TestReconcile_ScaleUpFromZeroReplacesScaledToZeroConditions verifies that, once a scale-up from
// zero is observed, the completed-shutdown conditions are replaced even if no config can be
// aggregated yet, so they are never presented as confirmation of the new desired state.
func TestReconcile_ScaleUpFromZeroReplacesScaledToZeroConditions(t *testing.T) {
	tests := []struct {
		name    string
		wrap    func(client.Client) client.Client
		wantErr bool
	}{
		{
			name:    "config creation fails",
			wrap:    func(c client.Client) client.Client { return &configCreateErrClient{Client: c} },
			wantErr: true,
		},
		{
			name: "cache does not show the new config yet",
			wrap: func(c client.Client) client.Client { return &staleConfigListClient{Client: c} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := getScheme()
			key := types.NamespacedName{Name: "wake-up", Namespace: "default"}
			cluster := &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Generation: 3},
				Spec:       redisv1.RedkeySpec{Primaries: 3, Ephemeral: true, Robin: redisv1.RobinSpec{Image: "robin:latest"}},
				Status:     redkeyStatusScaledToZero(2),
			}
			fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).WithStatusSubresource(cluster).Build()
			r := &RedkeyReconciler{Client: tt.wrap(fakeClient), Scheme: s, ResyncInterval: 30 * time.Second}

			_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			var updated redisv1.Redkey
			require.NoError(t, fakeClient.Get(context.TODO(), key, &updated))
			assert.Equal(t, redisv1.PhaseConfiguring, updated.Status.Phase)
			assert.Equal(t, int64(2), updated.Status.ObservedGeneration, "no config has been aggregated for generation 3")
			for condType, status := range map[string]metav1.ConditionStatus{
				"Ready":         metav1.ConditionFalse,
				"ConfigPending": metav1.ConditionTrue,
				"Error":         metav1.ConditionFalse,
				"Progressing":   metav1.ConditionTrue,
			} {
				cond := meta.FindStatusCondition(updated.Status.Conditions, condType)
				require.NotNil(t, cond, condType)
				assert.Equal(t, status, cond.Status, condType)
				assert.Equal(t, "ScalingFromZero", cond.Reason, condType)
				assert.Equal(t, int64(3), cond.ObservedGeneration, condType)
			}
			for _, condType := range healthConditionTypes {
				cond := meta.FindStatusCondition(updated.Status.Conditions, condType)
				require.NotNil(t, cond, condType)
				assert.Equal(t, metav1.ConditionUnknown, cond.Status, condType)
				assert.Equal(t, "Reconciling", cond.Reason, condType)
			}

			series := gatherConditions(t, redkeyStatusConditions, key)
			assert.Equal(t, 1.0, series["Ready/false/ScalingFromZero"])
			for s := range series {
				assert.NotContains(t, s, "ScaledToZero")
			}
		})
	}
}

// TestReconcileScaleToZero_CleansUpAfterApplied verifies that once Robin marks the
// primaries=0 config as Applied, the operator deletes Deployment, RBAC, and all configs, and
// replaces the previous health observations (positive and negative) with Unknown/ScaledToZero.
func TestReconcileScaleToZero_CleansUpAfterApplied(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cleanup",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Primaries: 0,
			Ephemeral: true,
			Robin:     redisv1.RobinSpec{Image: "robin:latest"},
		},
		Status: redisv1.RedkeyStatus{
			Phase: redisv1.PhaseConfiguring,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionFalse, Reason: "StatusAggregated"},
				{Type: redisv1.ConditionHealthy, Status: metav1.ConditionTrue, Reason: "AllChecksPassed"},
				{Type: redisv1.ConditionSlotsCovered, Status: metav1.ConditionFalse, Reason: "SlotsUncovered", Message: "stale"},
			},
		},
	}
	// Config with primaries=0, Applied by Robin
	config := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-2",
			Namespace: "default",
			Labels:    map[string]string{ClusterLabel: "cleanup"},
			Annotations: map[string]string{
				"redkey.inditex.dev/cluster-generation": "2",
			},
		},
		Spec: redisv1.RedkeyConfigSpec{
			Sequence:  2,
			Primaries: 0,
			Ephemeral: true,
		},
		Status: redisv1.RedkeyConfigStatus{
			ConfigPhase: redisv1.ConfigPhaseApplied,
			Status:      redisv1.ClusterStatusReady,
		},
	}
	// Robin Deployment
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-robin",
			Namespace: "default",
		},
	}
	// RBAC resources
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-robin",
			Namespace: "default",
		},
	}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-robin",
			Namespace: "default",
		},
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-robin",
			Namespace: "default",
		},
		RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "cleanup-robin"},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cluster, config, deploy, sa, role, rb).
		WithStatusSubresource(cluster, config).
		Build()

	r := &RedkeyReconciler{
		Client:         fakeClient,
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "cleanup", Namespace: "default"}}
	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, res.RequeueAfter)

	// Verify deployment was deleted
	var d appsv1.Deployment
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "cleanup-robin", Namespace: "default"}, &d)
	assert.Error(t, err, "Deployment should be deleted")

	// Verify RBAC deleted
	var s2 corev1.ServiceAccount
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "cleanup-robin", Namespace: "default"}, &s2)
	assert.Error(t, err, "ServiceAccount should be deleted")

	var r2 rbacv1.Role
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "cleanup-robin", Namespace: "default"}, &r2)
	assert.Error(t, err, "Role should be deleted")

	var rb2 rbacv1.RoleBinding
	err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: "cleanup-robin", Namespace: "default"}, &rb2)
	assert.Error(t, err, "RoleBinding should be deleted")

	// Verify configs deleted
	var configs redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configs, client.InNamespace("default"), client.MatchingLabels{ClusterLabel: "cleanup"})
	require.NoError(t, err)
	assert.Empty(t, configs.Items)

	// Verify status updated
	var updated redisv1.Redkey
	err = fakeClient.Get(context.TODO(), req.NamespacedName, &updated)
	require.NoError(t, err)
	assert.Equal(t, redisv1.PhaseReady, updated.Status.Phase)
	assert.Equal(t, int32(0), updated.Status.Replicas)
	assertScaledToZeroConditions(t, &updated)
}

// TestReconcileScaleToZero_SteadyState verifies that once cleanup is done, subsequent
// reconciliations are no-ops that just ensure status stays correct.
func TestReconcileScaleToZero_SteadyState(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "steady",
			Namespace:  "default",
			Generation: 2,
		},
		Spec: redisv1.RedkeySpec{
			Primaries: 0,
			Ephemeral: true,
			Robin:     redisv1.RobinSpec{Image: "robin:latest"},
		},
		Status: redisv1.RedkeyStatus{
			Phase:    redisv1.PhaseReady,
			Replicas: 0,
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	r := &RedkeyReconciler{
		Client:         fakeClient,
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}

	// Run reconcile twice — should be idempotent
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "steady", Namespace: "default"}}
	res, err := r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, res.RequeueAfter)

	res, err = r.Reconcile(context.TODO(), req)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, res.RequeueAfter)

	// Verify no configs were created
	var configs redisv1.RedkeyConfigList
	err = fakeClient.List(context.TODO(), &configs, client.InNamespace("default"))
	require.NoError(t, err)
	assert.Empty(t, configs.Items)
}

// TestReconcileScaleToZero_ListConfigsError verifies error propagation when listing configs fails.
func TestReconcileScaleToZero_ListConfigsError(t *testing.T) {
	s := getScheme()
	cluster := &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "list-err",
			Namespace: "default",
		},
		Spec: redisv1.RedkeySpec{
			Primaries: 0,
			Ephemeral: true,
			Robin:     redisv1.RobinSpec{Image: "robin:latest"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster).Build()

	r := &RedkeyReconciler{
		Client:         &listErrClient{Client: fakeClient},
		Scheme:         s,
		ResyncInterval: 30 * time.Second,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "list-err", Namespace: "default"}}
	_, err := r.Reconcile(context.TODO(), req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "list error")
}
