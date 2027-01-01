// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// clusterGenerationAnnotation is the annotation of a RedkeyConfig with the generation of the Redkey that it was created for.
const clusterGenerationAnnotation = "redkey.inditex.dev/cluster-generation"

// listConfigs returns all RedkeyConfigs for the cluster from the cache, sorted by sequence (ascending).
func (r *RedkeyReconciler) listConfigs(ctx context.Context, cluster *redisv1.Redkey) ([]redisv1.RedkeyConfig, error) {
	return listConfigsFrom(ctx, r.Client, cluster)
}

// listConfigsFrom returns all RedkeyConfigs for the cluster read through reader, sorted by sequence (ascending).
func listConfigsFrom(ctx context.Context, reader client.Reader, cluster *redisv1.Redkey) ([]redisv1.RedkeyConfig, error) {
	var configList redisv1.RedkeyConfigList
	if err := reader.List(ctx, &configList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{ClusterLabel: cluster.Name},
	); err != nil {
		return nil, err
	}

	items := configList.Items
	sort.Slice(items, func(i, j int) bool {
		return items[i].Spec.Sequence < items[j].Spec.Sequence
	})
	return items, nil
}

// needsNewConfig determines if a new RedkeyConfig should be created based on generation tracking.
func needsNewConfig(cluster *redisv1.Redkey, latestConfig *redisv1.RedkeyConfig) bool {
	// If a config exists and it was created for the current generation of the cluster, we don't need a new one.
	if latestConfig != nil {
		if genStr := latestConfig.Annotations[clusterGenerationAnnotation]; genStr != "" {
			if parsedGen, err := strconv.ParseInt(genStr, 10, 64); err == nil {
				if parsedGen >= cluster.Generation {
					return false
				}
			}
		}
	}
	// Fallback to cluster's observed generation
	return cluster.Status.ObservedGeneration < cluster.Generation
}

// desiredConfig returns the config that carries the desired generation of the cluster, or nil when none does yet. It is
// the one with the highest sequence, since configs are applied in order and that one ends the rollout, provided that its
// cluster-generation annotation is not below the generation. A config without a valid annotation, created by an earlier
// operator, carries it when the operator had observed the generation, as needsNewConfig assumes.
func desiredConfig(cluster *redisv1.Redkey, configs []redisv1.RedkeyConfig) *redisv1.RedkeyConfig {
	if len(configs) == 0 {
		return nil
	}
	highest := &configs[len(configs)-1]
	if genStr := highest.Annotations[clusterGenerationAnnotation]; genStr != "" {
		if parsedGen, err := strconv.ParseInt(genStr, 10, 64); err == nil {
			if parsedGen >= cluster.Generation {
				return highest
			}
			return nil
		}
	}
	if cluster.Status.ObservedGeneration >= cluster.Generation {
		return highest
	}
	return nil
}

