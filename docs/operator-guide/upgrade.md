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
`annotations`, `override`, and `pdb`. Any of these changes recycles the pods through the
same zero-downtime Rolling N+1 (or Fast Upgrade) flow described below. Pure scaling
changes (`primaries`/`replicasPerPrimary`) are handled by [scaling](scaling.md) instead,
and Robin-only configuration changes are hot-reloaded without recycling pods.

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

Used for production clusters where data must be preserved. This strategy ensures zero downtime by maintaining slot ownership throughout the process.

It uses a **pivot pattern**: slots always move to the *previously recycled* node (which already has the new image), not back and forth to the extra node. This means each slot is migrated exactly twice: once away from its original node, and once back to it (in the ending phase for node 0's slots).

**Substatus flow:**
```
(default) → AddingExtraNode → DrainingNode ⟷ RollingUpdate → MovingLastSlots → RemovingExtraNode → Ready
```

**StatefulSet layout (with replicas):**
For a cluster with 3 primaries and 1 replica/primary: pods 0–2 are primaries, pods 3–5 are replicas, pods 6–7 are the extra primary + extra replica.

The upgrade picks the node to drain, its replicas and the reshard destination by ordinal, so it
relies on this layout. A failover can swap the roles; Robin restores them during the upgrade (see
[Roles after a failover](#roles-after-a-failover)).

**Steps:**

1. **Start**: If replicas configured: **restore the ordinal layout** — bring the primaries back to ordinals 0..P-1 and their replicas to their ordinals, and requeue until the layout matches. If auth changed, apply `CONFIG SET requirepass` + `CONFIG SET masterauth` to all running nodes. Update ConfigMap + StatefulSet template (using **OnDelete** update strategy — no pods are recreated automatically). Scale StatefulSet up by 1 primary (+ replicas if configured). Extra pods get the new image and inherit the correct auth from the ConfigMap.

2. **ScalingUp**: Wait for extra pods to be Ready. **Reset stale extra pods** (see [Retained PVCs of the extra nodes](#retained-pvcs-of-the-extra-nodes)). Meet all nodes into the cluster via `CLUSTER MEET`. If replicas configured: run `CLUSTER REPLICATE` on extra replica(s) to attach them to the extra primary. Set initial partition = (primaries - 1).

3. **Resharding** (per partition, from last to first):
   - **Restore swapped roles** — if a failover moved the shard of the victim, the destination or the extra primary to one of its own replicas, give it back with a coordinated `CLUSTER FAILOVER` (preceded by `CLUSTER REPLICATE` when the node rejoined as an empty primary, as ephemeral pods do) and requeue. Same if the destination became a replica of the victim
   - **Verify pivot replica** — ensure the extra primary still has its replica attached (safeguard for replica placement drift; Redkey disables Redis auto-migration via `cluster-allow-replica-migration no`). If missing, re-attach via `CLUSTER MEET` + `CLUSTER REPLICATE`
   - Run `redis-cli --cluster fix` to resolve any open/stuck slots from a previous partial reshard
   - Determine destination: first iteration → extra primary (ordinal = primaries + primaries×replicas); subsequent iterations → partition+1 (previously recycled primary)
   - Migrate all slots from the current victim (partition ordinal) to the destination via `redis-cli --cluster reshard`
   - Verify source has 0 slots
   - If replicas configured: `CLUSTER FORGET` all replicas of the victim from all cluster members

4. **RollingUpdate** (per partition):
   - **Restore the extra primary** if a failover moved its slots to its replica (it is the seed of this phase)
   - **Check the drained primary** — if it serves slots again (a failover handed them back to it), go back to **DrainingNode** for the same partition instead of recycling it
   - **Delete only the drained primary pod** — OnDelete strategy means the StatefulSet recreates it with the new image. No other pods are affected. If the pod already runs the new template (it was recreated during the upgrade, for example by a node drain), it is not deleted again: Robin resets it to an empty primary instead, since Redis made it a replica of the destination when it was drained.
   - Wait for the pod to be recreated with the new image and become Ready
   - Meet the recycled pod back into the cluster (using the extra primary as seed)
   - `CLUSTER FORGET` all nodes in FAIL state (dead nodes from previous recycles cause reshard timeouts if not cleaned)
   - If replicas configured: **delete only the replica pods of this specific drained primary** (not replicas of other primaries). Wait for each replica to be recreated, meet it, and run `CLUSTER REPLICATE` to attach it to the recycled primary. Replicas of primaries that still hold slots are **never touched**, preserving HA throughout the entire process.
   - **Verify pivot replica** — re-check that the extra primary's replica was not auto-migrated after the replica recycle disruption
   - Advance to next partition (partition - 1) or proceed to Ending

5. **Ending**: Restore the extra primary if a failover moved its slots to its replica. Migrate all remaining slots from the extra node back to node 0 (which was just recycled and is empty). Run `redis-cli --cluster fix` before reshard. `CLUSTER FORGET` the extra node (and its replicas) from all cluster members, only once none of the extra nodes serves slots. On persistent clusters, reset the extra pods to pristine empty masters so the PVCs retained after the scale-down hold a clean state.

6. **ScalingDown**: Check that no extra pod serves slots, then scale StatefulSet back to original size. Restore **RollingUpdate** strategy with partition=0 (normal operating mode). Run `CLUSTER CHECK` to verify health. If replicas configured: **restore the ordinal layout** (a failover during the upgrade may have swapped the roles of an already upgraded shard), then **rebalance replicas** — force the correct primary→replica mapping for all primaries via `CLUSTER REPLICATE` to fix any drift caused by Redis auto-migration during the upgrade. Set status to Ready.

## Roles after a failover

A failover promotes a replica: for example, when a Kubernetes node drain evicts a primary pod,
or when a planned `CLUSTER FAILOVER` runs on a replica. The roles then stay swapped: the primary
ordinal is now a replica and one of its replica ordinals serves the slots. Robin does not swap
them back while the cluster is `Ready`, which would add a second failover after every drain.

The Rolling N+1 upgrade needs the [StatefulSet layout](#rolling-n1-upgrade), so with
`replicasPerPrimary > 0` Robin restores it:

- **At the start of the upgrade**, for the whole cluster, before the first pod changes. The
  restore only uses coordinated `CLUSTER FAILOVER` (no `FORCE` nor `TAKEOVER`: the primary
  stops accepting writes until the replica has caught up, so no acknowledged write is lost) and
  `CLUSTER REPLICATE` on nodes without slots. Clients see a short write pause on the affected
  shard and `MOVED` redirections, as in any planned failover.
- **During the upgrade**, for the nodes the next step acts on (victim, destination and extra
  primary), so a failover caused by a node drain during the upgrade is undone before it matters.
  On ephemeral clusters the evicted pod rejoins as an empty primary with a new node ID; Robin
  first attaches it as a replica of the node that took over its shard, then fails over.
- **Before the final replica rebalance**, for the whole cluster again.

If the layout cannot be restored safely (a node is unreachable, a slot migration is in progress,
or the number of primaries serving slots is not `primaries`), the upgrade waits and Robin logs
the reason. Clusters without replicas are not affected: they have no replica to fail over to.

**Robin 0.2.2 and earlier** do not restore the layout: an upgrade after a failover skips the
reshard of the swapped shard, recycles the replica ordinal that serves its slots (losing those
keys) and stalls at partition 0 ([redkey-robin#92](https://github.com/InditexTech/redkey-robin/issues/92)).
With those versions, before changing the Redkey check the role of every primary ordinal and run a
coordinated failover on any that reports `slave`:

```bash
# For each primary ordinal p in 0..primaries-1
kubectl exec -n <namespace> <cluster>-<p> -c redis -- redis-cli role | head -1
# If it prints "slave", promote it back and check that it prints "master"
kubectl exec -n <namespace> <cluster>-<p> -c redis -- redis-cli cluster failover
```

This works when the pod replicates one of its own replica ordinals, which is the case after a
single failover. Add `-a <password>` to `redis-cli` on clusters with authentication.

## Data safety and HA guarantees

The Rolling N+1 flow includes several safeguards so that the cluster never loses slot
coverage or stale-reads during the upgrade:

- **Replica sync wait** — after attaching a replica with `CLUSTER REPLICATE` (the pivot
  replica and recycled replicas), Robin waits until the replica reports
  `master_link_status:up` (via `INFO replication`) before relying on it for HA. A replica
  that has not finished its initial sync cannot safely cover for its primary.
- **Per-iteration cluster check** — before advancing to the next partition, Robin runs a
  `CLUSTER CHECK`. If the check reports any error (open slots, coverage gaps), the
  reconcile waits and retries instead of advancing, preventing the upgrade from running
  ahead of an inconsistent topology.
- **Flush + persist on persistent clusters** — for non-ephemeral clusters, before a
  drained node's pod is deleted Robin resets it to a pristine empty master: `FLUSHALL`
  (if it is still a master), `CLUSTER RESET HARD` (new node ID, no slots, no known peers,
  rewritten `nodes.conf`), a second `FLUSHALL` and a synchronous `SAVE`. The drained node no
  longer owns any slots, so its keys are stale. A drained primary is often a replica by then
  (Redis demotes a primary drained to zero slots into a replica of the node that received
  all of them, even with `cluster-allow-replica-migration no`); resetting a replica empties
  its dataset in memory only, so the second `FLUSHALL` is what records the empty dataset in
  the AOF. Without it the restarted pod would reload the stale keys and claim their slots.
  Ephemeral clusters skip this step since they have no persistent volumes.
- **Never destroy a node that serves slots** — the upgrade chooses nodes by ordinal, but before
  resetting, deleting, forgetting or scaling away a node Robin checks the node's own view. If it
  owns slots or is importing one, Robin moves the slots away first (a drained primary goes back
  to `DrainingNode`) or waits and retries; it never removes the node.

## Retained PVCs of the extra nodes

With both `deletePVC: false` and `deletePVCOnScaleDown: false` (the defaults), the PVCs
of the extra ordinals are retained when the
StatefulSet is scaled back down at the end of an upgrade, and the next upgrade re-creates the
extra pods on those same volumes. The extra primary ends every upgrade demoted to a replica of
node 0 (its slots all moved back to the empty node 0), and Redis persists that identity in
`nodes.conf`. Integrated as is, the remounted extra node would rejoin as a replica instead of the
empty primary the upgrade needs, and the upgrade would never progress.

Robin guarantees a clean slate for the extra nodes at two points:

- **ScalingUp** (the guarantee): before meeting the extra pods, Robin inspects each one. A pod
  that is not a cluster member and is not pristine (it knows other nodes, is a replica, owns
  slots or holds keys) is reset to a pristine empty master and its old ID is forgotten
  cluster-wide. If the extra primary needs a reset, the extra replicas are reset too. An extra
  primary that is already a member but is a replica (a cluster stuck by a Robin version without
  this safeguard) is reset as well, so such clusters recover automatically.
- **Ending** (best effort): once the extra nodes are forgotten, Robin resets them so the retained
  PVCs already hold a clean state for the next upgrade.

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
- If they **match**, the pod has already been recycled and is left untouched (re-deleting
  an already-recycled, slot-owning pod would orphan its slots and stall the upgrade).

Because the `controller-revision-hash` is computed by Kubernetes from the **entire** pod
template, this covers every template-affecting field — not just the image — and is robust
to reconcile retries and restarts.

## Observability

During upgrade, the `RedkeyConfig` status tracks progress:

```yaml
status:
  status: Upgrading
  substatus:
    status: DrainingNode  # Current phase
    upgradingPartition: 1      # Which primary is being upgraded (counts down to 0)
```

Robin logs all state transitions with structured fields including partition number, slot counts, and node IDs.

## Topology Support

| Topology | Fast Upgrade | Rolling N+1 |
|----------|:---:|:---:|
| Ephemeral, no replicas, purge=true | ✓ | — |
| Ephemeral, no replicas, purge=false | — | ✓ |
| Ephemeral, with replicas | — | ✓ |
| Persistent, no replicas | — | ✓ |
| Persistent, with replicas | — | ✓ |

## Error Handling

- Each substatus is idempotent — if Robin restarts mid-upgrade, it resumes from the last recorded substatus
- Reshard failures trigger a retry on the next reconcile interval
- If a pod fails to become Ready, Robin waits and retries indefinitely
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
