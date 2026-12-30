// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

const defaultRedisConfig = `maxmemory 90mb
maxmemory-policy allkeys-lru
protected-mode no
appendonly no
save ""`

// Redis configuration of the clusters with replicas. The k6 load writes keys with a TTL and the
// control data written by the specs has none, so volatile-lru evicts the load and never the control
// keys: the specs can require every control key to survive a fault. The memory limit leaves room for
// the copy-on-write of a full synchronization under load. enable-debug-command lets the specs hold an
// atomic slot migration in progress (DEBUG ASM-FAILPOINT) to cut Robin off in the middle of it. A crash
// that the specs inject (DEBUG SEGFAULT) skips the fast memory test that Redis runs when it crashes
// (crash-memcheck-enabled): it is diagnostic only and took 85 s in one of 33 crashes of a run (#282).
const (
	replicatedRedisConfig = `maxmemory 200mb
maxmemory-policy volatile-lru
protected-mode no
enable-debug-command yes
crash-memcheck-enabled no
appendonly no
save ""`
	replicatedPersistentRedisConfig = `maxmemory 200mb
maxmemory-policy volatile-lru
protected-mode no
enable-debug-command yes
crash-memcheck-enabled no
appendonly yes
appendfsync everysec`
	// noReplicasPersistentRedisConfig is for a persistent cluster without replicas, where the AOF is
	// the only copy of a shard and a slot migration leaves the keys it moves only in the AOF of the
	// node that received them. With everysec a node that is killed within a second of receiving them
	// loses keys that their previous owner had already deleted; with always an acknowledged write, and
	// a key that finished migrating, survives a crash, so the specs can require every control key and
	// every acknowledged write.
	noReplicasPersistentRedisConfig = `maxmemory 200mb
maxmemory-policy volatile-lru
protected-mode no
enable-debug-command yes
crash-memcheck-enabled no
appendonly yes
appendfsync always`
	// replicatedStorage is the PVC size of the persistent clusters with replicas.
	replicatedStorage = "1Gi"
)

// ClusterOptions configures a Redkey for chaos testing.
type ClusterOptions struct {
	Name                 string
	Namespace            string
	Primaries            int32
	ReplicasPerPrimary   int32
	PurgeKeysOnRebalance bool

	// Persistent makes the cluster non-ephemeral, with a PVC per node.
	Persistent bool
	// RetainPVCs keeps the PVCs of the nodes that are removed (the temporary ones of an upgrade included),
	// which is the default of the product. The chaos clusters delete them unless it is set.
	RetainPVCs bool
	// Config overrides the Redis configuration (defaultRedisConfig when empty).
	Config string
	// RedisResources overrides the Redis container resources (defaultRedisResources when nil).
	RedisResources *corev1.ResourceRequirements
	// Pdb configures the PodDisruptionBudget.
	Pdb redkeyv1beta1.Pdb
	// Availability is the spec.availability of the cluster.
	Availability *redkeyv1beta1.Availability
	// StatefulSetOverride is applied to the Redis StatefulSet, together with the default override.
	StatefulSetOverride *redkeyv1beta1.PartialStatefulSet
	// NoOverride leaves out the default override (see withDefaultOverride).
	NoOverride bool
}

// OverrideMarker is the key of the labels and the annotation of the default override.
const OverrideMarker = "chaos.redkey.inditex.dev/override"

// withDefaultOverride returns the override of the cluster. Unless NoOverride is set, it carries what the chart of a
// real deployment writes, a label and an annotation on the Redis pods and a label on the Service, so that the faults
// hit pods whose template went through the override merge of Robin: an override that dropped what Robin needs to
// recreate a crashed pod went unnoticed while no chaos cluster had one (redkey-robin#242).
func (o ClusterOptions) withDefaultOverride() *redkeyv1beta1.RedkeyOverrideSpec {
	sts := o.StatefulSetOverride.DeepCopy()
	if o.NoOverride {
		if sts == nil {
			return nil
		}
		return &redkeyv1beta1.RedkeyOverrideSpec{StatefulSet: sts}
	}
	if sts == nil {
		sts = &redkeyv1beta1.PartialStatefulSet{}
	}
	if sts.Spec == nil {
		sts.Spec = &redkeyv1beta1.PartialStatefulSetSpec{}
	}
	if sts.Spec.Template == nil {
		sts.Spec.Template = &redkeyv1beta1.PartialPodTemplateSpec{}
	}
	meta := &sts.Spec.Template.Metadata
	meta.Labels = withMarker(meta.Labels)
	meta.Annotations = withMarker(meta.Annotations)
	return &redkeyv1beta1.RedkeyOverrideSpec{
		StatefulSet: sts,
		Service:     &redkeyv1beta1.PartialService{Metadata: metav1.ObjectMeta{Labels: withMarker(nil)}},
	}
}