// createNewConfig increments the sequence counter and creates a new RedkeyConfig.
func (r *RedkeyReconciler) createNewConfig(ctx context.Context, cluster *redisv1.Redkey, highestSeq *redisv1.RedkeyConfig) error {
	// Increment sequence counter
	seq := 1
	if highestSeq != nil {
		seq = highestSeq.Spec.Sequence + 1
	}

	// Build the RedkeyConfig
	config := &redisv1.RedkeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%d", cluster.Name, seq),
			Namespace: cluster.Namespace,
			Labels: mergeMeta(derefMap(cluster.Spec.Labels), nil, map[string]string{
				ClusterLabel: cluster.Name,
			}),
			Annotations: mergeMeta(derefMap(cluster.Spec.Annotations), nil, map[string]string{
				clusterGenerationAnnotation: strconv.FormatInt(cluster.Generation, 10),
			}),
		},
		Spec: redisv1.RedkeyConfigSpec{
			Sequence:             seq,
			SkipIfSuperseded:     cluster.Spec.SkipIfSuperseded,
			Mode:                 cluster.Spec.Mode,
			Primaries:            cluster.Spec.Primaries,
			ReplicasPerPrimary:   cluster.Spec.ReplicasPerPrimary,
			Ephemeral:            cluster.Spec.Ephemeral,
			Storage:              cluster.Spec.Storage,
			StorageClassName:     cluster.Spec.StorageClassName,
			Image:                cluster.Spec.Image,
			Version:              cluster.Spec.Version,
			RedisConfig:          cluster.Spec.Config,
			Resources:            cluster.Spec.Resources,
			Auth:                 cluster.Spec.Auth,
			Labels:               cluster.Spec.Labels,
			Annotations:          cluster.Spec.Annotations,
			DeletePVC:            new(cluster.Spec.ShouldDeletePVCOnScaleDown()),
			PurgeKeysOnRebalance: cluster.Spec.PurgeKeysOnRebalance,
			Override:             cluster.Spec.Override,
			Pdb:                  cluster.Spec.Pdb,
			Availability:         cluster.Spec.Availability,
		},
	}

	// Pass Robin config if present
	if cluster.Spec.Robin.Config != nil {
		config.Spec.RobinConfig = cluster.Spec.Robin.Config
	}

	// A config created while the Redkey asks for it is marked as forced; Robin decides what the mark allows.
	forced := cluster.Annotations[redisv1.ConfigForceApplyAnnotation] == redisv1.ConfigMarkValue
	if forced {
		config.Annotations[redisv1.ConfigForcedAnnotation] = redisv1.ConfigMarkValue
	}

	// Set ownerReference — enables cascading deletion and event-driven reconciliation
	if err := controllerutil.SetControllerReference(cluster, config, r.Scheme); err != nil {
		return err
	}

	log := logf.FromContext(ctx)

	if err := r.Create(ctx, config); err != nil {
		// AlreadyExists happens when a rapid follow-up reconcile runs before the informer
		// cache has observed a config we just created: listConfigs returns a stale (empty or
		// outdated) list, leading us to recompute the same sequence. The config is already
		// present, so treat this as a no-op rather than failing and backing off the reconcile.
		if errors.IsAlreadyExists(err) {
			log.V(1).Info("RedkeyConfig already exists, skipping creation (stale cache)", "config", config.Name)
			return nil
		}
		return err
	}

	// Count only genuinely new configs (the AlreadyExists stale-cache path above is a no-op).
	// The first config for a cluster is the baseline; every later one is a spec/generation change.
	reason := "generation_change"
	if highestSeq == nil {
		reason = "initial"
	}
	redkeyConfigCreations.WithLabelValues(reason).Inc()

	log.Info("Created new RedkeyConfig", "config", config.Name, "forced", forced)

	// One-shot: the annotation forces the config that it was created for and no other. It is not removed when the
	// config already existed (stale cache), because that config may not have been created for this annotation.
	if forced {
		if err := r.consumeConfigForceApply(ctx, cluster); err != nil {
			return fmt.Errorf("remove the %s annotation after creating the forced RedkeyConfig %s: %w",
				redisv1.ConfigForceApplyAnnotation, config.Name, err)
		}
	}
	return nil
}

// consumeConfigForceApply removes the force annotation from the Redkey once a RedkeyConfig carries the mark, so
// that it forces one config only. A merge patch is used, so that it needs no resourceVersion and cannot conflict
// with the changes of the user. The patch is sent with a copy and the response is discarded: cluster keeps the
// generation of the snapshot of this reconcile, which the status aggregation must not run ahead of.
func (r *RedkeyReconciler) consumeConfigForceApply(ctx context.Context, cluster *redisv1.Redkey) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{redisv1.ConfigForceApplyAnnotation: nil}},
	})
	if err != nil {
		return err
	}
	err = retry.OnError(retry.DefaultBackoff, func(err error) bool { return !errors.IsNotFound(err) }, func() error {
		return r.Patch(ctx, cluster.DeepCopy(), client.RawPatch(types.MergePatchType, body))
	})
	if err = client.IgnoreNotFound(err); err != nil {
		return err
	}
	delete(cluster.Annotations, redisv1.ConfigForceApplyAnnotation)
	return nil
}

