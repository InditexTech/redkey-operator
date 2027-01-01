<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Upgrade (Rolling Config)

This document describes the Redis image/configuration upgrade mechanism implemented by Robin (the sidecar controller). The upgrade process handles all four topologies (ephemeral/persistent, with/without replicas).

## Scope and Limitations

> **IMPORTANT**: This upgrade mechanism assumes **compatible images** (same major version or known-compatible minor/patch upgrades). For major version upgrades with breaking changes (e.g., Redis 7 → Redis 8 with incompatible RDB format), use the **side-by-side migration strategy** (create a destination cluster and migrate data externally).

The mechanism triggers when a new `RedkeyConfig` changes any field that alters the
Redis pod template while the cluster is in `Ready` status. This includes not only the
`image`, `version`, and `redisConfig` fields, but also `resources`, `labels`,
`annotations`, `storage` and `override.statefulSet`. Any of these changes recycles the pods
through the same zero-downtime Rolling N+1 (or Fast Upgrade) flow described below. Pure
scaling changes (`primaries`/`replicasPerPrimary`) are handled by [scaling](scaling.md)
instead, and Robin-only configuration changes are hot-reloaded without recycling pods.

Changes to `spec.override.service` and `spec.pdb` do not belong to the pod template, so
they never start an upgrade: Robin applies them to the headless Service and the
PodDisruptionBudget in place, with no pod recycled. When they come together with a change
that needs an upgrade, the upgrade applies them.

**Auth changes** (`spec.auth`) are also applied in-place via hot-reload (`CONFIG SET
requirepass` + `CONFIG SET masterauth`) — no pod recycling, no rolling upgrade. If an auth
change is combined with an image/configuration upgrade, auth is applied via CONFIG SET
**before** the upgrade begins, ensuring all nodes share the same `masterauth` throughout
the process. For details, see [Authentication](authentication.md).

## Upgrade Strategies

Robin selects the upgrade strategy based on the cluster configuration:

| Strategy | Condition | Data Loss | Downtime |
|----------|-----------|-----------|----------|
| **Fast Upgrade** | `ephemeral = true` AND `replicasPerPrimary = 0` AND `purgeKeysOnRebalance = true` | Yes (full) | Brief (pods restart) |
| **Rolling N+1** | All other configurations | No | None (zero-downtime) |

### Fast Upgrade

Used only for ephemeral clusters without replicas where data loss is acceptable (caches, test environments). All three conditions must be met: `ephemeral = true`, `replicasPerPrimary = 0`, and `purgeKeysOnRebalance = true`. Clusters with replicas always use the Rolling N+1 strategy to guarantee zero service disruption.

**Substatus flow:**
```
(default) → FastUpgrading → FormingCluster → Ready
```

> The final `FormingCluster` substatus of a fast upgrade corresponds to the internal
> `EndingFastUpgrade` step, which reuses the same `FormingCluster` string as fast scaling.
> The high-level `Status` field (`Upgrading`) disambiguates it from a scaling operation.

**Steps:**
1. Update ConfigMap with new `redis.conf`
2. Update StatefulSet template (new image, config checksum annotation)
3. Delete all pods — StatefulSet recreates them with the new template
4. Wait for all pods to be Ready
5. Form a fresh cluster (CLUSTER ADDSLOTS + CLUSTER REPLICATE)
6. Set status to Ready, mark config as Applied

### Rolling N+1 Upgrade

Used for production clusters where data must be preserved. It upgrades one **shard** (a primary
that owns slots plus its replicas) at a time, **without migrating slots**: pods that already run
the new template replicate the shard's primary and take it over with a coordinated failover, the
procedure Redis documents for upgrading a Redis Cluster. Clusters without replicas use the same
mechanism; the shard just gets a temporary replica during its step.

**Substatus flow:**
```
(default) → AddingExtraNode → [SyncingReplicas → FailingOver → RollingUpdate] × primaries → ReleasingExtraNodes → RemovingExtraNode → Ready
```

**Steps:**