func withMarker(m map[string]string) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	m[OverrideMarker] = "true"
	return m
}

// DefaultClusterOptions returns chaos-tuned, ephemeral cluster options.
func DefaultClusterOptions(name, namespace string, primaries int32, purgeKeysOnRebalance bool) ClusterOptions {
	return ClusterOptions{
		Name:                 name,
		Namespace:            namespace,
		Primaries:            primaries,
		ReplicasPerPrimary:   0,
		PurgeKeysOnRebalance: purgeKeysOnRebalance,
	}
}

// ReplicatedClusterOptions returns options for a cluster with replicasPerPrimary replicas per
// primary, ephemeral or persistent (AOF on a PVC per node), tuned so that control keys survive the
// k6 load (see replicatedRedisConfig). Keys are never purged on rebalance.
func ReplicatedClusterOptions(
	name, namespace string, primaries, replicasPerPrimary int32, persistent bool,
) ClusterOptions {
	opts := DefaultClusterOptions(name, namespace, primaries, false)
	opts.ReplicasPerPrimary = replicasPerPrimary
	opts.Persistent = persistent
	opts.Config = replicatedRedisConfig
	if persistent {
		opts.Config = replicatedPersistentRedisConfig
	}
	opts.RedisResources = &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	if replicasPerPrimary > 0 && AvailabilityEnabled() {
		opts = opts.WithAvailability()
	}
	return opts
}

// WithAvailability returns the options with what keeps a cluster with replicas available while its pods are
// evicted: the cluster-aware readiness, the failover on shutdown and a PodDisruptionBudget of one pod.
func (o ClusterOptions) WithAvailability() ClusterOptions {
	o.Availability = &redkeyv1beta1.Availability{
		Readiness: redkeyv1beta1.ReadinessClusterAware, FailoverOnShutdown: true,
	}
	o.Pdb = redkeyv1beta1.Pdb{Enabled: true, PdbSizeUnavailable: intstr.FromInt32(1)}
	return o
}

// NoReplicasClusterOptions returns options for a cluster without replicas, ephemeral or persistent,
// tuned like ReplicatedClusterOptions. A persistent one fsyncs every write (see
// noReplicasPersistentRedisConfig).
func NoReplicasClusterOptions(name, namespace string, primaries int32, persistent bool) ClusterOptions {
	opts := ReplicatedClusterOptions(name, namespace, primaries, 0, persistent)
	if persistent {
		opts.Config = noReplicasPersistentRedisConfig
	}
	return opts
}

// BuildRedkey builds a Redkey object from the options: ephemeral unless Persistent is set.
func (o ClusterOptions) BuildRedkey() *redkeyv1beta1.Redkey {
	cluster := &redkeyv1beta1.Redkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      o.Name,
			Namespace: o.Namespace,
		},
		Spec: redkeyv1beta1.RedkeySpec{
			Primaries:          o.Primaries,
			ReplicasPerPrimary: o.ReplicasPerPrimary,
			Ephemeral:          !o.Persistent,
			Image:              GetRedisImage(),
			Robin: redkeyv1beta1.RobinSpec{
				Image:     GetRobinImage(),
				Resources: defaultRobinResources(),
				Config:    defaultRobinConfig(),
			},
			Config:               defaultRedisConfig,
			SkipIfSuperseded:     true,
			PurgeKeysOnRebalance: ptr.To(o.PurgeKeysOnRebalance),
			DeletePVC:            ptr.To(true),
			Resources:            defaultRedisResources(),
			Pdb:                  o.Pdb,
			Availability:         o.Availability.DeepCopy(),
		},
	}
	if o.Config != "" {
		cluster.Spec.Config = o.Config
	}
	if o.RedisResources != nil {
		cluster.Spec.Resources = o.RedisResources
	}
	if o.Persistent {
		cluster.Spec.Storage = replicatedStorage
		cluster.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	if o.RetainPVCs {
		cluster.Spec.DeletePVC = ptr.To(false)
		cluster.Spec.DeletePVCOnScaleDown = ptr.To(false)
	}
	cluster.Spec.Override = o.withDefaultOverride()
	return cluster
}

