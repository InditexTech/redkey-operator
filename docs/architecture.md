<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Redkey Architecture

This document describes the architecture of the Redkey system, which manages Redis/Valkey clusters on Kubernetes through two cooperating components: **Redkey Operator** and **Redkey Robin**.

## Table of Contents

- [Overview](#overview)
- [Components](#components)
  - [Redkey Operator](#redkey-operator)
  - [Redkey Robin](#redkey-robin)
- [Custom Resource Definitions](#custom-resource-definitions)
  - [Redkey](#redkey)
  - [RedkeyConfig](#redkeyconfig)
- [Communication Model](#communication-model)
- [Sequenced Configuration Changes](#sequenced-configuration-changes)
  - [Configuration Lifecycle](#configuration-lifecycle)
  - [Skip-If-Superseded Policy](#skip-if-superseded-policy)
  - [Scale-to-Zero Lookahead](#scale-to-zero-lookahead)
  - [Cleanup](#cleanup)
- [State Machines](#state-machines)
  - [RedkeyConfig — Configuration Phase](#redkeyconfig--configuration-phase)
  - [RedkeyConfig — Cluster Operational Status](#redkeyconfig--cluster-operational-status)
  - [Redkey — Aggregated Phase](#redkey--aggregated-phase)
- [RBAC Model](#rbac-model)
- [Reconciliation Flows](#reconciliation-flows)
  - [Operator Reconciliation](#operator-reconciliation)
  - [Robin Reconciliation Loop](#robin-reconciliation-loop)
- [Kubernetes Resources Managed](#kubernetes-resources-managed)

---

## Overview

A **Redkey Cluster** is a key/value cluster built from either [Redis](https://hub.docker.com/_/redis) or [Valkey](https://hub.docker.com/r/valkey/valkey/) images, deployed and managed on Kubernetes through the operator pattern.

The architecture follows a clear separation of concerns:

- **Redkey Operator** is a lightweight umbrella coordinator that watches `Redkey` custom resources and translates user intent into sequenced `RedkeyConfig` CRs. It manages the Robin Deployment and its RBAC resources, aggregates status back to the user-facing CR, and cleans up superseded configurations.
- **Redkey Robin** is the self-contained operator for a single cluster instance. It owns all Kubernetes resource management (StatefulSet, Service, PDB, ConfigMap) and all Redis/Valkey operations (cluster formation, scaling, upgrades, rebalancing, health checks). It reads desired state from `RedkeyConfig` and writes status back via the status subresource.

Inter-component communication is fully declarative and Kubernetes-native — there is no REST API or synchronous HTTP coupling between the two components.

---

## Components

### Redkey Operator

The Operator is a single controller that reconciles `Redkey` CRs. Its responsibilities are deliberately minimal:

| Responsibility | Description |
| -------------- | ----------- |
| **Robin Deployment management** | Ensures the Robin `Deployment` exists and matches the desired spec derived from `spec.robin` in the `Redkey` CR. Detects drift and patches when needed. |
| **RBAC resource management** | Creates a dedicated `ServiceAccount`, `Role`, and `RoleBinding` per cluster, all owned by the `Redkey` CR for automatic garbage collection. |
| **Sequenced config creation** | On every relevant `Redkey` spec change, increments a sequence counter and creates a new `RedkeyConfig` CR carrying the full desired cluster state. |
| **Status aggregation** | Reads the status of the highest-sequence `RedkeyConfig` and mirrors a simplified summary to `Redkey.status`. |
| **Config cleanup** | Deletes superseded `RedkeyConfig` CRs (those with terminal `configPhase` that are no longer the current baseline) and keeps the history of a cluster to at most 10 of them. |

The Operator does **not** create or manage StatefulSets, Services, PodDisruptionBudgets, or Redis ConfigMaps. It does **not** call any HTTP API.

### Redkey Robin

Robin is deployed 1:1 per `Redkey` as a `Deployment` managed by the Operator. It is the single component that holds all cluster knowledge:

| Responsibility | Description |
| -------------- | ----------- |
| **K8s resource lifecycle** | Creates, updates, and deletes the `StatefulSet`, headless `Service`, `PodDisruptionBudget`, and `redis.conf` `ConfigMap` for the Redis/Valkey pods. |
| **Redis/Valkey management** | Manages the cluster topology at the Redis level: `CLUSTER MEET`, `CLUSTER REPLICATE`, `CLUSTER FORGET`, slot assignment, resharding, rebalancing, failovers, and version upgrades. |
| **Config processing** | Polls `RedkeyConfig` CRs and processes them sequentially by `spec.sequence`, driving each config through `Pending → InProgress → Applied`. |
| **Health verification** | Verifies K8s resources match expected state and repairs drift. Checks Redis cluster health (node membership, slot coverage, replication, balance) and fixes issues autonomously. |
| **Status reporting** | Writes operational status to the active `RedkeyConfig.status` subresource. |
| **Metrics** | Collects Redis `INFO` metrics from all nodes and exposes them as Prometheus metrics at `/metrics`. |

---

## Custom Resource Definitions

### Redkey

`Redkey` is the user-facing API. Users declare their desired cluster state here.

**Spec** — defines the desired cluster topology and configuration:

```yaml
apiVersion: redkey.inditex.dev/v1beta1
kind: Redkey
metadata:
  name: my-cluster
spec:
  primaries: 3
  replicasPerPrimary: 1
  image: redis:8.10
  ephemeral: false
  storage: 1Gi
  storageClassName: standard
  skipIfSuperseded: false
  config: |
    maxmemory-policy allkeys-lru
  resources:
    requests:
      cpu: 100m
      memory: 128Mi
  auth:
    secret: my-redis-secret
  pdb:
    enabled: true
  robin:
    template:
      spec:
        containers:
          - image: redkey-robin:latest
    config:
      reconciler:
        intervalSeconds: 10
        intervalOnErrorSeconds: 10
        intervalOnWaitSeconds: 10
        noProgressThresholdSeconds: 3600
```

**Status** — a simplified, aggregated view derived from `RedkeyConfig`:

| Field | Description |
| ----- | ----------- |
| `phase` | High-level summary: `Ready`, `Configuring`, or `Error` |
| `status` | Operational phase mirrored from the highest-sequence config |
| `substatus` | Detailed sub-status (e.g. upgrading partition) |
| `nodes` | Per-node status map (role, IP, replication status) |
| `conditions` | Lifecycle: `Ready`, `ConfigPending`, `Error`; `Progressing`; plus the aggregated [health conditions](redkey-cluster-status.md#cluster-health-conditions) (`Healthy`, `MembershipHealthy`, `SlotsCovered`, `SlotsBalanced`, `ReplicasBalanced`, `ReplicasLinked`, `ClusterCheckPassing`) |
### RedkeyConfig

`RedkeyConfig` is the communication channel between the Operator and Robin. Each instance represents a sequenced desired-state snapshot.

**Spec** (written exclusively by the Operator):

| Field | Description |
| ----- | ----------- |
| `sequence` | Monotonically increasing counter |
| `skipIfSuperseded` | Whether Robin may skip this config if a newer one is pending |
| `primaries` | Number of Redis primary nodes |
| `replicasPerPrimary` | Replicas per primary |
| `ephemeral` | Whether storage is ephemeral |
| `storage` / `storageClassName` | Persistent storage configuration |
| `image` / `version` | Redis/Valkey image and version |
| `redisConfig` | Raw redis.conf content |
| `resources` | Pod resource requirements |
| `auth` | Secret reference for authentication |
| `labels` | Additional pod labels |
| `deletePVC` | Effective scale-down PVC policy resolved by the Operator; CR deletion uses the Operator finalizer |
| `purgeKeysOnRebalance` | Fast upgrade strategy (ephemeral only) |
| `override` | StatefulSet and Service template overrides |
| `pdb` | PodDisruptionBudget configuration |
| `robinConfig` | Robin operational settings (intervals, retries, etc.) |

**Status** (written exclusively by Robin via the status subresource):

| Field | Description |
| ----- | ----------- |
| `configPhase` | Configuration lifecycle: `Pending`, `InProgress`, `Superseded`, or `Applied` |
| `status` | Cluster operational status (e.g. `Initializing`, `Ready`, `ScalingUp`) |
| `substatus` | Detailed sub-status (scaling/upgrade step, or `Remediating`) and upgrading partition |
| `nodes` | Per-node status map |
| `conditions` | [`Progressing`](redkey-cluster-status.md#progressing-condition) and the data-plane [health conditions](redkey-cluster-status.md#cluster-health-conditions) written by Robin: `Healthy`, `MembershipHealthy`, `SlotsCovered`, `SlotsBalanced`, `ReplicasBalanced`, `ReplicasLinked`, `ClusterCheckPassing` |

---

## Communication Model

All communication between the Operator and Robin flows through the Kubernetes API via `RedkeyConfig` CRs. There is no direct network communication between the two components.

```ascii
┌──────────────────────────────────────────────────────────────────────┐
│                         Kubernetes Cluster                           │
│                                                                      │
│  User                                                                │
│   │  apply Redkey CR                                          │
│   ▼                                                                  │
│  ┌──────────────────────────────────────────────────────────────┐    │
│  │                       Redkey Operator                        │    │
│  │  - Watches Redkey CR events                           │    │
│  │  - Creates new RedkeyConfig per change                │    │
│  │  - Manages Robin Deployment                                  │    │
│  │  - Mirrors highest-sequence status → Redkey           │    │
│  │  - Cleans up superseded configs                              │    │
│  └──────────────────────────────────────────────────────────────┘    │
│       │ creates new CRs       ▲ reads status    │ deletes old CRs    │
│       ▼                       │                 ▼                    │
│  ┌──────────────────────────────────────────────────────────────┐    │
│  │             RedkeyConfig CRs (sequenced)              │    │
│  │  mycluster-1 (Applied)  ← current baseline                   │    │
│  │  mycluster-2 (Pending)  ← next change                        │    │
│  │  mycluster-3 (Pending)  ← queued change                      │    │
│  └──────────────────────────────────────────────────────────────┘    │
│               │ polls (list by label)      │ writes status           │
│               ▼                            │                         │
│          ┌──────────────────────────────────────┐                    │
│          │            Redkey Robin              │                    │
│          │  - Polls on configurable interval    │                    │
│          │  - Processes Pending configs         │                    │
│          │  - Manages K8s resources + Redis     │                    │
│          │  - Rebalances if needed              │                    │
│          │  - Exposes Prometheus metrics        │                    │
│          └──────────────────────────────────────┘                    │
│               │ creates/manages                                      │
│               ▼                                                      │
│  ┌────────────────────────────────────────────────────────┐          │
│  │   StatefulSet │ Service │ PDB │ redis.conf ConfigMap   │          │
│  └────────────────────────────────────────────────────────┘          │
│               │                                                      │
│               ▼                                                      │
│  ┌──────────────────────────┐                                        │
│  │   Redis/Valkey Cluster   │                                        │
│  └──────────────────────────┘                                        │
└──────────────────────────────────────────────────────────────────────┘
```

This design eliminates synchronous, network-dependent coupling. The Operator writes desired state and moves on; Robin converges to that state in its own time. If the Operator is unavailable, running clusters are completely unaffected.

---

## Sequenced Configuration Changes

Rather than updating a single `RedkeyConfig` in-place, the Operator creates a **new** CR for each configuration change. This produces an ordered sequence of desired states that Robin processes one at a time.

### Naming and Ordering

When a change also replaces the Robin pod (its image, its resources or its template), the Operator creates the `RedkeyConfig` only once the previous Robin is gone (reason [`WaitingForRobin`](redkey-cluster-status.md#lifecycle-conditions-and-reasons)). Otherwise the previous Robin could take it: it may start an upgrade that the new one cannot go on with, or mark as applied a field that it does not know. Changes made during the wait become a single configuration, the last one.

Each `RedkeyConfig` is named `<cluster-name>-<sequence>` (e.g. `mycluster-3`) and carries the counter in `spec.sequence`. All configs for the same cluster share the label `redkey.inditex.dev/cluster: <cluster-name>`, enabling efficient listing. The Operator tracks the current generation of the `Redkey` CR via an annotation (`redkey.inditex.dev/cluster-generation`) on each config to avoid creating duplicate configs for the same generation.

### Forced configurations

A configuration that cannot complete (for instance an upgrade to an image that does not exist) holds back the ones behind it. When the owner of the cluster knows that the stuck operation can be abandoned, they can ask for the next change to be **forced**: the Operator marks the `RedkeyConfig` that it creates for that change, and Robin decides what the mark allows. Robin replaces the configuration that is `InProgress` with the forced one only when abandoning it is safe, which today is a Rolling N+1 upgrade that has not moved any data; in any other state the forced configuration waits behind it (see [An upgrade that cannot start](operator-guide/upgrade.md#an-upgrade-that-cannot-start) for the rules and [An upgrade does not start](operator-guide/troubleshooting.md#an-upgrade-does-not-start-upgrading-for-ever) for the commands). The Operator only passes the mark; it needs a Robin that includes redkey-robin#42, and an older Robin ignores it.

| Annotation | On | Set by | Meaning |
|------------|----|--------|---------|
| `redkey.inditex.dev/config-force-apply: "true"` | `Redkey` | The user | The `RedkeyConfig` of the next change of the spec has to be forced |
| `redkey.inditex.dev/config-forced: "true"` | `RedkeyConfig` | The Operator | The configuration was created while the `Redkey` asked to force it. It stays as the record that it was forced, while it is the applied configuration: the Operator keeps only the latest applied `RedkeyConfig`, so it goes when the next change is applied |

- Only the value `true` counts. Any other value is ignored and left as it is.
- It is **one-shot**: when the Operator creates a `RedkeyConfig` for a change of the spec and the `Redkey` has `config-force-apply`, it sets `config-forced` on that configuration and removes `config-force-apply` from the `Redkey`, so the following changes are not forced by accident. `config-forced` stays on the configuration.
- The annotation alone creates no configuration, because configurations are created for changes of the spec (`metadata.generation`). It stays on the `Redkey` until the next change of the spec, which it forces. Set it together with the corrective change, for instance `kubectl annotate redkey <name> redkey.inditex.dev/config-force-apply=true` followed by the `kubectl patch` that corrects the spec.
- It is meant for an imperative `kubectl annotate` on a stuck cluster, not for a declarative manifest: a GitOps tool or `helm upgrade` would put it back after the Operator removes it, and every change would be forced.
- If the Operator cannot remove the annotation after creating the forced configuration, it retries and then fails the reconcile with the error, which is logged and counted in `redkey_reconcile_stage_errors_total{stage="create_new_config"}`. Check that the `Redkey` no longer has the annotation (remove it by hand if it does), or the next change is forced too.

### Configuration Lifecycle

Each `RedkeyConfig` transitions through the following phases in `status.configPhase`:

```ascii
Pending  ──►  InProgress  ──►  Applied  ──►  (deleted by Operator)
   │              │
   │              └──►  Superseded  ──►  (deleted by Operator)   (scale-to-zero lookahead only)
   │
   └──►  Superseded  ──►  (deleted by Operator)
```

| Phase | Description |
| ----- | ----------- |
| `Pending` | Created by the Operator. Robin has not yet started processing it. |
| `InProgress` | Robin is actively applying this configuration. |
| `Applied` | Configuration has been fully applied. This is the current baseline. |
| `Superseded` | Skipped without completing its changes, either via skip-if-superseded or via the scale-to-zero lookahead. |

### Skip-If-Superseded Policy

The `skipIfSuperseded` field is configured on the `Redkey` spec and propagated by the Operator to each `RedkeyConfig` it creates. When `spec.skipIfSuperseded` is `true` and Robin detects that a newer config with a higher sequence is also `Pending`, Robin may skip the current config by transitioning it directly from `Pending` to `Superseded` without executing any changes.

This is useful when intermediate states are not needed. For example, if two consecutive scaling changes are queued (`primaries: 3 → 5 → 7`), only the final target (`7`) matters.

### Scale-to-Zero Lookahead

Before processing the selected config, Robin looks ahead at the configs queued after it. If any later `Pending` config targets `primaries: 0`, Robin jumps straight to the **last** such config and marks every config in between as `Superseded`. Configs queued after the scale-to-zero config are processed normally afterwards.

The jump ignores `skipIfSuperseded` and is not limited to topology-only changes. Scaling to zero deletes every cluster object, so applying the intermediate changes first adds no value.

In this flow, `RedkeyConfig.spec.deletePVC` is the effective scale-down policy
(`Redkey.spec.deletePVC OR Redkey.spec.deletePVCOnScaleDown`). The independent
CR-deletion policy is not part of RedkeyConfig.

If the selected config is already `InProgress`, it is only superseded when scaling to zero discards the cluster data: the cluster is ephemeral, or the scale-to-zero config has `deletePVC: true`. This makes the jump an escape hatch for a config wedged `InProgress`. For example, an upgrade to a non-existent image never completes, but setting `primaries: 0` afterwards recovers the cluster.

Storage clusters that keep their PVCs (`deletePVC: false`, the default) never abandon an `InProgress` operation: Robin waits for it to finish before scaling to zero. Cutting an upgrade or a scaling operation midway could leave slots on nodes that are not recreated, or partially drained primaries, and that persisted state could not be restored when scaling back up from zero. `Pending` configs are still superseded, since they have not touched the cluster.

To recover a wedged storage cluster by scaling it to zero, set `primaries: 0` **and**
`deletePVCOnScaleDown: true` in the same update. The legacy `deletePVC: true` global
switch also enables this destructive recovery. This deletes the cluster data. While
a scale-to-zero config is pending, the Operator does not create new configs, so
changing the scale-down policy in a later update has no effect on that config.

The scale-to-zero config is moved directly to the `ScalingToZero` cluster status, with `InProgress` and `ScalingToZero` written in a single status update. Robin then deletes all cluster objects (and the PVCs when `deletePVC` is `true`) and marks the config `Applied`, whatever state the superseded configs left the cluster in. If a config cannot be marked `Superseded`, Robin retries on the next cycle and never starts an intermediate config.

No jump happens when the selected config is itself an `InProgress` scale-to-zero.

### Cleanup

The Operator cleans up superseded configs during each reconciliation cycle:

1. Lists all `RedkeyConfig` CRs for the cluster (using the label selector).
2. Iterates over configs sorted by sequence (ascending).
3. Deletes contiguous configs in a terminal phase (`Applied` or `Superseded`) from the beginning of the list, stopping at the first non-terminal config.
4. Always preserves the highest-sequence config (the current baseline or an in-progress change).
5. Caps the history. When more than 10 configs are left, it deletes the oldest ones that are in a terminal phase (`Superseded`, or `Applied` followed by a later `Applied`) until 10 remain. The cleanup above is anchored at the last `Applied` config, so a cluster that never reaches one (a spec that Robin cannot converge, each change superseding the last), or one that supersedes configs after it, would otherwise keep every config. Never deleted: the highest-sequence config, the last `Applied` one (the baseline Robin compares each config with) and every config that Robin has not finished (`Pending`, `InProgress`). Robin applies those one after another and the `InProgress` one is not always the last: deleting it would abandon an operation half way. A cluster with more than 10 configs queued behind one that cannot complete therefore keeps all of them until it does, or until a [forced configuration](#forced-configurations) replaces it.

This ensures the namespace contains at most: one `Applied` CR (current state) + zero or more `Pending`/`InProgress` CRs (queued changes) + the recent history, up to 10 CRs in total when none is queued.

### Example: Rapid Consecutive Changes

```ascii
Time   Operator action                Robin action              State in namespace
─────  ─────────────────────────────  ────────────────────────  ──────────────────────────────
t=0    Creates mycluster-1 (Pending)                            mycluster-1 (Pending)
t=1    Creates mycluster-2 (Pending)                            mycluster-1 (Pending)
                                                                mycluster-2 (Pending)
t=2    Creates mycluster-3 (Pending)                            mycluster-1 (Pending)
                                                                mycluster-2 (Pending)
                                                                mycluster-3 (Pending)
t=3                                   mycluster-1 → InProgress
t=10                                  mycluster-1 → Applied
t=11                                  mycluster-2 → InProgress
t=12   Cleanup: deletes                                         mycluster-2 (InProgress)
       mycluster-1 (superseded)                                 mycluster-3 (Pending)
t=20                                  mycluster-2 → Applied
t=21                                  mycluster-3 → InProgress
t=22   Cleanup: deletes                                         mycluster-3 (InProgress)
       mycluster-2 (superseded)
t=30                                  mycluster-3 → Applied
       ← only mycluster-3 remains (current baseline) →
```

---

## State Machines

### RedkeyConfig — Configuration Phase

Tracks the lifecycle of each configuration change as processed by Robin.

```ascii
                        ┌──────────────────┐
                        │                  │
              ┌─────────▼──────────┐       │
              │      Pending       │       │
              └────┬──────────┬────┘       │
                   │          │            │
    (skip policy)  │          │ (process)  │
                   │          │            │
         ┌─────────▼──┐   ┌───▼──────────┐ │
         │ Superseded │◄──┤  InProgress  │ │
         └────────────┘   └───┬──────────┘ │
                (scale-to-    │            │
                 zero         │ (complete) │
                 lookahead)   │            │
                        ┌─────▼────────┐   │
                        │   Applied    │   │
                        └──────────────┘   │
                                           │
         (All terminal phases eventually   │
          deleted by Operator cleanup) ────┘
```

| Transition | Trigger |
| ---------- | ------- |
| `Pending → InProgress` | Robin picks up the config as the next to process |
| `Pending → Superseded` | `skipIfSuperseded: true` and a higher-sequence `Pending` config exists, or a later `Pending` config targets `primaries: 0` (scale-to-zero lookahead) |
| `InProgress → Superseded` | A later `Pending` config targets `primaries: 0` and scaling to zero discards the cluster data (ephemeral cluster or `deletePVC: true`) (scale-to-zero lookahead) |
| `InProgress → Applied` | Robin completes all K8s resource and Redis operations for this config |

### RedkeyConfig — Cluster Operational Status

Tracks the operational state of the Redis/Valkey cluster as reported by Robin in `status.status`.

```ascii
                    ┌────────────────┐
                    │ Initializing   │
                    └───────┬────────┘
                            │
                    ┌───────▼────────┐
               ┌───►│  Configuring   │◄──────────────────────────┐
               │    └───────┬────────┘                           │
               │            │                                    │
               │    ┌───────▼────────┐                           │
               │    │     Ready      │◄──────────────────────┐   │
               │    └──┬──┬──┬──┬────┘                       │   │
               │       │  │  │  │                            │   │
               │       │  │  │  └──────┐                     │   │
               │       │  │  │         │                     │   │
               │  ┌────▼┐ │ ┌▼─────┐  ┌▼───────────┐         │   │
               │  │Scale│ │ │Scale │  │  Upgrading │─────────┘   │
               │  │ Up  │ │ │Down  │  └────────────┘             │
               │  └──┬──┘ │ └──┬───┘                             │
               │     │    │    │                                 │
               │     └────┼────┘─────────────────────────────────┘
               │          │
               │   ┌──────▼──────┐
               │   │ Rebalancing │─────────────┐
               │   └─────────────┘             │
               │                        (back to Ready)
               │
               │   ┌─────────────┐
               ├───│    Error    │
               │   └─────────────┘
               │
               │   ┌─────────────┐
               └───│ Maintenance │
                   └─────────────┘
```

| Status | Description |
| ------ | ----------- |
| `Initializing` | K8s resources are being created; waiting for pods to be ready. |
| `Configuring` | Redis cluster is being formed: `CLUSTER MEET`, slot assignment, replication. |
| `Ready` | Cluster has the correct topology, is balanced, and is serving traffic. |
| `ScalingUp` | Adding nodes to the cluster and redistributing slots. |
| `ScalingDown` | Removing nodes from the cluster after migrating slots away. |
| `Upgrading` | Rolling out image, configuration, or resource changes. |
| `Rebalancing` | Autonomously redistributing slots to restore balance (e.g. after failover). |
| `Error` | An unrecoverable issue was detected. Robin attempts recovery. |
| `Maintenance` | Manual maintenance mode. |

### Redkey — Aggregated Phase

The Operator computes a simplified phase for `Redkey.status.phase` from the highest-sequence config:

```ascii
                  ┌─────────────┐
             ┌───►│ Configuring │◄──┐
             │    └──────┬──────┘   │
             │           │          │
             │    ┌──────▼──────┐   │
             └────│    Ready    │───┘
                  └──────┬──────┘
                         │
                  ┌──────▼──────┐
                  │    Error    │
                  └─────────────┘
```

| Highest-Sequence Config State | `Redkey.status.phase` | `ConfigPending` Condition |
| ----------------------------- | ---------------------------- | ------------------------- |
| `configPhase: Pending` | `Configuring` | `True` |
| `configPhase: InProgress` | `Configuring` | `True` |
| `configPhase: Applied`, `status: Ready` | `Ready` | `False` |
| `configPhase: Applied`, `status: Error` | `Error` | `False` |
| `configPhase: Applied`, any other status | `Configuring` | `False` |

The highest-sequence config is the one that carries the desired generation. While the operator has not created it,
or Robin has not started it, `Ready` is `False` and `ConfigPending` is `True` (reasons `ConfigNotCreated`,
`WaitingForRobin` and `ConfigNotApplied`) even though the cluster still runs the previous applied config; see
[Rollout readiness](redkey-cluster-status.md#lifecycle-conditions-and-reasons).

> The [health conditions](redkey-cluster-status.md#cluster-health-conditions) (`Healthy`,
> `SlotsBalanced`, …) are aggregated onto the cluster **in addition** to the table above but do
> **not** influence `phase`: a cluster stays `Ready` while Robin heals or rebalances an applied
> cluster. They are an orthogonal health axis.

---

## RBAC Model

The architecture enforces strict ownership boundaries at the RBAC level. The `RedkeyConfig` CRD has a status subresource, which means writes to the spec and writes to the status are independent API calls controlled by separate RBAC rules.

### Operator Permissions

The Operator's `ClusterRole` grants:

| Resource | Verbs | Purpose |
| -------- | ----- | ------- |
| `Redkey` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Full lifecycle management |
| `Redkey/status` | `get`, `update`, `patch` | Write aggregated status |
| `RedkeyConfig` | `get`, `list`, `watch`, `create`, `delete` | Create new configs, delete superseded |
| `RedkeyConfig/status` | `get`, `update`, `patch` | Read Robin's reported status |
| `Deployments` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Manage Robin Deployment |
| `ServiceAccounts`, `Roles`, `RoleBindings` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Manage per-cluster RBAC |

### Robin Permissions (per-cluster Role)

Each Robin instance gets a scoped `Role` created by the Operator:

| Resource | Verbs | Purpose |
| -------- | ----- | ------- |
| `StatefulSets` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Manage Redis pods |
| `Services`, `ConfigMaps` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Manage headless Service and redis.conf |
| `PodDisruptionBudgets` | `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` | Manage PDB |
| `Secrets` | `get` | Read-only access for auth credentials |
| `RedkeyConfig` | `get`, `list`, `watch` | Read desired spec |
| `RedkeyConfig/status` | `update`, `patch` | Write operational status |

Robin is explicitly **denied** write access to the `RedkeyConfig` main resource — it cannot alter the desired spec set by the Operator.

---

## Reconciliation Flows

### Operator Reconciliation

The Operator is event-driven via watches on `Redkey` and its owned resources (`RedkeyConfig`, `Deployment`, `ServiceAccount`, `Role`, `RoleBinding`). A periodic resync (configurable via `--resync-interval`, default 5 minutes) acts as a safety net.

The controller processes its work queue with multiple concurrent workers (configurable via `--max-concurrent-reconciles`, default 10) so a single slow or backing-off cluster cannot starve reconciliation of the others.

On each reconciliation:

```ascii
┌─────────────────────────────────┐
│   Fetch Redkey CR        │
│   (exit if not found — GC)      │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Ensure RBAC resources         │
│   (ServiceAccount, Role,        │
│    RoleBinding for Robin)       │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Ensure Robin Deployment       │
│   (create or patch on drift)    │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   List RedkeyConfigs     │
│   (sorted by sequence)          │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Create new config?            │
│   (if generation changed or     │
│    no configs exist)            │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Cleanup superseded configs    │
│   (delete terminal configs      │
│    except highest sequence)     │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Aggregate status              │
│   (highest-seq config status    │
│    → Redkey status)      │
└──────────┬──────────────────────┘
           │
┌──────────▼──────────────────────┐
│   Requeue after resync interval │
└─────────────────────────────────┘
```

### Robin Reconciliation Loop

Robin operates through a single polling loop with configurable idle, wait, and error intervals. It uses an adaptive strategy: in busy mode (processing configs or corrective actions) it loops immediately; in idle mode (all checks pass, no pending configs) it waits `intervalSeconds`; while waiting for readiness or convergence it uses `intervalOnWaitSeconds`; and after reconciliation errors it retries on `intervalOnErrorSeconds`.

On each tick:

```ascii
┌─────────────────────────────────────┐
│  List RedkeyConfigs          │
│  (by label, sorted by sequence)     │
└──────────┬──────────────────────────┘
           │
┌──────────▼──────────────────────────┐
│  Process pending configs            │
│  ┌────────────────────────────────┐ │
│  │ If InProgress: continue work   │ │
│  │ If Pending:                    │ │
│  │   - Check skipIfSuperseded     │ │
│  │   - Set InProgress             │ │
│  │   - Create/update K8s objects  │ │
│  │   - Drive Redis operations     │ │
│  │   - Set Applied when done      │ │
│  └────────────────────────────────┘ │
└──────────┬──────────────────────────┘
           │
┌──────────▼──────────────────────────┐
│  Verify Kubernetes resources        │
│  (StatefulSet, Service, PDB,        │
│   ConfigMap match expected state)   │
└──────────┬──────────────────────────┘
           │
┌──────────▼──────────────────────────┐
│  Verify Redis cluster health        │
│  - Node membership (CLUSTER MEET)   │
│  - Cluster integrity (CLUSTER FIX)  │
│  - Slot coverage (16384 slots)      │
│  - Replication topology             │
│  - Slot balance across primaries    │
│  → Trigger Rebalancing if needed    │
└──────────┬──────────────────────────┘
           │
┌──────────▼──────────────────────────┐
│  Write status to active             │
│  RedkeyConfig.status         │
└──────────┬──────────────────────────┘
           │
┌──────────▼──────────────────────────┐
│  Wait (idle) or loop (busy)         │
└─────────────────────────────────────┘
```

---

## Kubernetes Resources Managed

The following diagram shows resource ownership in the system:

```ascii
Redkey (user-facing CR)
│
├── owned by Operator:
│   ├── RedkeyConfig (sequenced, one per spec change)
│   ├── Deployment (<cluster>-robin)
│   ├── ServiceAccount (<cluster>-robin)
│   ├── Role (<cluster>-robin)
│   └── RoleBinding (<cluster>-robin)
│
└── managed by Robin (reads spec from RedkeyConfig):
    ├── StatefulSet (<cluster>)
    ├── Service (<cluster>, headless)
    ├── ConfigMap (<cluster>, redis.conf)
    └── PodDisruptionBudget (<cluster>)
```

Operator-owned resources carry `ownerReferences` pointing to the `Redkey` CR, so they are automatically garbage-collected by Kubernetes when the CR is deleted.