// aggregateStatus reads the active config status and mirrors the aggregated result to Redkey status.
// If there is only one config, it is used directly. If there are multiple, the one currently being applied
// (InProgress) is used, since configs are processed sequentially and pending ones have not been started yet.
func (r *RedkeyReconciler) aggregateStatus(ctx context.Context, cluster *redisv1.Redkey, configs []redisv1.RedkeyConfig) error {
	return r.aggregateStatusWaiting(ctx, cluster, configs, "")
}

// aggregateStatusWaiting is aggregateStatus for a Redkey whose desired generation has no RedkeyConfig yet because of
// what waiting says (see previousRobin), or whose configs are all created when it is empty.
func (r *RedkeyReconciler) aggregateStatusWaiting(
	ctx context.Context, cluster *redisv1.Redkey, configs []redisv1.RedkeyConfig, waiting string,
) error {
	if len(configs) == 0 {
		return nil
	}

	// The active config says what the cluster is doing and how healthy it is; the config of the desired generation says
	// whether that generation has been rolled out. They differ while the config of a spec change has not been started.
	activeConfig := selectActiveConfig(configs)
	desired := desiredConfig(cluster, configs)

	// Capture the generation from the reconcile-start snapshot. ObservedGeneration must reflect
	// the generation whose config we have actually created/aggregated in this reconcile, not the
	// (possibly newer) generation re-fetched below: during rapid spec changes the live object may
	// already be several generations ahead, and claiming to have observed it would make
	// needsNewConfig skip creating the configs for those newer generations, stalling convergence
	// (e.g. superseding scale-ups stuck at an intermediate topology).
	observedGeneration := cluster.Generation

	// Retry on conflict: the cluster object we were handed was fetched at the start of the
	// reconcile, but owned-resource events and rapid resyncs can mutate it concurrently. Without
	// a refresh-and-retry, every conflicting Status().Update fails the whole reconcile and backs
	// off, which under CI churn can stall convergence (cluster stuck in Configuring/Initializing).
	var lastStatus, lastPhase string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var latest redisv1.Redkey
		if err := r.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, &latest); err != nil {
			return err
		}

		now := metav1.Now()
		latest.Status.Replicas = latest.Spec.Primaries
		latest.Status.Status = activeConfig.Status.Status
		latest.Status.Substatus = activeConfig.Status.Substatus
		latest.Status.Nodes = emptyNodesIfNil(activeConfig.Status.Nodes)
		latest.Status.Conditions = aggregateConditions(latest.Status.Conditions, activeConfig, desired, observedGeneration)
		if waiting != "" {
			setWaitingConditions(&latest.Status.Conditions, waiting, observedGeneration)
		}
		latest.Status.Phase = computePhaseFromConditions(latest.Status.Conditions)
		latest.Status.LastUpdatedAt = &now
		// A generation that waits for its config is not observed yet: needsNewConfig would take it for one that has it.
		if waiting == "" {
			latest.Status.ObservedGeneration = observedGeneration
		}

		// Continuously track the last applied, non-zero topology for storage (non-ephemeral)
		// clusters. This is deliberately updated on EVERY successful reconcile while the cluster is
		// Applied at primaries>0 — NOT only at scale-to-zero — and is NEVER cleared. Recording it here,
		// during steady state, guarantees the value is already persisted BEFORE any scale-to-zero,
		// which is exactly what makes the root-level "scale-up-from-zero must match the previous
		// topology" CEL rule RACE-FREE. Do NOT move this to a scale-down-only path and do NOT add
		// clearing logic: either would reintroduce the admission-vs-reconcile race and allow
		// inconsistent PVC remounts. Only Applied configs are used so in-progress scale targets are
		// not captured until they have actually converged.
		if !latest.Spec.Ephemeral &&
			activeConfig.Status.ConfigPhase == redisv1.ConfigPhaseApplied &&
			activeConfig.Spec.Primaries > 0 {
			latest.Status.LastAppliedPrimaries = activeConfig.Spec.Primaries
			latest.Status.LastAppliedReplicasPerPrimary = activeConfig.Spec.ReplicasPerPrimary
		}

		lastStatus, lastPhase = latest.Status.Status, latest.Status.Phase
		if err := r.Status().Update(ctx, &latest); err != nil {
			return err
		}
		// Keep the caller's copy in sync with what we persisted.
		latest.Status.DeepCopyInto(&cluster.Status)
		return nil
	})
	if err != nil {
		return err
	}
	log := logf.FromContext(ctx)
	log.Info("Updated Redkey status from config", "config", activeConfig.Name, "status", lastStatus, "phase", lastPhase)
	return nil
}

