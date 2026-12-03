// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/internal/controller"
)

func policyCRD(t *testing.T, name string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "redkey.inditex.dev_"+name+".yaml"))
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))
	return &crd
}

func updatePolicyCRD(t *testing.T, c client.Client, desired *apiextensionsv1.CustomResourceDefinition) {
	t.Helper()
	var current apiextensionsv1.CustomResourceDefinition
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(desired), &current))
	current.Spec = desired.Spec
	require.NoError(t, c.Update(t.Context(), &current))
}

func waitForPolicyDefault(t *testing.T, c client.Client, control *redisv1.Redkey, present bool) {
	t.Helper()
	require.NoError(t, wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, time.Minute, true,
		func(ctx context.Context) (bool, error) {
			var read redisv1.Redkey
			if err := c.Get(ctx, client.ObjectKeyFromObject(control), &read); err != nil {
				return false, err
			}
			return (read.Spec.DeletePVCOnDeletion != nil) == present, nil
		}))
}

// This isolated API server deliberately changes CRD defaults; never change the shared suite CRDs.
func TestPVCPolicies_PersistMigrationBeyondReadDefaulting(t *testing.T) {
	crd := policyCRD(t, "redkeys")
	old := crd.DeepCopy()
	for i := range old.Spec.Versions {
		properties := old.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["spec"].Properties
		delete(properties, "deletePVCOnScaleDown")
		delete(properties, "deletePVCOnDeletion")
	}
	env := &envtest.Environment{
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{old, policyCRD(t, "redkeyconfigs")},
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	s := runtime.NewScheme()
	require.NoError(t, redisv1.AddToScheme(s))
	require.NoError(t, apiextensionsv1.AddToScheme(s))
	// Normal active reconciliation also creates Robin RBAC.
	require.NoError(t, scheme.AddToScheme(s))
	c, err := client.New(config, client.Options{Scheme: s})
	require.NoError(t, err)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pvc-migration"}}
	require.NoError(t, c.Create(t.Context(), ns))
	clusters := make([]*redisv1.Redkey, 0, 8)
	for _, ephemeral := range []bool{false, true} {
		for _, primaries := range []int32{0, 3} {
			for _, legacy := range []bool{false, true} {
				cluster := newTestCluster(fmt.Sprintf("migration-%t-%d-%t", ephemeral, primaries, legacy), ns.Name)
				cluster.Spec.Ephemeral = ephemeral
				cluster.Spec.Primaries = primaries
				if !ephemeral {
					cluster.Spec.Storage = "1Gi"
				}
				cluster.Spec.PurgeKeysOnRebalance = new(false)
				cluster.Spec.DeletePVC = new(legacy)
				require.NoError(t, c.Create(t.Context(), cluster))
				clusters = append(clusters, cluster)
			}
		}
	}
	control := newTestCluster("unreconciled-control", ns.Name)
	require.NoError(t, c.Create(t.Context(), control))
	helmCluster := &redisv1.Redkey{ObjectMeta: metav1.ObjectMeta{Name: "helm-owned", Namespace: ns.Name}}
	helmManifest := `{
		"apiVersion":"redkey.inditex.dev/v1beta1","kind":"Redkey",
		"metadata":{"name":"helm-owned","namespace":"pvc-migration"},
		"spec":{"primaries":0,"ephemeral":true,%s
			"robin":{"image":"test/robin:latest","resources":{"limits":{"cpu":1}}}}
	}`
	applyHelm := func(policies string) error {
		patch := client.RawPatch(types.ApplyPatchType, []byte(fmt.Sprintf(helmManifest, policies)))
		return c.Patch(t.Context(), helmCluster, patch, client.FieldOwner("helm"))
	}
	require.NoError(t, applyHelm(""))
	updatePolicyCRD(t, c, crd)
	waitForPolicyDefault(t, c, control, true)
	explicit := newTestCluster("explicit-policies", ns.Name)
	explicit.Spec.DeletePVC = new(true)
	explicit.Spec.DeletePVCOnScaleDown = new(true)
	explicit.Spec.DeletePVCOnDeletion = new(false)
	require.NoError(t, c.Create(t.Context(), explicit))
	r := &controller.RedkeyReconciler{Client: c, APIReader: c, Scheme: s}
	for _, cluster := range append(clusters, explicit) {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		require.NoError(t, err)
	}
	t.Run("preserves-helm-field-ownership", func(t *testing.T) {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(helmCluster)})
		require.NoError(t, err)
		// A full typed Update converts numeric quantities to strings and steals SSA ownership.
		require.NoError(t, applyHelm(""))
		require.NoError(t, applyHelm(`"deletePVCOnDeletion":false,`))
		require.False(t, *helmCluster.Spec.DeletePVCOnDeletion)
	})
	withoutDefaults := crd.DeepCopy()
	for i := range withoutDefaults.Spec.Versions {
		properties := withoutDefaults.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["spec"].Properties
		for _, name := range []string{"deletePVCOnScaleDown", "deletePVCOnDeletion"} {
			property := properties[name]
			property.Default = nil
			properties[name] = property
		}
	}
	updatePolicyCRD(t, c, withoutDefaults)
	waitForPolicyDefault(t, c, control, false)
	for _, original := range clusters {
		var persisted redisv1.Redkey
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(original), &persisted))
		require.NotNil(t, persisted.Spec.DeletePVCOnScaleDown)
		require.NotNil(t, persisted.Spec.DeletePVCOnDeletion)
		require.False(t, *persisted.Spec.DeletePVCOnScaleDown)
		require.True(t, *persisted.Spec.DeletePVCOnDeletion)
		require.Equal(t, original.Spec.DeletePVC, persisted.Spec.DeletePVC)
		require.NotEmpty(t, persisted.Annotations[controller.PVCPoliciesAnnotation])
	}
	var persisted redisv1.Redkey
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(explicit), &persisted))
	require.True(t, *persisted.Spec.DeletePVCOnScaleDown)
	require.False(t, *persisted.Spec.DeletePVCOnDeletion)
	t.Run("finalization", func(t *testing.T) { testPVCFinalization(t, c) })
}

func testPVCFinalization(t *testing.T, c client.Client) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pvc-finalization"}}
	require.NoError(t, c.Create(t.Context(), ns))
	cluster := newTestCluster("storage", ns.Name)
	cluster.Spec.Ephemeral = false
	cluster.Spec.Primaries = 0
	cluster.Spec.Storage = "1Gi"
	cluster.Spec.PurgeKeysOnRebalance = new(false)
	require.NoError(t, c.Create(t.Context(), cluster))
	r := &controller.RedkeyReconciler{Client: c, Scheme: c.Scheme()}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "data-storage-7", Namespace: ns.Name, Finalizers: []string{"example.test/hold"},
			Labels: map[string]string{controller.ClusterLabel: cluster.Name, controller.ComponentLabel: "redis"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	require.NoError(t, c.Create(t.Context(), pvc))
	require.NoError(t, c.Delete(t.Context(), cluster))
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), req.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, controller.PVCFinalizer)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
	require.False(t, pvc.DeletionTimestamp.IsZero())
	pvc.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), pvc))
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), req.NamespacedName, cluster)))
}
