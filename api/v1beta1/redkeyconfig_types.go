// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConfigPhase constants for RedkeyConfig lifecycle.
const (
	ConfigPhasePending    = "Pending"
	ConfigPhaseInProgress = "InProgress"
	ConfigPhaseSuperseded = "Superseded"
	ConfigPhaseApplied    = "Applied"
)

// Operational phase constants for RedkeyConfig status.
const (
	ClusterStatusInitializing  = "Initializing"
	ClusterStatusConfiguring   = "Configuring"
	ClusterStatusReady         = "Ready"
	ClusterStatusScalingUp     = "ScalingUp"
	ClusterStatusScalingDown   = "ScalingDown"
	ClusterStatusScalingToZero = "ScalingToZero"
	ClusterStatusUpgrading     = "Upgrading"
	ClusterStatusMaintenance   = "Maintenance"
	ClusterPhaseRebalancing    = "Rebalancing"
	ClusterPhaseError          = "Error"
)

// Substatus constants for scaling operations (informational only — not used for control flow).
const (
	// Common substatus values shared across scaling operations.
	SubstatusWaitingForPods    = "WaitingForPods"    // Waiting for the StatefulSet pods to be scheduled and Ready.
	SubstatusRebalancing       = "Rebalancing"       // Redistributing hash slots across the cluster primaries.
	SubstatusAttachingReplicas = "AttachingReplicas" // Associating replica nodes to their assigned primaries.
	SubstatusVerifying         = "Verifying"         // Checking cluster health and slot coverage before completion.
	SubstatusFailingOver       = "FailingOver"       // Coordinated CLUSTER FAILOVER moving a shard's primary role to another pod.

	// ScaleUp specific.
	SubstatusInitializingNodes = "InitializingNodes" // Meeting the new nodes into the cluster before rebalancing.

	// ScaleDown specific.
	SubstatusDrainingPrimaries    = "DrainingPrimaries"    // Migrating slots off the primaries that will be removed.
	SubstatusRemovingNodes        = "RemovingNodes"        // Forgetting the drained nodes from the cluster topology.
	SubstatusShrinkingStatefulSet = "ShrinkingStatefulSet" // Scaling the StatefulSet down to the new node count.

	// FastScaling specific.
	SubstatusDeletingStatefulSet = "DeletingStatefulSet" // Removing the existing StatefulSet to recreate it from scratch.
	SubstatusRecreatingCluster   = "RecreatingCluster"   // Recreating the StatefulSet with the new topology.
	SubstatusFormingCluster      = "FormingCluster"      // Forming the cluster from the freshly created nodes.

	// ScaleToZero specific.
	SubstatusDeletingResources = "DeletingResources" // Tearing down the StatefulSet and related resources.
	SubstatusDeletingPVCs      = "DeletingPVCs"      // Removing the PersistentVolumeClaims for the cluster.

	// Upgrade — Rolling N+1 substatus values. Each shard is moved to a group of upgraded pods by
	// replication and a coordinated failover; no slots are migrated.
	SubstatusUpgradeScalingUp           = "AddingExtraNode"     // Scaling StatefulSet up by 1 primary + replicas and meeting the extra pods.
	SubstatusUpgradeSyncingReplicas     = "SyncingReplicas"     // Upgraded pods replicating the primary of the shard being upgraded.
	SubstatusUpgradeRollingUpdate       = "RollingUpdate"       // Recreating the shard's previous pods with the new pod template.
	SubstatusUpgradeReleasingExtraNodes = "ReleasingExtraNodes" // Moving the shard served by the extra pods back to regular pods.
	SubstatusUpgradeScalingDown         = "RemovingExtraNode"   // Scaling StatefulSet back to original size.

	// Legacy Rolling N+1 substatus values, written only by Robin 0.2.x and earlier (slot-migration
	// upgrade). Newer Robin versions read them only to detect an upgrade started by an older Robin.
	SubstatusUpgradeResharding = "DrainingNode"    // Migrating slots from current partition node to destination.
	SubstatusUpgradeEnding     = "MovingLastSlots" // Migrating slots from extra node back to node 0.

	// Upgrade — Fast Upgrade substatus values.
	SubstatusFastUpgrading     = "FastUpgrading"  // StatefulSet updated and pods deleted for fast upgrade.
	SubstatusEndingFastUpgrade = "FormingCluster" // Waiting for pods to restart and cluster to reform.

	// SubstatusRemediating indicates the health-reconciler is actively remediating an applied
	// cluster (healing membership, recovering slot coverage or rebalancing). It is informational
	// and surfaces, alongside Status=Ready, that the data plane is not yet fully quiescent.
	SubstatusRemediating = "Remediating"
)