// selectActiveConfig returns the config that should be used to aggregate the cluster status.
// If there is only one config, it is returned directly. If there are multiple, the InProgress
// config is returned (Robin processes configs sequentially). If no InProgress config exists,
// the first config (the current Applied baseline) is used as fallback.
func selectActiveConfig(configs []redisv1.RedkeyConfig) *redisv1.RedkeyConfig {
	if len(configs) == 1 {
		return &configs[0]
	}
	for i := range configs {
		if configs[i].Status.ConfigPhase == redisv1.ConfigPhaseInProgress {
			return &configs[i]
		}
	}
	return &configs[0]
}

// Lifecycle condition types and the reasons the operator writes on them. The same reason is also
// used on the health conditions when the operator, not Robin, decides their value.
const (
	conditionReady         = "Ready"
	conditionConfigPending = "ConfigPending"
	conditionError         = "Error"

	// reasonStatusAggregated: lifecycle mirrored from the active RedkeyConfig.
	reasonStatusAggregated = "StatusAggregated"
	// reasonScaledToZero: scale to zero completed; no Redis or Robin objects remain.
	reasonScaledToZero = "ScaledToZero"
	// reasonScalingFromZero: a scale-up from zero was observed but not yet aggregated from a config.
	reasonScalingFromZero = "ScalingFromZero"
	// reasonConfigNotCreated: no RedkeyConfig carries the desired generation yet.
	reasonConfigNotCreated = "ConfigNotCreated"
	// reasonWaitingForRobin: no RedkeyConfig carries the desired generation because a previous Robin is still running.
	reasonWaitingForRobin = "WaitingForRobin"
	// reasonConfigNotApplied: the RedkeyConfig that carries the desired generation has not been started.
	reasonConfigNotApplied = "ConfigNotApplied"
	// reasonReconciling: health is unknown because no settled health report is available.
	reasonReconciling = "Reconciling"
	// reasonIdle: no configuration is being applied, so there is nothing that can fail to progress.
	reasonIdle = "Idle"
)

const scaledToZeroHealthMessage = "Data-plane health checks are not applicable while the Redkey is scaled to zero"

func setCondition(conditions *[]metav1.Condition, condType string, status metav1.ConditionStatus, reason string, generation int64) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		ObservedGeneration: generation,
	})
}

// setHealthConditionsUnknown marks every health condition as Unknown with the given reason, and removes NodePlacement:
// there are no pods to place.
func setHealthConditionsUnknown(conditions *[]metav1.Condition, reason, message string, generation int64) {
	meta.RemoveStatusCondition(conditions, redisv1.ConditionNodePlacement)
	for _, condType := range healthConditionTypes {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:               condType,
			Status:             metav1.ConditionUnknown,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: generation,
		})
	}
}

// aggregateConditions builds the conditions of the Redkey. activeConfig is the config that the cluster is running (it
// gives the health and Progressing conditions); desiredConfig is the one that carries the desired generation, or nil
// when none does (it gives Ready and ConfigPending).
func aggregateConditions(
	existingConditions []metav1.Condition, activeConfig, desiredConfig *redisv1.RedkeyConfig, generation int64,
) []metav1.Condition {
	conditions := append([]metav1.Condition(nil), existingConditions...)

	setLifecycleConditions(&conditions, activeConfig, desiredConfig, generation)
	aggregateHealthConditions(&conditions, activeConfig, generation)
	aggregateProgressingCondition(&conditions, activeConfig, generation)

	return conditions
}

