// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

func deletionCluster() *redisv1.Redkey {
	return &redisv1.Redkey{
		ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "default", UID: "storage-uid", Finalizers: []string{PVCFinalizer}},
		Spec:       redisv1.RedkeySpec{Primaries: 0, DeletePVC: new(false)},
	}
}

func deletionPVC(cluster *redisv1.Redkey, name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: cluster.Namespace, UID: "pvc-" + cluster.UID,
		Labels: map[string]string{ClusterLabel: cluster.Name, ComponentLabel: redisComponent},
	}}
}

func TestEnsurePVCPolicies_PersistsOnceAndPreservesLegacy(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		for _, primaries := range []int32{0, 3} {
			cluster := deletionCluster()
			cluster.Finalizers = nil
			cluster.Spec.Ephemeral = ephemeral
			cluster.Spec.Primaries = primaries
			cluster.Spec.DeletePVC = new(true)
			// Simulate API-server read defaulting: defaults are non-nil before normalization.
			cluster.Spec.DeletePVCOnScaleDown = new(false)
			cluster.Spec.DeletePVCOnDeletion = new(true)
			writes := 0
			c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch,
					obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			r := &RedkeyReconciler{Client: c}
			require.NoError(t, r.ensurePVCPolicies(t.Context(), cluster))
			require.NoError(t, r.ensurePVCPolicies(t.Context(), cluster))
			require.Equal(t, 1, writes)
			var stored redisv1.Redkey
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, pvcPoliciesVersion, stored.Annotations[PVCPoliciesAnnotation])
			require.False(t, *stored.Spec.DeletePVCOnScaleDown)
			require.True(t, *stored.Spec.DeletePVCOnDeletion)
			require.True(t, *stored.Spec.DeletePVC)
			require.Equal(t, !ephemeral, controllerutil.ContainsFinalizer(&stored, PVCFinalizer))
			stored.Spec.DeletePVC = new(false)
			require.False(t, stored.Spec.ShouldDeletePVCOnScaleDown())
			require.True(t, stored.Spec.ShouldDeletePVCOnDeletion())
		}
	}
}

func TestEnsurePVCPolicies_PreservesExplicitValuesAndRetriesConflict(t *testing.T) {
	cluster := deletionCluster()
	cluster.Spec.DeletePVCOnScaleDown = new(true)
	cluster.Spec.DeletePVCOnDeletion = new(false)
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster).Build()
	r := &RedkeyReconciler{Client: c}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	stale := cluster.DeepCopy()
	require.NoError(t, r.ensurePVCPolicies(t.Context(), cluster))
	require.True(t, *cluster.Spec.DeletePVCOnScaleDown)
	require.False(t, *cluster.Spec.DeletePVCOnDeletion)
	require.True(t, apierrors.IsConflict(r.ensurePVCPolicies(t.Context(), stale)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), stale))
	require.NoError(t, r.ensurePVCPolicies(t.Context(), stale))
}

func TestFinalizeRedkey_WaitsForPVCDisappearance(t *testing.T) {
	cluster := deletionCluster()
	cluster.Finalizers = append(cluster.Finalizers, "example.test/other")
	pvc := deletionPVC(cluster, "data-storage-7") // Also cover retained, out-of-range claims.
	pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	unrelated := deletionPVC(cluster, "unrelated")
	unrelated.Labels[ClusterLabel] = "another-cluster"
	foreign := deletionPVC(cluster, "foreign")
	foreign.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet", Name: "foreign", UID: "foreign-uid"}}
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, pvc, unrelated, foreign).Build()
	r := &RedkeyReconciler{Client: c}
	require.NoError(t, c.Delete(t.Context(), cluster))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	for range 2 {
		res, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Positive(t, res.RequeueAfter)
	}
	var terminating redisv1.Redkey
	require.NoError(t, c.Get(t.Context(), req.NamespacedName, &terminating))
	require.Contains(t, terminating.Finalizers, PVCFinalizer)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
	require.False(t, pvc.DeletionTimestamp.IsZero())
	require.Equal(t, []string{"kubernetes.io/pvc-protection"}, pvc.Finalizers)
	pvc.Finalizers = nil // Emulate the protection controller, never production cleanup.
	require.NoError(t, c.Update(t.Context(), pvc))
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), req.NamespacedName, &terminating))
	require.NotContains(t, terminating.Finalizers, PVCFinalizer)
	require.Contains(t, terminating.Finalizers, "example.test/other")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(unrelated), unrelated))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(foreign), foreign))
}

