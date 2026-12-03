// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

const (
	// PVCFinalizer coordinates workload termination and final PVC cleanup.
	PVCFinalizer = "redkey.inditex.dev/pvc-cleanup"
	// PVCPoliciesAnnotation records the persistent normalization of policy defaults.
	PVCPoliciesAnnotation = "redkey.inditex.dev/pvc-policies-version"
	pvcPoliciesVersion    = "1"
	deletionPollInterval  = 2 * time.Second
	redisComponent        = "redis"
)

func (r *RedkeyReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *RedkeyReconciler) ensurePVCPolicies(ctx context.Context, cluster *redisv1.Redkey) error {
	normalized := cluster.Annotations[PVCPoliciesAnnotation] == pvcPoliciesVersion &&
		cluster.Spec.DeletePVCOnScaleDown != nil && cluster.Spec.DeletePVCOnDeletion != nil
	if normalized && (cluster.Spec.Ephemeral || controllerutil.ContainsFinalizer(cluster, PVCFinalizer)) {
		return nil
	}
	if cluster.Spec.DeletePVCOnScaleDown == nil {
		cluster.Spec.DeletePVCOnScaleDown = new(false)
	}
	if cluster.Spec.DeletePVCOnDeletion == nil {
		cluster.Spec.DeletePVCOnDeletion = new(true)
	}
	if cluster.Annotations == nil {
		cluster.Annotations = map[string]string{}
	}
	cluster.Annotations[PVCPoliciesAnnotation] = pvcPoliciesVersion
	if !cluster.Spec.Ephemeral {
		controllerutil.AddFinalizer(cluster, PVCFinalizer)
	}
	// Explicitly persist read-defaulted fields without rewriting unrelated spec
	// values (for example quantities), which can steal Helm's SSA ownership.
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": cluster.ResourceVersion,
			"annotations":     map[string]string{PVCPoliciesAnnotation: pvcPoliciesVersion},
			"finalizers":      cluster.Finalizers,
		},
		"spec": map[string]*bool{
			"deletePVCOnScaleDown": cluster.Spec.DeletePVCOnScaleDown,
			"deletePVCOnDeletion":  cluster.Spec.DeletePVCOnDeletion,
		},
	})
	if err != nil {
		return fmt.Errorf("encoding PVC policy normalization: %w", err)
	}
	if err := r.Patch(ctx, cluster, client.RawPatch(types.MergePatchType, data)); err != nil {
		return fmt.Errorf("persisting PVC policies and finalizer: %w", err)
	}
	return nil
}

func (r *RedkeyReconciler) reconcileDeletion(ctx context.Context, cluster *redisv1.Redkey) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cluster, PVCFinalizer) {
		return ctrl.Result{}, nil
	}
	// Finalization must not trust a stale cache when deciding whether cleanup is complete.
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	pending, err := r.finalizeRedkey(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pending {
		return ctrl.Result{RequeueAfter: deletionPollInterval}, nil
	}
	controllerutil.RemoveFinalizer(cluster, PVCFinalizer)
	if err := r.Update(ctx, cluster); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing PVC finalizer: %w", err)
	}
	logf.FromContext(ctx).Info("Redkey finalization complete", "cluster", cluster.Name)
	return ctrl.Result{}, nil
}

func (r *RedkeyReconciler) finalizeRedkey(ctx context.Context, cluster *redisv1.Redkey) (bool, error) {
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-robin", Namespace: cluster.Namespace}}
	if pending, err := r.deleteOwnedWorkload(ctx, cluster, deploy); pending || err != nil {
		return pending, err
	}
	if pending, err := r.waitForPods(ctx, cluster, RobinComponent); pending || err != nil {
		return pending, err
	}
	if !cluster.Spec.ShouldDeletePVCOnDeletion() {
		if pending, err := r.preparePVCRetention(ctx, cluster); pending || err != nil {
			return pending, err
		}
	}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace}}
	if pending, err := r.deleteOwnedWorkload(ctx, cluster, sts); pending || err != nil {
		return pending, err
	}
	if pending, err := r.waitForPods(ctx, cluster, redisComponent); pending || err != nil {
		return pending, err
	}
	if !cluster.Spec.ShouldDeletePVCOnDeletion() {
		return false, nil
	}
	claims, err := r.clusterPVCs(ctx, cluster)
	if err != nil {
		return false, err
	}
	for i := range claims {
		pvc := &claims[i]
		if !pvc.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("deleting PVC %s: %w", pvc.Name, err)
		}
	}
	if len(claims) > 0 {
		logf.FromContext(ctx).Info("Waiting for PVC deletion", "cluster", cluster.Name, "remaining", len(claims))
	}
	return len(claims) > 0, nil
}