// setLifecycleConditions sets Ready, ConfigPending and Error. Ready and ConfigPending follow the config of the desired
// generation, so that a config that has not been started does not inherit the Ready of the one applied before it
// (a pending config is not the active one: Robin has not started it). Error keeps following the config that the
// cluster runs: a failed one stays visible until another is applied.
func setLifecycleConditions(conditions *[]metav1.Condition, active, desired *redisv1.RedkeyConfig, generation int64) {
	var reason, message string
	switch {
	case desired == nil:
		reason = reasonConfigNotCreated
		message = fmt.Sprintf("No RedkeyConfig carries generation %d yet", generation)
	case desired != active && !isTerminalConfigPhase(desired.Status.ConfigPhase):
		reason = reasonConfigNotApplied
		message = fmt.Sprintf("RedkeyConfig %s carries generation %d and has not been applied yet", desired.Name, generation)
	default:
		setCondition(conditions, conditionReady, conditionStatus(isConfigReady(desired)), reasonStatusAggregated, generation)
		setCondition(conditions, conditionConfigPending, conditionStatus(!isTerminalConfigPhase(desired.Status.ConfigPhase)), reasonStatusAggregated, generation)
		setCondition(conditions, conditionError, conditionStatus(hasConfigError(desired)), reasonStatusAggregated, generation)
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type: conditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: generation,
	})
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type: conditionConfigPending, Status: metav1.ConditionTrue, Reason: reason, Message: message, ObservedGeneration: generation,
	})
	setCondition(conditions, conditionError, conditionStatus(hasConfigError(active)), reasonStatusAggregated, generation)
}

// setWaitingConditions says why no RedkeyConfig carries the desired generation yet.
func setWaitingConditions(conditions *[]metav1.Condition, waiting string, generation int64) {
	message := fmt.Sprintf("The RedkeyConfig of generation %d is not created yet: %s", generation, waiting)
	for condType, status := range map[string]metav1.ConditionStatus{
		conditionReady: metav1.ConditionFalse, conditionConfigPending: metav1.ConditionTrue,
	} {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type: condType, Status: status, Reason: reasonWaitingForRobin, Message: message, ObservedGeneration: generation,
		})
	}
}

// aggregateProgressingCondition mirrors Robin's Progressing condition from the config that is being applied onto the
// cluster. It cannot follow the rule of the health conditions, which are mirrored only once the config is applied and
// are Unknown while it is not: Progressing matters exactly while the config is not settled, when Robin says whether
// it moves or has made no progress for a while (redkey-robin#42). A config that is not in progress has nothing that
// can be stuck (Pending has not started and Applied and Superseded are over), so the condition is True with reason
// Idle; an operation that Robin has not reported on (an older Robin, or one that has just started it) is Unknown.
func aggregateProgressingCondition(conditions *[]metav1.Condition, activeConfig *redisv1.RedkeyConfig, generation int64) {
	cond := metav1.Condition{
		Type:               redisv1.ConditionProgressing,
		Status:             metav1.ConditionTrue,
		Reason:             reasonIdle,
		Message:            "No configuration is being applied",
		ObservedGeneration: generation,
	}
	if activeConfig.Status.ConfigPhase == redisv1.ConfigPhaseInProgress {
		if src := meta.FindStatusCondition(activeConfig.Status.Conditions, redisv1.ConditionProgressing); src != nil {
			cond.Status, cond.Reason, cond.Message = src.Status, src.Reason, src.Message
		} else {
			cond.Status, cond.Reason, cond.Message = metav1.ConditionUnknown, reasonReconciling, ""
		}
	}
	meta.SetStatusCondition(conditions, cond)
}

// healthConditionTypes are the live data-plane health conditions Robin writes on the config from the
// cluster health report. They are mirrored onto the Redkey independently of Ready/Phase: a
// cluster can be Ready (config applied) while the health-reconciler is still healing or rebalancing.
var healthConditionTypes = []string{
	redisv1.ConditionHealthy,
	redisv1.ConditionMembershipHealthy,
	redisv1.ConditionSlotsCovered,
	redisv1.ConditionSlotsBalanced,
	redisv1.ConditionReplicasBalanced,
	redisv1.ConditionReplicasLinked,
	redisv1.ConditionClusterCheckPassing,
}

