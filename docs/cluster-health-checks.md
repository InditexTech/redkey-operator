<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Cluster Health Checks and Remediation

When the Redkey Cluster reaches the **Ready** status, Redkey Robin continuously monitors the cluster health and automatically remediates detected issues. This document describes the health check pipeline and the remediation actions taken.

## Health Check Report

Each reconciliation cycle produces a health report with the following checks:

| Check | Description |
|-------|-------------|
| **MembershipOK** | All expected pod IPs are known to the cluster, and no stale nodes remain |
| **SlotsCoveredOK** | All 16384 hash slots are assigned to primaries that serve them: a slot whose owner is flagged `fail`, `fail?` (suspected) or `noaddr` is not covered, because Redis keeps the slots of a node that is gone assigned to it |
| **ReplicaSpreadOK** | Correct number of primaries and replicas; each primary has the expected replica count; no orphan or chained replicas |
| **ReplicaLinksOK** | Every replica has its link to its primary up (`master_link_status:up`), so it holds a complete copy of its shard. `ReplicaSpreadOK` only checks that replicas are attached to the right primaries |
| **BalancedOK** | Slot distribution across primaries is balanced (no node deviates >2% from ideal) |
| **ClusterCheckOK** | `redis-cli --cluster check` reports no errors |

The cluster is considered **Healthy** only when all six checks pass.

These checks are surfaced on the `Redkey` as
[status conditions](redkey-cluster-status.md#cluster-health-conditions) — the `Healthy` rollup plus
one condition per check (`MembershipHealthy`, `SlotsCovered`, `SlotsBalanced`, `ReplicasBalanced`,
`ReplicasLinked`, `ClusterCheckPassing`). They form an **orthogonal health axis**: while Robin remediates, the cluster
stays in the `Ready` status (surfaced as `Substatus = Remediating`) and `Phase`/`Status` are **not**
downgraded — see [Phase, Status and Substatus](redkey-cluster-status.md#phase-status-and-substatus).

Once a cluster is scaled to zero there is nothing to check: the operator sets every health condition
to `Unknown` with reason `ScaledToZero`. The operator also exports these conditions, as recorded in
the `Redkey` status, through the `redkey_status_condition` metric; it does not run any health check
itself (see [Status condition metric](observability.md#status-condition-metric)).

## Remediation Pipeline

When the cluster is not healthy, Robin executes remediation steps in order, stopping at the first failure:

### 1. Membership Remediation

- **CLUSTER FORGET**: Removes stale node IDs not associated with any current pod IP from all known nodes.
- **CLUSTER MEET**: Introduces pod IPs that are missing from the cluster view.
- After meeting new nodes, waits for gossip propagation (`ClusterMeetWaitSeconds`, default 5s).
- **After a successful membership fix, Robin defers all further remediation to the next cycle.** The cluster topology is in flux after a MEET/FORGET and the health report captured before the change is stale — running slot or rebalance operations on outdated topology data could cause data loss.

### 2. Slot Coverage Remediation

- Identifies unassigned slots (those not covered by any primary).
- Distributes missing slots evenly across existing primaries using `CLUSTER ADDSLOTS`.

### 3. Replica Spread Remediation

- Detects replicas assigned to the wrong primary or orphaned replicas.
- Reassigns replicas using `CLUSTER REPLICATE` to achieve the desired topology (N replicas per primary, evenly distributed).
- **Failover recovery**: When a primary pod is deleted and its replica is promoted by Redis Cluster auto-failover, the replacement pod joins as an empty primary. Robin detects the excess primary (0 slots, no importing/migrating state) and demotes it to a replica of the promoted primary, preserving topology without triggering a rebalance.

### 4. Replica Link Remediation

- Detects replicas whose link to their primary is down: they are listed as replicas of the right primary but hold no complete copy of the shard, so `Healthy` is `False` until they sync.
- A replica that is **loading a full synchronization** is left alone.
- A replica that follows an address its primary no longer has (its pod was recreated with the same node ID and another IP) never reconnects by itself, so Robin points it at its primary again with `CLUSTER REPLICATE`, which makes Redis read the primary's current address, as soon as it sees it.
- Any other replica whose link stays down for 30 s is pointed at its primary again, at most once every 10 s: a primary that is restarting or loading a large dataset is unreachable for a while, and its replicas reconnect by themselves.

### 5. Cluster Fix (`redis-cli --cluster fix`)

- Runs `redis-cli --cluster fix` to resolve inconsistencies such as migrating slots or open slots.
- Subject to configurable timeout (`clusterCommandTimeoutSeconds`, default 24s).

### 6. Rebalance (`redis-cli --cluster rebalance`)

- Runs `redis-cli --cluster rebalance --cluster-use-empty-masters` to redistribute slots evenly.
- Subject to configurable timeout (`rebalanceTimeoutSeconds`, default 120s).

## Configuration

The following fields in `RedkeyConfig.spec.robin.cluster` control health check behavior:

| Field | Default | Description |
|-------|---------|-------------|
| `clusterCommandTimeoutSeconds` | 24 | Timeout for `redis-cli --cluster fix` commands |
| `rebalanceTimeoutSeconds` | 120 | Timeout for `redis-cli --cluster rebalance` commands |
| `clusterMeetWaitSeconds` | 5 | Time to wait for gossip propagation after `CLUSTER MEET` |

## Behavior Notes

- Health checks and remediation run **only** when the cluster is in **Ready** status.
- No status transition occurs during health checks — the cluster remains in Ready.
- If remediation fails, the error is logged and retried on the next reconciliation cycle.
- All remediation actions are idempotent and safe to retry.

## Probes of the Redis container

Besides the checks of Robin, the kubelet probes the `redis` container of every pod. Robin generates both probes:

| Probe | Check | Values | When it fails |
|-------|-------|--------|---------------|
| **Liveness** | `redis-cli -h 127.0.0.1 -p 6379 PING`, bounded to 4 s. Any reply is alive, also an error: `NOAUTH` (the probe does not use the password), `LOADING` (a persistent node loading its data), `MASTERDOWN`, `BUSY` (a long script) | `initialDelaySeconds: 15`, `periodSeconds: 10`, `timeoutSeconds: 5`, `failureThreshold: 6` | Redis does not answer, or does not accept the connection, for about a minute: the kubelet restarts the container |
| **Readiness** | TCP connection to port 6379 | `initialDelaySeconds: 10`, `periodSeconds: 5` | The pod leaves the endpoints of the Service until it accepts connections again |

The liveness probe catches a Redis whose event loop is blocked. A TCP check does not: the kernel completes the
connections that Redis does not accept until its listen backlog is full, which in a test took 16 minutes. A single
command or a fork can block Redis for seconds, so the probe waits about a minute before the restart, which costs a
failover when the node is a primary.

After a failed liveness probe:

- In an **ephemeral** cluster the node lost its identity and its data with the container, so the container does not
  start Redis again (the restart guard, which exits with 78 and logs that the container was restarted in place). The
  node fails like a lost pod: its replica takes its shard, and Robin deletes the pod so that the StatefulSet creates
  it again and Robin adds it back to the cluster.
- In a **persistent** cluster Redis starts again in the same pod, with its `nodes.conf` and its data, and rejoins the
  cluster with its identity.

The probe needs `redis-cli` and `sh` in the Redis image, which the official `redis` images have; without
`redis-cli` it cannot check Redis and passes. To change the probes, see
[Probes](operator-guide/object-overrides.md#probes) in the object overrides. A cluster created before Robin used this
liveness probe gets it with its next pod template update (a configuration change); updating Robin does not recreate
any pod.