func (r *RedkeyReconciler) deleteOwnedWorkload(ctx context.Context, cluster *redisv1.Redkey, obj client.Object) (bool, error) {
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !ownedByRedkey(obj, cluster) {
		return false, fmt.Errorf("refusing to delete %T %s not owned by Redkey %s", obj, obj.GetName(), cluster.UID)
	}
	if obj.GetDeletionTimestamp().IsZero() {
		uid := obj.GetUID()
		if err := r.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationForeground),
			client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("deleting %T %s: %w", obj, obj.GetName(), err)
		}
	}
	logf.FromContext(ctx).Info("Waiting for workload deletion", "kind", fmt.Sprintf("%T", obj), "name", obj.GetName())
	return true, nil
}

func ownedByRedkey(obj client.Object, cluster *redisv1.Redkey) bool {
	for _, owner := range obj.GetOwnerReferences() {
		if owner.UID == cluster.UID && owner.Kind == "Redkey" {
			return true
		}
	}
	return false
}

func (r *RedkeyReconciler) waitForPods(ctx context.Context, cluster *redisv1.Redkey, component string) (bool, error) {
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{ClusterLabel: cluster.Name, ComponentLabel: component}); err != nil {
		return false, fmt.Errorf("listing %s Pods during finalization: %w", component, err)
	}
	if len(pods.Items) > 0 {
		logf.FromContext(ctx).Info("Waiting for Pods to terminate", "component", component, "remaining", len(pods.Items))
	}
	return len(pods.Items) > 0, nil
}

func (r *RedkeyReconciler) clusterPVCs(ctx context.Context, cluster *redisv1.Redkey) ([]corev1.PersistentVolumeClaim, error) {
	var list corev1.PersistentVolumeClaimList
	if err := r.apiReader().List(ctx, &list, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{ClusterLabel: cluster.Name, ComponentLabel: redisComponent}); err != nil {
		return nil, fmt.Errorf("listing PVCs during finalization: %w", err)
	}
	claims := make([]corev1.PersistentVolumeClaim, 0, len(list.Items))
	for _, pvc := range list.Items {
		if hasForeignPVCOwner(&pvc, cluster) {
			logf.FromContext(ctx).Info("Skipping PVC with unrelated owner", "pvc", pvc.Name)
			continue
		}
		claims = append(claims, pvc)
	}
	return claims, nil
}

func hasForeignPVCOwner(pvc *corev1.PersistentVolumeClaim, cluster *redisv1.Redkey) bool {
	for _, owner := range pvc.OwnerReferences {
		switch owner.Kind {
		case "Redkey":
			if owner.UID != cluster.UID {
				return true
			}
		case "StatefulSet":
			if owner.Name != cluster.Name {
				return true
			}
		case "Pod":
			if !strings.HasPrefix(owner.Name, cluster.Name+"-") {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func (r *RedkeyReconciler) preparePVCRetention(ctx context.Context, cluster *redisv1.Redkey) (bool, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(cluster), sts); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !ownedByRedkey(sts, cluster) {
		return false, fmt.Errorf("refusing to change retention on unrelated StatefulSet %s", sts.Name)
	}
	retain := appsv1.RetainPersistentVolumeClaimRetentionPolicyType
	desired := appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: retain, WhenScaled: retain}
	if sts.Spec.PersistentVolumeClaimRetentionPolicy == nil || *sts.Spec.PersistentVolumeClaimRetentionPolicy != desired {
		sts.Spec.PersistentVolumeClaimRetentionPolicy = &desired
		if err := r.Update(ctx, sts); err != nil {
			return false, fmt.Errorf("preserving StatefulSet PVCs: %w", err)
		}
		return true, nil
	}
	claims, err := r.clusterPVCs(ctx, cluster)
	if err != nil {
		return false, err
	}
	for _, pvc := range claims {
		if !pvc.DeletionTimestamp.IsZero() {
			logf.FromContext(ctx).Info("Cannot preserve PVC whose deletion already started", "pvc", pvc.Name)
			continue
		}
		for _, owner := range pvc.OwnerReferences {
			if owner.Kind == "StatefulSet" || owner.Kind == "Pod" {
				logf.FromContext(ctx).Info("Waiting for StatefulSet controller to retain PVC", "pvc", pvc.Name)
				return true, nil
			}
		}
	}
	return false, nil
}