// CreateRedkey creates a Redkey in the given namespace.
func CreateRedkey(
	ctx context.Context,
	c client.Client,
	opts ClusterOptions,
) (*redkeyv1beta1.Redkey, error) {
	cluster := opts.BuildRedkey()
	if err := c.Create(ctx, cluster); err != nil {
		return nil, fmt.Errorf("creating Redkey %s/%s: %w", opts.Namespace, opts.Name, err)
	}
	return cluster, nil
}

// GetRedkey fetches the current Redkey CR.
func GetRedkey(
	ctx context.Context,
	c client.Client,
	namespace, name string,
) (*redkeyv1beta1.Redkey, error) {
	cluster := &redkeyv1beta1.Redkey{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cluster); err != nil {
		return nil, err
	}
	return cluster, nil
}

// ScaleCluster updates spec.primaries on the Redkey, retrying on conflicts and on
// validation errors raised while the cluster is not yet Ready (the operator/Robin may reject a
// topology change until the cluster stabilizes).
func ScaleCluster(ctx context.Context, c client.Client, namespace, name string, primaries int32) error {
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, scaleAckTimeout, true,
		func(ctx context.Context) (bool, error) {
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				cluster := &redkeyv1beta1.Redkey{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cluster); err != nil {
					return err
				}
				cluster.Spec.Primaries = primaries
				return c.Update(ctx, cluster)
			})
			if err == nil {
				return true, nil
			}
			// Retry while the cluster is not Ready (validation rejects topology changes).
			if apierrors.IsInvalid(err) || apierrors.IsConflict(err) {
				return false, nil
			}
			return false, err
		})
}

// UpdateRedkey applies mutate to the Redkey, retrying on conflicts.
func UpdateRedkey(
	ctx context.Context, c client.Client, namespace, name string, mutate func(*redkeyv1beta1.Redkey),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cluster, err := GetRedkey(ctx, c, namespace, name)
		if err != nil {
			return err
		}
		mutate(cluster)
		return c.Update(ctx, cluster)
	})
}

// WaitForScaleAck waits until the Redis StatefulSet reflects the expected replica count, which
// happens after Robin reconciles the new topology. With PurgeKeysOnRebalance the StatefulSet may be
// recreated, so polling tolerates a transiently missing StatefulSet.
func WaitForScaleAck(ctx context.Context, c client.Client, namespace, name string, expectedReplicas int32) error {
	return wait.PollUntilContextTimeout(ctx, 3*time.Second, scaleAckTimeout, true,
		func(ctx context.Context) (bool, error) {
			sts := &appsv1.StatefulSet{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sts); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			if sts.Spec.Replicas == nil {
				return false, nil
			}
			return *sts.Spec.Replicas == expectedReplicas, nil
		})
}

// GetStatefulSetReplicas returns the desired replica count of the Redis StatefulSet.
func GetStatefulSetReplicas(ctx context.Context, c client.Client, namespace, name string) (int32, error) {
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sts); err != nil {
		return 0, err
	}
	if sts.Spec.Replicas == nil {
		return 0, nil
	}
	return *sts.Spec.Replicas, nil
}

func defaultRedisResources() *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("300m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
}

func defaultRobinResources() *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
}

// defaultRobinConfig returns a RobinConfig with shortened intervals to speed up chaos recovery.
func defaultRobinConfig() *redkeyv1beta1.RobinConfig {
	reconcileInterval := 5
	reconcileIntervalOnError := 3
	reconcileIntervalOnWait := 3
	clusterMeetWait := 2

	return &redkeyv1beta1.RobinConfig{
		Reconciler: &redkeyv1beta1.RobinConfigReconciler{
			IntervalSeconds:        &reconcileInterval,
			IntervalOnErrorSeconds: &reconcileIntervalOnError,
			IntervalOnWaitSeconds:  &reconcileIntervalOnWait,
		},
		Cluster: &redkeyv1beta1.RobinConfigCluster{
			ClusterMeetWaitSeconds: &clusterMeetWait,
		},
	}
}