// Health condition types set on RedkeyConfig by Robin from the cluster health report and
// aggregated onto the Redkey by the Operator. They expose live data-plane health
// independently of the Ready/Phase semantics, which only reflect that a config was applied — a
// cluster can be Ready (config applied) while the health-reconciler is still healing or rebalancing.
// Status=True always means the positive condition holds (e.g. ConditionSlotsBalanced=True => the
// slots are balanced).
const (
	ConditionHealthy             = "Healthy"             // Rollup: the cluster passed every health check.
	ConditionMembershipHealthy   = "MembershipHealthy"   // Every node agrees on a consistent membership.
	ConditionSlotsCovered        = "SlotsCovered"        // All 16384 hash slots are owned by primaries that serve them.
	ConditionSlotsBalanced       = "SlotsBalanced"       // Slots are evenly distributed across primaries.
	ConditionReplicasBalanced    = "ReplicasBalanced"    // Replicas are correctly spread across primaries.
	ConditionReplicasLinked      = "ReplicasLinked"      // Every replica has its link to its primary up and holds a complete copy.
	ConditionClusterCheckPassing = "ClusterCheckPassing" // redis-cli --cluster check reports no problems.
)

// ConditionNodePlacement is False when the loss of one Kubernetes node would take every copy of a shard or the
// majority of the primaries (redkey-robin#217). It does not count for Healthy, since nothing is broken until that node
// is lost, and only clusters with replicas have it: the Operator mirrors it onto the Redkey while Robin writes it.
const ConditionNodePlacement = "NodePlacement"

// Progressing condition written by Robin on the RedkeyConfig that it is applying, and mirrored by the Operator onto
// the Redkey. Status=True means the operation moves; it is False, with reason NoProgress and a message that says
// what it waits for, when the configuration has made no progress for a while, which Robin never abandons by itself
// (redkey-robin#42).
const (
	ConditionProgressing = "Progressing"
	ReasonProgressing    = "Progressing" // The configuration being applied makes progress.
	ReasonNoProgress     = "NoProgress"  // The configuration being applied has made no progress for a while.
)

// Force mark of a configuration (redkey-robin#42). The owner of a cluster whose operation cannot complete sets
// ConfigForceApplyAnnotation on the Redkey, together with the corrective change of the spec: the Operator marks the
// RedkeyConfig it creates for that change with ConfigForcedAnnotation and removes the annotation from the Redkey, so
// that the following changes are not forced. Robin decides what the mark allows. It is meant for an imperative
// `kubectl annotate` on a stuck cluster, not for a declarative manifest, which would put it back.
const (
	// ConfigForceApplyAnnotation is set to "true" by the user on a Redkey to force the RedkeyConfig of its next change.
	ConfigForceApplyAnnotation = "redkey.inditex.dev/config-force-apply"
	// ConfigForcedAnnotation is set to "true" by the Operator on a RedkeyConfig created while the Redkey asked to force
	// it. It stays on the RedkeyConfig as the record that the configuration was forced.
	ConfigForcedAnnotation = "redkey.inditex.dev/config-forced"
	// ConfigMarkValue is the only value that sets either annotation.
	ConfigMarkValue = "true"
)