// aggregateHealthConditions mirrors Robin's health conditions from the active config onto the
// cluster. Robin only refreshes them while the cluster is applied and Ready, so while an operation
// is in progress (or no report exists yet) the last values are stale — in that case they are
// reported as Unknown/Reconciling instead of a potentially misleading True/False.
func aggregateHealthConditions(conditions *[]metav1.Condition, activeConfig *redisv1.RedkeyConfig, generation int64) {
	settled := isTerminalConfigPhase(activeConfig.Status.ConfigPhase) &&
		activeConfig.Status.Status == redisv1.ClusterStatusReady

	for _, condType := range healthConditionTypes {
		if settled {
			if src := meta.FindStatusCondition(activeConfig.Status.Conditions, condType); src != nil {
				meta.SetStatusCondition(conditions, metav1.Condition{
					Type:               condType,
					Status:             src.Status,
					Reason:             src.Reason,
					Message:            src.Message,
					ObservedGeneration: generation,
				})
				continue
			}
		}
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:               condType,
			Status:             metav1.ConditionUnknown,
			Reason:             reasonReconciling,
			ObservedGeneration: generation,
		})
	}
	aggregateNodePlacementCondition(conditions, activeConfig, settled, generation)
}

// aggregateNodePlacementCondition mirrors NodePlacement like a health condition, but only while Robin writes it: a
// cluster without replicas, or whose Robin does not report it, has none. It is Unknown while the cluster is not settled
// only if the Redkey already had it.
func aggregateNodePlacementCondition(
	conditions *[]metav1.Condition, activeConfig *redisv1.RedkeyConfig, settled bool, generation int64,
) {
	src := meta.FindStatusCondition(activeConfig.Status.Conditions, redisv1.ConditionNodePlacement)
	switch {
	case settled && src != nil:
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:               redisv1.ConditionNodePlacement,
			Status:             src.Status,
			Reason:             src.Reason,
			Message:            src.Message,
			ObservedGeneration: generation,
		})
	case settled:
		meta.RemoveStatusCondition(conditions, redisv1.ConditionNodePlacement)
	case meta.FindStatusCondition(*conditions, redisv1.ConditionNodePlacement) != nil:
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:               redisv1.ConditionNodePlacement,
			Status:             metav1.ConditionUnknown,
			Reason:             reasonReconciling,
			ObservedGeneration: generation,
		})
	}
}

func computePhaseFromConditions(conditions []metav1.Condition) string {
	errorCond := meta.FindStatusCondition(conditions, conditionError)
	if errorCond != nil && errorCond.Status == metav1.ConditionTrue {
		return redisv1.PhaseError
	}

	readyCond := meta.FindStatusCondition(conditions, conditionReady)
	if readyCond != nil && readyCond.Status == metav1.ConditionTrue {
		return redisv1.PhaseReady
	}

	return redisv1.PhaseConfiguring
}

func isTerminalConfigPhase(phase string) bool {
	return phase == redisv1.ConfigPhaseApplied || phase == redisv1.ConfigPhaseSuperseded
}

func emptyNodesIfNil(nodes map[string]*redisv1.RedisNode) map[string]*redisv1.RedisNode {
	if nodes == nil {
		return map[string]*redisv1.RedisNode{}
	}

	return nodes
}

func isConfigReady(config *redisv1.RedkeyConfig) bool {
	return config != nil && isTerminalConfigPhase(config.Status.ConfigPhase) && config.Status.Status != redisv1.ClusterPhaseError
}

func hasConfigError(config *redisv1.RedkeyConfig) bool {
	return config != nil && isTerminalConfigPhase(config.Status.ConfigPhase) && config.Status.Status == redisv1.ClusterPhaseError
}