1. **Start**: If auth changed, apply `CONFIG SET requirepass` + `CONFIG SET masterauth` to all
   running nodes. Update the ConfigMap and the StatefulSet template (using the **OnDelete** update
   strategy — no pod is recreated automatically) and scale the StatefulSet up by `1 +
   replicasPerPrimary` **extra pods**, which get the new template.
2. **AddingExtraNode**: Wait for the extra pods to be Ready, **reset stale extra pods** (see
   [Retained PVCs of the extra nodes](#retained-pvcs-of-the-extra-nodes)) and meet them into the
   cluster as empty primaries. They are the **reserve** that receives the first shard.
3. For each shard, the one whose lowest ordinal is highest first (primaries `P-1 .. 0` on a
   cluster that has never failed over), Robin records the step (see [Resuming an
   upgrade](#resuming-an-upgrade)) and:
   - **SyncingReplicas**: attaches every reserve pod as a replica of the shard's current primary
     (`CLUSTER REPLICATE`) and waits until all of them finished their full synchronization. The
     shard keeps its own replicas meanwhile, so it never has less protection than before.
   - **FailingOver**: runs a coordinated `CLUSTER FAILOVER` on the reserve pod with the lowest
     ordinal. Redis pauses the primary's clients, waits until the reserve pod has processed the
     whole replication stream and only then promotes it, so no acknowledged write is lost. Robin
     then waits until the new primary has `replicasPerPrimary` synced replicas among the reserve.
   - **RollingUpdate**: the shard's previous pods hold no data of their own any more. Pods still
     running the previous template are deleted (persistent pods are reset to a pristine empty
     primary first, so they do not reload stale keys) and recreated with the new template; pods
     already on the new template (for instance recreated by a node drain) are reset in place.
     Once they are back as empty primaries they become the reserve of the next shard.
4. **ReleasingExtraNodes**: when no shard runs the previous template, the shard served by the
   extra pods is handed over the same way to the last reserve. The extra pods are not reset: they
   stay surplus replicas until the scale-down deletes them, because a reset pod is an empty primary
   that knows no other node and, while it is still an endpoint of the Service, a client that
   refreshes its slot map from it fails a request with `CLUSTERDOWN Hash slot not served`
   (InditexTech/redkey-robin#154).
5. **RemovingExtraNode**: Check that no extra pod serves slots, restore the **RollingUpdate**
   strategy with partition=0 and scale the StatefulSet back to its original size. Wait for the
   extra pods to terminate, heal the membership, run `CLUSTER CHECK` and ensure every primary has
   `replicasPerPrimary` replicas (by role, not by ordinal). Set status to Ready and delete the
   upgrade record.

Every shard is handed over once, plus the shard on the extra pods at the end: `primaries + 1`
coordinated failovers, each preceded by `1 + replicasPerPrimary` full synchronizations of the
shard. The slot ranges of the shards do not change.

**Client impact.** Each failover pauses writes on its shard until the promoted pod has caught up
(bounded by the manual failover timeout, a few seconds at most) and moves the shard's slots to
another pod: cluster-aware clients get `MOVED` redirections and refresh their slot map. There are
no `ASK` or `TRYAGAIN` redirections, since no slot is migrated.

### Roles and StatefulSet ordinals

The upgrade does not assume which ordinal holds which role. Failovers (for instance a node drain
that evicts a primary), scale-ups (a new primary lands on a high ordinal) and pods recreated during
the upgrade all change which pod serves each shard; Robin reads the roles from the live topology
on every step. Ordinals only identify pods and decide the order of the walk. Robin does not
restore a canonical layout either before or after the upgrade: the primary of each shard ends on
the lowest ordinal of the group of pods that received it.

**Robin 0.2.2 and earlier** chose the node to drain, its replicas and the reshard destination by
ordinal. An upgrade after a failover, or after scaling up primaries with replicas, recycled pods
that held a shard's data and stalled
([redkey-robin#92](https://github.com/InditexTech/redkey-robin/issues/92)). With those versions,
before changing the Redkey check the role of every primary ordinal and run a coordinated failover
on any that reports `slave`:

```bash
# For each primary ordinal p in 0..primaries-1
kubectl exec -n <namespace> <cluster>-<p> -c redis -- redis-cli role | head -1
# If it prints "slave", promote it back and check that it prints "master"
kubectl exec -n <namespace> <cluster>-<p> -c redis -- redis-cli cluster failover
```

This works when the pod replicates one of its own replica ordinals, which is the case after a
single failover. Add `-a <password>` to `redis-cli` on clusters with authentication. A cluster
whose primaries were scaled up with replicas cannot be fixed this way: upgrade Robin first.

### Resuming an upgrade

Robin records each step in the ConfigMap `<cluster>-upgrade-state` (owned by the `Redkey`) before
acting on it: the configuration being applied, the phase, the step and the **ordinals** of the
pods the shard moves from and to. On every reconcile Robin re-reads the live topology and finds,
within those pods, which one serves the shard and which ones replicate it. Every action is
idempotent, so the upgrade resumes the same step when Robin restarts, when a pod is recreated, or
when a failover happens in the middle:

| If… | Robin… |
|---|---|
| Robin restarts during a synchronization | waits for the synchronization, which goes on inside Redis, and continues. |
| Robin restarts after the failover | finds the shard already on the reserve and continues. |
| The shard's primary is deleted during the synchronization | waits for Redis to promote a synced replica (a pod that has not finished its first synchronization cannot be promoted), re-attaches the reserve to it and continues. |
| The promoted pod is deleted right after the failover | lets Redis hand the shard back to a synced replica, possibly one of the previous pods, and repeats the failover. |
| A reserve pod is recreated during the synchronization | attaches it again. |
| A pod of a shard not reached yet is recreated | attaches it back as a replica of its shard before the shard's step. |
| Robin restarts while recycling | recycles only the pods that still run the previous template. |

The record is deleted when the upgrade finishes; do not delete it by hand during an upgrade. A
record that belongs to another configuration is discarded. Without a record, Robin starts a new
step from the live topology, unless a shard has more replicas than `replicasPerPrimary` (a
transfer was interrupted): then it stops and logs why instead of guessing.

**Do not change `robin.image` while an upgrade is in progress.** This Robin version does not
resume an upgrade started by Robin 0.2.x (substatus `DrainingNode`, `MovingLastSlots`, or
`RollingUpdate` without an upgrade record): it stops without touching the cluster and logs that
the previous Robin image must finish it first.

**`robin.image` and the Redis image can change in the same update**, with any other field: the Operator replaces Robin
first and gives the change to the new one. If the new Robin does not start, for instance because its image does not
exist, the change waits and the cluster keeps running with the previous Robin. The `ConfigPending` condition says so
(reason `WaitingForRobin`), and correcting `robin.image` ends the wait.

## An upgrade that cannot start

Robin applies the `RedkeyConfig`s one at a time, and a configuration that is `InProgress` holds back the ones behind it,
the one that corrects it included. An upgrade to an image that cannot be pulled never completes: the extra pods of the
Rolling N+1 never become Ready, the `Redkey` stays in `Upgrading` (`AddingExtraNode`), and the
[`Progressing` condition](../redkey-cluster-status.md#progressing-condition) turns `False` with the reason `NoProgress` after one
hour (the default, see [`noProgressThresholdSeconds`](dynamic-configuration.md#which-settings-are-hot-reloadable)). Robin never abandons an operation because it takes long: there is no timeout that fits a large upgrade and a typo in
an image tag. The owner of the cluster, who knows that the operation is stuck, can ask for the next change to be
**forced** with the annotation `redkey.inditex.dev/config-force-apply: "true"` on the `Redkey`, in the same update as the
correction (see [An upgrade does not start](troubleshooting.md#an-upgrade-does-not-start-upgrading-for-ever) for the commands and
[Forced configurations](../architecture.md#forced-configurations) for the annotations).

Robin replaces the configuration in progress with the forced one **only when abandoning it is safe**:

| State of the upgrade in progress | The forced configuration |
|---|---|
| A Rolling N+1 that is still adding its extra pods (substatus empty or `AddingExtraNode`), whose extra pods are not all Ready, with no step recorded and the topology (`primaries`, `replicasPerPrimary`) of the last applied configuration | **Replaces it.** Robin undoes the upgrade and applies the forced configuration |
| The upgrade has started to move shards (`SyncingReplicas`, `FailingOver`, `RollingUpdate`, `ReleasingExtraNodes`, `RemovingExtraNode`) | **Waits** for the upgrade to finish |
| The extra pods are all Ready (they may already be part of the cluster), a step is recorded in `<cluster>-upgrade-state`, or the topology differs from the applied configuration | **Waits** |
| A fast upgrade (ephemeral, no replicas, `purgeKeysOnRebalance: true`), a scale-up or a scale-down, or there is no applied configuration to go back to | **Waits** |

The first row is safe because Robin meets the extra pods into the cluster only once every one of them is Ready: while one is
not, nothing has changed in the cluster itself, only the ConfigMap, the pod template, the Service and the size of the
StatefulSet. To undo it, Robin puts the ConfigMap, the pod template, the Service and the PodDisruptionBudget back as the last
applied configuration left them, scales the StatefulSet back to its size (which removes the extra pods) and deletes the
upgrade record. Every step is idempotent and runs **before** the configurations are marked `Superseded`, so a failure in the
middle is retried from the start. The configuration in progress and the ones that have not started between it and the forced
one are `Superseded` (each `RedkeyConfig` is a complete snapshot of the desired state), and the forced one is applied the
usual way: the same image as the last applied configuration is applied at once, and another image starts a new upgrade.

The pods that serve are not touched. A forced configuration that waits is applied when the one in progress finishes. Robin
logs why it waits every time the reason changes (`The forced configuration cannot replace the one that is in progress`), and
the message of `Progressing`, once the threshold has passed, says it too. The mark is one-shot: the operator removes the
annotation from the `Redkey` when it creates the configuration, so it forces that change and no other, and it is
meant for an imperative `kubectl patch` on a stuck cluster, not for a manifest that a GitOps tool or `helm upgrade` applies
again (it would force every change).

Scaling to zero has its own escape and needs no mark: a pending scale to zero replaces a configuration in progress that
cannot complete, when scaling down discards the data anyway (an ephemeral cluster, or `deletePVC: true`), see
[Scaling](scaling.md#scale-to-zero).

## Data safety and HA guarantees

- **Synced before relied upon** — a reserve pod takes part in a failover only once it reports
  `master_link_status:up` and no synchronization in progress, and the previous pods of a shard
  are recycled only once the new primary has `replicasPerPrimary` synced replicas.
- **Coordinated failovers only** — planned transfers never use `FORCE` nor `TAKEOVER`. When Robin
  has to promote a replica of a dead primary (membership healing), it only considers replicas that
  finished their full synchronization and picks the one with the highest replication offset.
- **Never destroy a node that serves slots** — right before resetting or deleting a pod, Robin
  re-reads its own view and refuses if it owns slots, and before scaling down it checks that no
  extra pod serves slots.
- **Flush + persist on persistent clusters** — a pod is reset to a pristine empty primary before
  it is deleted: `FLUSHALL` (if it is still a primary), `CLUSTER RESET HARD` (new node ID, no
  slots, no known peers, rewritten `nodes.conf`), a second `FLUSHALL` (resetting a replica empties
  its dataset in memory only, so this is what records the empty dataset in the AOF) and a
  synchronous `SAVE`. Without it the restarted pod would reload stale keys and claim their slots.
  Ephemeral clusters skip it since they have no persistent volumes.
- **Remaining risk** — writes acknowledged by a primary that dies abruptly (OOM kill, node
  failure) before replicating them are lost, as in any Redis deployment; the transfer itself adds
  no such window for the data the shard already holds. An OOM-killed reserve pod stops the step:
  Robin logs that the new template may lack memory for the shard.

## Retained PVCs of the extra nodes

With both `deletePVC: false` and `deletePVCOnScaleDown: false` (the defaults), the PVCs
of the extra ordinals are retained when the
StatefulSet is scaled back down at the end of an upgrade, and the next upgrade re-creates the
extra pods on those same volumes. The extra pods can keep a cluster identity in `nodes.conf` (for
instance a replica of a regular pod if a previous upgrade was interrupted). Integrated as is, a
remounted extra pod would rejoin with that identity instead of as the empty primary the upgrade
needs.

Robin guarantees a clean slate for the extra nodes when it brings them in:

- **ScalingUp** (the guarantee): before meeting the extra pods, Robin inspects each one. A pod
  that is not a cluster member and is not pristine (it knows other nodes, is a replica, owns
  slots or holds keys) is reset to a pristine empty master and its old ID is forgotten
  cluster-wide. If the extra primary needs a reset, the extra replicas are reset too. An extra
  primary that is already a member but is a replica (a cluster stuck by a Robin version without
  this safeguard) is reset as well, so such clusters recover automatically.

The extra pods are not reset at the end of the upgrade (InditexTech/redkey-robin#154), so a
retained PVC keeps the identity and the keys of its extra pod until the next upgrade, or a
scale-up that re-creates the ordinal, resets it before meeting it. After the scale-down the
remaining pods forget the entries of the extra pods.

Pods that are cluster members are never reset, which keeps this step idempotent across reconcile
retries. The same safeguard applies to a regular [scale-up](scaling.md) that re-creates ordinals
whose PVCs were retained by an earlier scale-down.

## Config Checksum

A SHA-256 checksum of `image + version + redisConfig` is stored as an annotation on the pod template:

```
redkey.inditex.dev/config-checksum: <16-char hex>
```

This ensures Kubernetes detects a template change even when only the Redis configuration (not the image) changes.

## Detecting which pods still need recycling

Within the Rolling N+1 flow, Robin must decide, per pod, whether it has already been
recreated with the new template or is still running the old one. Instead of comparing
container images (which misses changes to `resources`, `labels`, `annotations`, or
`redisConfig`), Robin compares the pod's `controller-revision-hash` label against the
StatefulSet's `status.updateRevision`:

- If the pod's revision **differs** from the StatefulSet's update revision, the pod still
  runs the old template and must be recycled.
- If they **match**, the pod is not deleted again: if it holds state it is reset in place.

Because the `controller-revision-hash` is computed by Kubernetes from the **entire** pod
template, this covers every template-affecting field — not just the image — and is robust
to reconcile retries and restarts.

## Observability

During upgrade, the `RedkeyConfig` status tracks progress:

```yaml
status:
  status: Upgrading
  substatus:
    status: SyncingReplicas  # Current phase
    upgradingPartition: 1    # Shards still to upgrade after the current one (counts down to 0)
```

The step in progress, with the source and destination pods, is in the `<cluster>-upgrade-state`
ConfigMap. Robin logs every step and action with the pods involved, and the reason when it waits.

## Topology Support

| Topology | Fast Upgrade | Rolling N+1 |
|----------|:---:|:---:|
| Ephemeral, no replicas, purge=true | ✓ | — |
| Ephemeral, no replicas, purge=false | — | ✓ |
| Ephemeral, with replicas | — | ✓ |
| Persistent, no replicas | — | ✓ |
| Persistent, with replicas | — | ✓ |

## Error Handling

- Every step is recorded before it acts and every action is idempotent — if Robin restarts mid-upgrade, it resumes the recorded step (see [Resuming an upgrade](#resuming-an-upgrade))
- Failed actions (a failover that does not complete, an unreachable pod) are retried on the next reconcile interval
- If a pod fails to become Ready, Robin waits and retries indefinitely. It reports it with the `Progressing` condition and, for an upgrade that has not moved any data, a forced configuration gets the cluster out (see [An upgrade that cannot start](#an-upgrade-that-cannot-start))
- `CLUSTER CHECK` at the end validates the cluster is healthy before marking Ready

## Example: Upgrading Redis Image

```yaml
apiVersion: redkey.inditex.dev/v1beta1
kind: Redkey
metadata:
  name: my-cluster
spec:
  primaries: 3
  replicasPerPrimary: 1
  image: redis:7.4.2  # Change from redis:7.2.5
```

The operator creates a new `RedkeyConfig` with the updated image. Robin detects the change, transitions to `Upgrading`, and executes the Rolling N+1 strategy (since `purgeKeysOnRebalance` is not set to `true`).