// RedkeyConfigSpec defines the desired state of RedkeyConfig.
// This spec is immutable after creation — set by the operator, read-only for Robin.
type RedkeyConfigSpec struct {
	// Sequence is a monotonically increasing counter set by the Operator.
	// +required
	Sequence int `json:"sequence"`

	// SkipIfSuperseded indicates whether Robin may skip this config if a newer one is pending.
	// +optional
	// +kubebuilder:default=false
	SkipIfSuperseded bool `json:"skipIfSuperseded"`

	// Mode selects the deployment topology: "cluster" (Redis Cluster) or "standalone"
	// (a single, non-clustered Redis instance).
	// +optional
	// +kubebuilder:default=cluster
	// +kubebuilder:validation:Enum=cluster;standalone
	Mode string `json:"mode,omitempty"`

	// Primaries specifies the number of Redis primary nodes in the cluster.
	// +required
	Primaries int32 `json:"primaries"`

	// ReplicasPerPrimary specifies how many replicas should be attached to each Redis Primary node.
	// +optional
	// +kubebuilder:default=0
	ReplicasPerPrimary int32 `json:"replicasPerPrimary"`

	// Ephemeral indicates whether storage is not persisted across pod restarts.
	// +optional
	Ephemeral bool `json:"ephemeral"`

	// Storage is the amount of persistent storage to request for each Redis node.
	// +optional
	Storage string `json:"storage,omitempty"`

	// StorageClassName is the name of the StorageClass to use for the PVC.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// Image is the Redis image to use.
	// +optional
	Image string `json:"image,omitempty"`

	// Version is the Redis version.
	// +optional
	Version string `json:"version,omitempty"`

	// RedisConfig is the merged redis.conf content.
	// +optional
	RedisConfig string `json:"redisConfig,omitempty"`

	// Resources is the resource requirements for the Redis pods.
	// +optional
	Resources *v1.ResourceRequirements `json:"resources,omitempty"`

	// Auth references the Secret containing Redis authentication credentials.
	// +optional
	Auth RedisAuth `json:"auth,omitempty"`

	// Labels are applied to all Kubernetes objects Robin manages for this config
	// (the Redis StatefulSet, Service, ConfigMap and PodDisruptionBudget, including
	// the pods). Internal labels required for correct operation always win on a key
	// collision; an object-level override fully replaces these labels for that object.
	// +optional
	Labels *map[string]string `json:"labels,omitempty"`

	// Annotations are applied to all Kubernetes objects Robin manages for this config
	// (the Redis StatefulSet, Service, ConfigMap and PodDisruptionBudget, including
	// the pods). Internal annotations required for correct operation always win on a
	// key collision; an object-level override fully replaces these for that object.
	// +optional
	Annotations *map[string]string `json:"annotations,omitempty"`

	// DeletePVC is the effective scale-down policy resolved by the Operator.
	// It also covers scale-to-zero and temporary nodes removed after an upgrade.
	// Final Redkey deletion is managed separately by the Operator.
	// +optional
	DeletePVC *bool `json:"deletePVC,omitempty"`

	// PurgeKeysOnRebalance specifies if keys should be purged on rebalance (ephemeral only).
	// +optional
	PurgeKeysOnRebalance *bool `json:"purgeKeysOnRebalance,omitempty"`

	// Override provides ability to override generated child resources.
	// +optional
	Override *RedkeyOverrideSpec `json:"override,omitempty"`

	// Pdb is the PodDisruptionBudget configuration.
	// +optional
	Pdb Pdb `json:"pdb,omitempty"`

	// Availability configures how the Redis pods help to keep the cluster available while they are restarted or
	// evicted.
	// +optional
	Availability *Availability `json:"availability,omitempty"`

	// RobinConfig provides Robin's operational settings overrides.
	// +optional
	RobinConfig *RobinConfig `json:"robinConfig,omitempty"`
}

// IsStandalone reports whether the config targets a standalone (single-node) deployment.
func (s RedkeyConfigSpec) IsStandalone() bool {
	return s.Mode == ModeStandalone
}

// RedkeyConfigStatus defines the observed state of RedkeyConfig.
// Written exclusively by Robin via the status subresource.
type RedkeyConfigStatus struct {
	// ConfigPhase is the configuration lifecycle phase: Pending, InProgress, Superseded, or Applied.
	ConfigPhase string `json:"configPhase,omitempty"`

	// Status is the cluster operational status reported by Robin.
	Status string `json:"status"`

	// Substatus provides detailed sub-status information.
	Substatus RedkeySubstatus `json:"substatus"`

	// Nodes is the per-node status map.
	Nodes map[string]*RedisNode `json:"nodes"`

	// Conditions represent the latest available observations.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastUpdatedAt is the last time the status was updated.
	LastUpdatedAt *metav1.Time `json:"lastUpdatedAt,omitempty"`

	// ObservedGeneration is the most recent generation observed.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// RedkeySubstatus defines detailed sub-status information.
type RedkeySubstatus struct {
	Status             string `json:"status"`
	UpgradingPartition int    `json:"upgradingPartition"`
}

// RedisNode defines a Redis node status.
type RedisNode struct {
	Role              string `json:"role,omitempty"`
	IP                string `json:"ip,omitempty"`
	ReplicationStatus string `json:"replicationStatus,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rkc
// +kubebuilder:printcolumn:name="Cluster",type="string",priority=0,JSONPath=".metadata.labels.redkey\\.inditex\\.dev/cluster",description="Parent Redkey"
// +kubebuilder:printcolumn:name="Sequence",type="integer",priority=0,JSONPath=".spec.sequence",description="Configuration sequence number"
// +kubebuilder:printcolumn:name="ConfigPhase",type="string",priority=0,JSONPath=".status.configPhase",description="Configuration lifecycle phase"
// +kubebuilder:printcolumn:name="Status",type="string",priority=0,JSONPath=".status.status",description="Cluster operational status"
// +kubebuilder:printcolumn:name="Substatus",type="string",priority=0,JSONPath=".status.substatus.status",description="The cluster substatus"
// +kubebuilder:printcolumn:name="Partition",type="string",priority=0,JSONPath=".status.substatus.upgradingPartition",description="Upgrading partition"

// RedkeyConfig is the Schema for the redkeyconfigs API.
// It represents a sequenced desired-state snapshot created by the Operator and consumed by Robin.
type RedkeyConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RedkeyConfigSpec   `json:"spec,omitempty"`
	Status RedkeyConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RedkeyConfigList contains a list of RedkeyConfig.
type RedkeyConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RedkeyConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RedkeyConfig{}, &RedkeyConfigList{})
}