// cleanupSupersededConfigs deletes every config older than the last Applied config.
// It returns the last Applied config and any newer configs unchanged.
func (r *RedkeyReconciler) cleanupSupersededConfigs(ctx context.Context, configs []redisv1.RedkeyConfig) ([]redisv1.RedkeyConfig, error) {
	if len(configs) <= 1 {
		return configs, nil
	}

	lastApplied := -1
	for i := len(configs) - 1; i >= 0; i-- {
		if configs[i].Status.ConfigPhase == redisv1.ConfigPhaseApplied {
			lastApplied = i
			break
		}
	}

	if lastApplied <= 0 {
		return configs, nil
	}

	for i := 0; i < lastApplied; i++ {
		if err := r.deleteHistoryConfig(ctx, &configs[i]); err != nil {
			return configs[i:], err
		}
	}

	return configs[lastApplied:], nil
}

// maxConfigHistory is the most RedkeyConfigs that the operator keeps for a Redkey. It mirrors the default
// RevisionHistoryLimit of Kubernetes. Configs that Robin has not finished (Pending, InProgress) and the last Applied one
// are never deleted for it, so a cluster can hold more while it has that many to apply.
const maxConfigHistory = 10

// configsOverHistoryCap returns the indexes of the configs to delete so that no more than limit are kept, oldest first.
// configs must be sorted by sequence ascending. The ones that are never deleted are the last one (the config of the
// desired generation, which the status and the next config are built from), the last Applied (the baseline that Robin
// compares each config with and that carries the marks that outlive it), and every one that Robin has not finished:
// it applies the first config that is Pending or InProgress, one after another, and deleting the one that it is applying
// would abandon an operation half way (the upgrade record of a Rolling N+1 upgrade belongs to its config). Only the
// terminal ones, Superseded and the Applied ones that an Applied one followed, are history.
func configsOverHistoryCap(configs []redisv1.RedkeyConfig, limit int) []int {
	excess := len(configs) - limit
	if excess <= 0 {
		return nil
	}
	lastApplied := -1
	for i := len(configs) - 1; i >= 0; i-- {
		if configs[i].Status.ConfigPhase == redisv1.ConfigPhaseApplied {
			lastApplied = i
			break
		}
	}
	var over []int
	for i := 0; i < len(configs)-1 && len(over) < excess; i++ {
		if i != lastApplied && isTerminalConfigPhase(configs[i].Status.ConfigPhase) {
			over = append(over, i)
		}
	}
	return over
}

// capConfigHistory deletes the oldest history configs of the cluster until no more than maxConfigHistory are left (see
// configsOverHistoryCap). It bounds what cleanupSupersededConfigs does not: that one is anchored at the last Applied
// config, so a cluster that never reaches one, or that supersedes configs after it, kept every one of them.
func (r *RedkeyReconciler) capConfigHistory(ctx context.Context, configs []redisv1.RedkeyConfig) ([]redisv1.RedkeyConfig, error) {
	over := configsOverHistoryCap(configs, maxConfigHistory)
	if len(over) == 0 {
		if len(configs) > maxConfigHistory {
			logf.FromContext(ctx).V(1).Info("The RedkeyConfig history is over its cap, but what is left has not been applied",
				"configs", len(configs), "cap", maxConfigHistory)
		}
		return configs, nil
	}
	deleted := make(map[int]bool, len(over))
	for _, i := range over {
		if err := r.deleteHistoryConfig(ctx, &configs[i]); err != nil {
			return configs, err
		}
		deleted[i] = true
	}
	kept := make([]redisv1.RedkeyConfig, 0, len(configs)-len(deleted))
	for i := range configs {
		if !deleted[i] {
			kept = append(kept, configs[i])
		}
	}
	return kept, nil
}

// deleteHistoryConfig deletes a config of the history. One that is already gone (a concurrent reconcile deleted it) is
// not an error and is not counted twice.
func (r *RedkeyReconciler) deleteHistoryConfig(ctx context.Context, config *redisv1.RedkeyConfig) error {
	if err := r.Delete(ctx, config); err != nil {
		return client.IgnoreNotFound(err)
	}
	redkeyCleanupDeletedConfigs.Inc()
	logf.FromContext(ctx).Info("Deleted superseded RedkeyConfig", "config", config.Name, "configPhase", config.Status.ConfigPhase)
	return nil
}

func conditionStatus(b bool) metav1.ConditionStatus {
	if b {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}