func TestFinalizeRedkey_DeleteErrorKeepsFinalizer(t *testing.T) {
	cluster := deletionCluster()
	pvc := deletionPVC(cluster, "data-storage-0")
	base := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, pvc).Build()
	require.NoError(t, base.Delete(t.Context(), cluster))
	r := &RedkeyReconciler{Client: &deleteErrClient{Client: base}}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
	require.ErrorContains(t, err, "delete error")
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Contains(t, cluster.Finalizers, PVCFinalizer)
	r.Client = base
	for range 2 {
		_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster)))
}

func TestFinalizeRedkey_StopsWorkloadsBeforeDeletingPVCs(t *testing.T) {
	cluster := deletionCluster()
	owner := []metav1.OwnerReference{{APIVersion: redisv1.GroupVersion.String(), Kind: "Redkey", Name: cluster.Name, UID: cluster.UID}}
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-robin", Namespace: cluster.Namespace, OwnerReferences: owner}}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, OwnerReferences: owner}}
	pvc := deletionPVC(cluster, "data-storage-0")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "storage-0", Namespace: cluster.Namespace, Labels: pvc.Labels}}
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, deploy, sts, pvc, pod).Build()
	r := &RedkeyReconciler{Client: c}
	pending, err := r.finalizeRedkey(t.Context(), cluster)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	pending, err = r.finalizeRedkey(t.Context(), cluster)
	require.NoError(t, err)
	require.True(t, pending)
	pending, err = r.finalizeRedkey(t.Context(), cluster)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
	require.NoError(t, c.Delete(t.Context(), pod))
	pending, err = r.finalizeRedkey(t.Context(), cluster)
	require.NoError(t, err)
	require.True(t, pending)
	pending, err = r.finalizeRedkey(t.Context(), cluster)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestFinalizeRedkey_LivePolicyWithoutConfigOrSecret(t *testing.T) {
	cluster := deletionCluster()
	cluster.Spec.Auth = redisv1.RedisAuth{SecretName: "missing"}
	cluster.Spec.DeletePVCOnDeletion = new(false)
	pvc := deletionPVC(cluster, "data-storage-0")
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, pvc).Build()
	r := &RedkeyReconciler{Client: c}
	require.NoError(t, c.Delete(t.Context(), cluster))
	stale := cluster.DeepCopy()
	stale.Spec.DeletePVCOnDeletion = new(true)
	_, err := r.reconcileDeletion(t.Context(), stale)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
}

func TestFinalizeRedkey_NormalizesNativeRetentionBeforePreservingPVCs(t *testing.T) {
	cluster := deletionCluster()
	cluster.Spec.DeletePVCOnDeletion = new(false)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, UID: "statefulset-uid",
			OwnerReferences: []metav1.OwnerReference{{Kind: "Redkey", Name: cluster.Name, UID: cluster.UID}},
		},
		Spec: appsv1.StatefulSetSpec{
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			},
		},
	}
	pvc := deletionPVC(cluster, "data-storage-0")
	pvc.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet", Name: sts.Name, UID: sts.UID}}
	terminating := deletionPVC(cluster, "data-storage-1")
	terminating.OwnerReferences = pvc.OwnerReferences
	terminating.DeletionTimestamp = new(metav1.Now())
	terminating.Finalizers = []string{"kubernetes.io/pvc-protection"}
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, sts, pvc, terminating).Build()
	r := &RedkeyReconciler{Client: c}
	for range 2 {
		pending, err := r.finalizeRedkey(t.Context(), cluster)
		require.NoError(t, err)
		require.True(t, pending)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.RetainPersistentVolumeClaimRetentionPolicyType, sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted)
	require.Equal(t, appsv1.RetainPersistentVolumeClaimRetentionPolicyType, sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled)
	// Emulate the StatefulSet controller acknowledging Retain before workload deletion.
	pvc.OwnerReferences = nil
	require.NoError(t, c.Update(t.Context(), pvc))
	for range 2 {
		_, err := r.finalizeRedkey(t.Context(), cluster)
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
}

func TestFinalizeRedkey_RejectsUnrelatedWorkload(t *testing.T) {
	cluster := deletionCluster()
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace}}
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster, sts).Build()
	r := &RedkeyReconciler{Client: c}
	_, err := r.finalizeRedkey(t.Context(), cluster)
	require.ErrorContains(t, err, "not owned")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
}

func TestEnsurePVCPolicies_ReportsWriteErrors(t *testing.T) {
	cluster := deletionCluster()
	c := fake.NewClientBuilder().WithScheme(getScheme()).WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch,
			client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("write denied")
		}}).Build()
	r := &RedkeyReconciler{Client: c}
	require.ErrorContains(t, r.ensurePVCPolicies(t.Context(), cluster), "write denied")
}
