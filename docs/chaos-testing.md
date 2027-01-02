<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Chaos Testing

## What chaos tests are

Chaos tests validate that a Redkey cluster keeps serving traffic and self-heals while it is
subjected to disruptive, randomized failures. Unlike unit, integration or end-to-end tests — which
verify *expected* behavior under controlled conditions — chaos tests deliberately inject faults
(killing pods, corrupting the cluster topology, restarting the operator) **while a continuous k6
load** writes and reads keys against the cluster, and then assert that the cluster converges back to
a healthy state.

The suite lives in [`test/chaos/`](../test/chaos) and is built on
[Ginkgo v2](https://onsi.github.io/ginkgo/) and [Gomega](https://onsi.github.io/gomega/), mirroring
the structure of the end-to-end suite under `test/e2e/`.

## Architecture: who heals what

In the current architecture the responsibilities are split:

- **Robin** (a dedicated `Deployment` named `<cluster>-robin`) owns the Redis **topology**. Its
  `HealthReconciler` continuously meets/forgets nodes, fixes slot ownership, rebalances and recovers
  the cluster after corruption.
- **The operator** owns the Kubernetes **objects** (StatefulSet, Service, PodDisruptionBudget,
  Robin Deployment and RBAC) and aggregates the cluster status.

As a result, the topology-corruption scenarios verify that **Robin heals the cluster** once it is
brought back up — not the operator.

## Per-namespace operator isolation

Each chaos spec runs in its **own namespace** with a **dedicated, namespace-scoped operator**. The
suite deploys the operator into the test namespace and starts it with
`--watch-namespaces=<namespace>`, which restricts the manager's cache and reconcilers to that single
namespace. This guarantees that:

- Deleting or scaling the operator in one chaos namespace never affects clusters in other namespaces.
- Parallel specs (`TEST_PARALLEL_PROCESS > 1`) are fully isolated from each other.

The CRDs are cluster-scoped and installed **once** for the whole cluster (via `make install`); only
the operator `Deployment` and its `Role`/`RoleBinding`/`ServiceAccount` are per-namespace. Leader
election is **disabled** for the chaos operator so it restarts quickly after being killed.

## Continuous disruption model

The load scenarios inject faults through a **background disruptor**: a single long-lived goroutine,
started once per scenario, that repeatedly deletes pods at a randomized cadence
(`CHAOS_DISRUPTION_INTERVAL`, jittered) **while an operation is in flight**. This means pods keep
being killed *throughout* a scaling operation and its recovery, rather than a single deletion per
iteration — a much more aggressive and realistic workload.

Each scenario drives a focused disruptor:

- **Scaling** — deletes random Redis pods.
- **Operator deletion** — deletes the operator pod (plus a random Redis pod).
- **Robin deletion** — deletes all Robin pods (plus a random Redis pod).
- **Full chaos** — deletes a random mix of operator / Robin / Redis pods.

The disruptor stays active from the start of each operation **until the cluster fully converges**:
after issuing the operation the loop keeps deleting pods while it waits for `WaitForChaosReady` to
succeed. Readiness can only be reached in a gap between deletions — i.e. once the cluster proves it
can absorb a deletion and return to full health *within the disruption interval* — at which point
the disruptor is paused. This is why `CHAOS_DISRUPTION_INTERVAL` must be larger than the single-pod
recovery time: with too aggressive a cadence the cluster never reaches a clean window and readiness
never converges (the spec times out). A small floor of disruptions is guaranteed per operation so
even a fast-converging operation is actually hammered.

The cadence is **adaptive**. A slot rebalance is a multi-slot migration that any pod deletion aborts,
so once the cluster is *structurally* healthy (membership, slot coverage, cluster-check and replica
spread conditions all `True`) and only `SlotsBalanced` is still `False`, the disruptor slows to
`CHAOS_DISRUPTION_REBALANCE_INTERVAL`. This keeps disruption continuous (a realistic Kubernetes
scenario: pods can move while a rebalance is in flight) while still giving Robin a window to finish
balancing so the cluster can reach `Healthy` and the spec can move on. Robin must remain resilient
to deletions during the rebalance — its membership healing bounds and parallelizes its per-peer
`CLUSTER FORGET`/`MEET` so unreachable pods never stall the reconcile loop.

Once converged, the disruptor is paused while the loop verifies `spec.primaries` and asserts the k6
load generator has resumed forward progress — proving a real Redis client can route and write against
the recovered cluster before the disruptor is resumed for the next operation. The
disruptor is safe inside Ginkgo: it never raises assertions from its goroutine (which would be
lost); it tolerates transient errors,
logs them, and records an action count that the spec asserts to prove disruption actually happened.

## Scenarios

The suite is organized into top-level `Describe` blocks. *Chaos Under Load*, *Topology Corruption
Recovery* and the scale-up that loses pod 0 create clusters without replicas; the scenarios for clusters with replicas
[follow them](#clusters-with-replicas-label-chaos-replicated). Every *Chaos Under Load* scenario
starts a k6 load deployment, runs `CHAOS_ITERATIONS` iterations of fault injection, and verifies the cluster recovers
(`status.phase == Ready`, the operator observed the latest spec, the highest-sequence config is
`Applied`/`Ready`, the expected pod count with all pods Running, and the aggregated **`Healthy`
condition** is `True`) between iterations and at the end.

Readiness gates on the product's own health signal, the aggregated
[`Healthy` condition](redkey-cluster-status.md#cluster-health-conditions), instead of execing
`redis-cli` per pod. Robin reports `Healthy=False` (or `Unknown` while an operation is in progress)
whenever it is still healing or rebalancing an applied cluster, so an in-flight resharding is treated
as not-ready and the chaos loop never advances mid-rebalance. As an independent cross-check, the
final verification also asserts directly via `redis-cli --cluster check` that the topology is fully
quiescent (no `[ERR]`/`[WARNING]`, no open/migrating/importing slots) across several consecutive
polls with the disruptor stopped.

### Chaos Under Load (`Label: chaos, load` and `chaos, load, nopurge`)

Run with `PurgeKeysOnRebalance=true` (label `load`) and `PurgeKeysOnRebalance=false`
(label `load, nopurge`). When purge is enabled the StatefulSet is recreated on scaling, so the suite
waits for the new StatefulSet to acknowledge the target replica count before touching pods.

| Scenario | What it does |
| -------- | ------------ |
| Continuous scaling + pod deletion | Repeatedly scales the cluster up (3–10 primaries) and down (3–5). A background disruptor deletes random Redis pods **continuously** throughout each scaling operation and its recovery; the cluster must still converge and match `spec.primaries` after every change. |
| Operator deletion | A background disruptor **continuously** deletes the operator pod (and random Redis pods) throughout each iteration, verifying the cluster recovers. |
| Robin deletion | A background disruptor **continuously** deletes all Robin pods (and random Redis pods) throughout each iteration, verifying recovery. |
| Full chaos | A background disruptor **continuously** deletes a random mix of operator, Robin and Redis pods while the loop periodically scales the cluster, testing recovery from sustained, overlapping failures. |

### Topology Corruption Recovery (`Label: chaos, topology`)

Each scenario scales the operator **and** Robin to zero, injects a topology fault directly with
`redis-cli`, then brings Robin (and the operator) back and asserts that Robin heals the cluster:
all 16384 slots assigned and no node in a fail state.

| Scenario | Injected fault |
| -------- | -------------- |
| Slot ownership conflict | Removes a slot from all nodes and reassigns it inconsistently to two different primaries. |
| Mid-migration slots | Leaves a slot in `migrating`/`importing` state across two nodes, simulating an interrupted resharding. |
| Primary → replica demotion | Flushes a primary's slots and forces it to replicate another primary. |

### Scale-up without replicas, pod 0 lost (`Label: chaos, scale-up`)

An ephemeral cluster without replicas, with 3 primaries, is scaled up to 4 under k6 load and the client
probe, and pod 0 is deleted as soon as the Redkey enters the `Rebalancing` substatus. The primary that is
lost takes its data with it, by design; the spec requires the cluster to recover (Ready, Healthy, the
requested topology, a client that can write and read) and every control key outside the slots of the lost
primary to survive, with the same check as the [ephemeral soak without replicas](#soak-without-replicas-ephemeral-label-chaos-soak).
It does not check the client limits.

It replays on purpose a state that the soak reached by chance: pod 0 comes back empty and does not know the
other nodes until the gossip reaches it, and Robin must not take it for the cluster. Robin read the membership
from it, and reset the live primaries (redkey-robin#121), and covered the slots of the lost primary and ran
`redis-cli --cluster fix` through it, so it took the slots of a live primary with no migration (redkey-robin#123).
It needs a Robin with both fixes.

### Scale-down without replicas, drained primary deleted (`Label: chaos, scale-down, persistent`)

A persistent cluster without replicas, with 4 primaries, is scaled down to 3 under k6 load and the client probe.
The atomic slot migrations are held in progress, and once the drain of `redis-cluster-3` has started its pod is
deleted with its grace period and held `Terminating` for 90 s by a finalizer, as a node drain whose pod takes long to
go: its Redis is down, Robin does not count it, and the StatefulSet does not create it again meanwhile. In the second
spec Robin is deleted with it. The specs require the StatefulSet to keep its 4 pods while the pod is held, since the
drained primary still owns slots; then the pod comes back on its volume, the drain ends, and they require the cluster
to recover with 3 pods, no atomic slot migration left on any node, every acknowledged write in the cluster, and the
client within the limits of an operation without replicas.

It replays run 50189982234: Robin completed the scale-down because the pods that answered were as many as the target,
and the slots of the drained primary were never served again (redkey-robin#144); the import that the drain had
started stayed for hours (redkey-robin#153). Both specs fail with a Robin without those fixes.

### Clusters with replicas (`Label: chaos, replicated`)

The scenarios above create ephemeral clusters **without replicas**. The `replicated` scenarios
(`test/chaos/replicated_*_test.go` and `drain_test.go`) cover clusters with `replicasPerPrimary > 0`:
ephemeral 3 primaries × 1 replica as the base, with a persistent (AOF on a PVC per node) variant and
a 2-replica variant. With `CHAOS_AVAILABILITY=on` (the `availability` input of the workflow, off by default) each of
them runs with `availability.readiness: clusterAware`, `availability.failoverOnShutdown` and a PodDisruptionBudget of
one pod, so a pod is not Ready while any shard of its cluster is degraded. They do
**not** use the disruptor: each spec injects a specific fault at a
known moment, so a failure tells which transition broke. The deterministic E2E specs in
`test/e2e/upgrade_*` keep covering the faults tied to one phase of a Rolling N+1 upgrade (a primary
deleted during the transfer, Robin restarted while the reserve syncs or the old pods are recycled);
these add the faults repeated or combined under load.

**The override of the clusters.** Every cluster of the suite carries a `spec.override` like the one that the chart
of a real deployment writes: a label and an annotation (`chaos.redkey.inditex.dev/override`) on the Redis pods and a
label on the Service (`ClusterOptions.BuildRedkey`). The faults then hit pods whose template went through the override
merge of Robin, which is where an override once dropped the annotation that Robin needs to recreate a crashed pod
(redkey-robin#242). The override of a spec, like the anti-affinity of the drains, is kept with it. The crash of a
replica of the ephemeral abrupt specs runs without any override (label `no-override`).

**What every spec checks.** The fixture writes 300 *control keys* (`ctl:*`, no TTL) and 60 000
ballast keys of 1 KiB before the fault, and waits until every replica holds the control keys. The
Redis configuration uses `volatile-lru` so the k6 load, which writes keys with a TTL, is evicted and
the control keys never are. While the spec runs, k6 drives load and a *probe pod* writes keys through
the cluster Service like a cluster-aware client. After each fault the spec requires:

- the Redkey `Ready` and `Healthy` (`WaitForChaosReady`);
- the roles read from every node's own `CLUSTER NODES`, never from StatefulSet ordinals: exactly the
  expected number of slot-owning primaries covering the 16 384 slots, each with exactly the expected
  replicas **linked** (`master_link_status:up`), no ghost nodes and no open slots; and the same slot
  range per shard when the number of primaries does not change;
- every control key served by the primaries **and** held by every replica;
- a client write and read through the Service;
- the client limits: what the probe saw while the fault was dealt with stays within the limits of the
  kind of fault (see [Client limits](#client-limits));
- that the fault was really injected: the pod has a new UID before the spec moves on.

The writes acknowledged during a fault are *not* required to survive an abrupt loss of a primary:
Redis replicates asynchronously, so that window exists in any Redis cluster. What the client may see
is bounded instead by the client limits: the specs log what the probe saw (`PROBE ...` and
`LIMITS ...` lines) and fail when it exceeds them.

| Label | Scenario |
| ----- | -------- |
| `ready` | **Ready cluster, 3×1 ephemeral.** A replica and then the primary of the same shard are deleted under load, with the redundancy recovered between them: the replica must take the shard. A primary is lost while Robin and the operator are down (they are scaled to zero together because the operator would restore Robin): Redis alone promotes the replica and Robin heals the recreated pod afterwards. Mixed faults: a replica, a primary, Robin and a replica, Robin and a primary, the operator and a primary, a replica and the primary of another shard, in a seeded random order with every kind once before any repeats. |
| `ready, persistent` | **3×1 persistent.** A primary and a replica are deleted and recreated on their PersistentVolumeClaims. The recreated primary may return before Redis starts a failover, so a promotion is not required: the claim is kept and the data recovered. |
| `ready, r2` | **3×2 ephemeral.** A replica and then, before it recovers, the primary of the same shard. The spec checks that the other replica was synchronized and the deleted one was not, so the faults overlap; the synchronized replica must take the shard and both replicas must be restored. |
| `scale-down` | **4→3 primaries, 1 replica.** Coordinated failovers first place two primaries on the ordinals the StatefulSet shrink removes; Robin must fail a kept shard over to a surviving replica. A probe requires that **no node that serves slots is ever flagged failing, terminating or gone**. Three cases: no fault; Robin restarted at the failover (the `FailingOver` substatus, or the first sign in the topology); Robin restarted while an atomic slot migration (ASM) is in progress. **A kept primary lost as the pods go** (`replicated, abrupt, scale-down`, ephemeral 4×1; #274, redkey-robin#224, run 51421631852): the shrink keeps the ordinals below 6, so the shard of pod 2 keeps its primary and loses its replica, pod 6, and the drained primary, pod 3, stays as a pod to take its place. Until that pod is attached and has synced, the primary has no copy, and an ephemeral primary lost then takes its slots with it (103 control keys in round 47 of the 4 h soak, which reached the moment by chance). The spec checks the layout, requests the scale-down, polls the substatus every 100 ms and kills pod 2 without grace as soon as it is `RemovingNodes`; every control key and a client must recover. The client limits are not judged. **A kept primary lost after the replica of a drained primary was pointed at it** (`replicated, abrupt, scale-down`, ephemeral 4×1; #285, redkey-robin#235): a failover puts the primary of shard {3, 7} on pod 7, which the shrink removes, and its replica, pod 3, stays. Robin points pod 3 at pod 2, which loses its replica, and until it has synced pod 3 holds the data of the drained primary with an offset from that stream, which the spec raises above the one of pod 6, the real replica. Pod 2 is killed as soon as pod 3 follows it: the takeover must promote pod 6, and every control key and a client must recover within the limits of an operation. |
| `scale-up` | **3→4 primaries, 1 replica.** The migrations are held in progress and a replica, and in another case the *source primary* of a migration, is deleted. Redis fails the source over to its replica and the orphaned migration completes against it. In another one a primary is cut off while the new pods start, and its replica has to take over before the partition is lifted. |
| `replicas` | **1→2→1 replicas per primary.** Robin is restarted while a new replica synchronizes; when the number goes back to 1 every shard must keep one synchronized replica, not only the right number of pods. |
| `replicas, r2` | **2→1 replicas per primary, 3 primaries.** A coordinated failover moves the primary of a shard onto a removed ordinal, so the shard has no pod that survives the shrink, and with Robin and the operator down the old primary is recreated empty. Robin must hand the shard to that empty pod by replication and a coordinated failover (redkey-robin#148): the slot ranges must not change and no node may list an atomic slot migration that the operation started. It replays run 50189930533, where the shard was drained with a rebalance that also moved slot 0 to another shard. **A shard with no surviving pod and no empty pod** (ephemeral and persistent; redkey-robin#195, run 50646392891): with Robin and the operator stopped, the primary of a shard moves onto a removed ordinal with a coordinated failover, a third pod on a removed ordinal joins that shard with `CLUSTER REPLICATE`, and the old primary takes its place in the shard the third one leaves, so that the shard is served by the three removed ordinals only and no pod is empty. When the operator is back and the change to one replica per primary is applied, a replica that another shard does not need must take the shard by replication and a coordinated failover: the slot ranges must not change, no atomic slot migration may be started by the operation, every control key must be served, and the scale-down must end (Robin used to log `Scale down cannot proceed without losing data` every 5 s with the Redkey in `ScalingDown`). In another one the primary of that shard is cut off, a replica on a removed ordinal takes over, and no slot may be migrated while the old primary still claims them (redkey-robin#267, run 53180440617). |
| `upgrade` | **Rolling N+1 upgrade.** A reserve pod deleted while it synchronizes (ephemeral), Robin restarted in the final handover of the shard served by the extra pods (persistent), and the Redis of the pod that takes each shard over crashed in place right after its failover, the final handover included (persistent, with one replica per primary and without replicas; redkey-robin#187): a loop in the container of the new primary waits for its promotion and crashes Redis at once, with the AOF rewrite that follows its full sync slowed down (`rdb-key-save-delay`) so that a failover before that rewrite ends would bring the pod back with the data from before the sync and lose the shard. The recorded partition never increases, the extra pods are added once, the upgrade record ConfigMap is gone at the end, and the slot ranges and keys are unchanged. **A change of the topology together with an upgrade** (3×1 to 4×1, ephemeral and persistent; 4×1 to 3×1; 3×1 to 3×2; all `replicated, upgrade`; redkey-robin#194): one update of the `Redkey` changes `primaries` or `replicasPerPrimary` and the image. Robin scales first, and it used to mark the configuration `Applied` when the scale finished, so the pods kept the old image with the Redkey `Ready`. The config must go through the scale (`ScalingUp` or `ScalingDown`) and then `Upgrading`, in that order, and the cluster must end with the requested topology, every Redis pod and the StatefulSet on the new image, no extra pod and no upgrade record left, every control key and a client that can write and read, within the limits of an operation. |
| `forced` | **A forced configuration recovers an upgrade that cannot start** (3×1, `replicated, upgrade, forced`). The upgrade is to an image that does not exist, so its extra pods stay in `ImagePullBackOff` and it stays in `Upgrading/AddingExtraNode`; the next change is sent with `redkey.inditex.dev/config-force-apply` in the same update (redkey-robin#42, redkey-operator#186). Five specs: the **original image** (ephemeral and persistent: the stuck config is `Superseded`, the forced one carries `config-forced` and is `Applied`, the StatefulSet is back to its size and image, no pod that served was restarted (same UIDs), the annotation is gone from the `Redkey`, and every control key and every write the probe saw acknowledged is in the cluster); **another valid image** (ephemeral and persistent: the undo is followed by an upgrade that runs to the end with the usual checks, and a persistent cluster reuses the PVCs the extra pods left, which are retained as in the product defaults); and **an upgrade that has moved shards** (ephemeral): a change forced while it synchronizes must wait, the upgrade is never `Superseded`, and the forced configuration starts after it ends. The report of no progress is asserted in two of the four specs that start from an upgrade that cannot start (the persistent one that forces the original image and the ephemeral one that forces another image): the update that starts the upgrade carries `spec.robin.config.reconciler.noProgressThresholdSeconds: 60` (redkey-operator#196, redkey-robin#140), the `Redkey` must show `Progressing=False/NoProgress` once the threshold has passed since the update and never before, with a message that says `Upgrading/AddingExtraNode` and names the extra pods in `ImagePullBackOff`, and the correction is forced after that. The other two force it at once, with the default threshold of one hour, because forcing does not depend on the report. Every spec requires `Progressing=True/Idle` once the cluster has recovered. |
| `abrupt` | **Abrupt faults** (see below): a crash, a pod killed without grace, an OOM kill and a network partition, on a Ready cluster, during a scale-up, a scale-down and an upgrade. **The takeover of a dead primary** (`replicated, abrupt`, ephemeral 3×1; redkey-robin#200, run 50688103446): when Redis does not elect the replica of a dead primary by itself (the upgrade sets `cluster-replica-no-failover`), Robin promotes the replica that holds the copy with `CLUSTER FAILOVER TAKEOVER`, and it must not promote a pod that was pointed at the dead primary and never connected to it, which has a higher offset from its own history as a former primary. The spec builds that state instead of racing the upgrade: the shard that dies is the one with the lowest `master_repl_offset` and the one that lends a pod the highest, whose offset is raised on purpose; with the operator and Robin stopped, the lent replica is reset to an empty primary, the primary that dies is killed and the reset pod is pointed at it. The pod that takes the shard over must be the real replica, and then the topology, the slot ranges, every control key and a client must recover. The client limits are not judged: the spec stops Robin on purpose. **The takeover with a replica of another shard pointed at the dead primary** (`replicated, abrupt, r2`, ephemeral 3×2; #267, redkey-robin#211, run 51038707146): a replica of another shard that was pointed at the dead primary a moment ago looks synchronized (it was connected, to its own primary) and keeps the offset of the stream of its own shard, which can be higher than the real replicas'. Robin promoted it, the real replicas flushed their copy to follow it and the shard was served with the data of another one (107 control keys in round 45 of the 4 h soak). The spec builds that state: the shard that dies is the one with the lowest `master_repl_offset` and the one that lends a replica the highest, whose offset is raised on purpose; with the operator and Robin stopped, the replicas get `cluster-replica-no-failover`, the primary that dies is killed and a replica of the other shard is pointed at it, and the spec checks that it is in the state of the bug (link down for some seconds and not `-1`, the replication ID of the other shard, no synchronization in progress). The pod that takes the shard over must be one of its real replicas, and then the topology, the slot ranges, every control key and a client must recover. The client limits are not judged. **A node that was reset while the rest of the cluster still lists it** (`replicated, abrupt`, 3×1, ephemeral and persistent; #262, redkey-robin#203, run 50814209152): Robin promotes a surplus replica to an empty primary with a `CLUSTER RESET SOFT` and a `CLUSTER MEET`, and when it stops between the two the node keeps its ID and knows only itself while the seed and the rest of the nodes keep listing it, so nothing met it again and `redis-cli` refused the cluster with `Nodes don't agree about configuration!` (a scale-up stayed in `Configuring` for 22 minutes). The spec builds that state instead of racing Robin: with the operator and Robin stopped, a replica is reset (soft) and not met, the spec checks that it lists only itself and that every other node still lists it, and then the operator and Robin start. Robin must meet the node again (it lists every node) and then the topology, the slot ranges, every control key and a client must recover. The client limits are not judged: a client that asks the isolated node for the slots gets none for as long as Robin is down. |
| `soak` | **Soak** (see below). |
| `drain` | **Node drains** (see below). |

To hold an ASM migration in progress the `scale-down` and `scale-up` specs use
`DEBUG ASM-FAILPOINT migrate-main-channel handoff-prep` (the clusters enable
`enable-debug-command`) and release it afterwards. A `redis-cli` that dies mid-task leaves the task
running inside Redis; the new Robin retries and finishes the drain once the stall is released.

#### Abrupt faults (`Label: chaos, replicated, abrupt`)

A node drain, and every fault above, deletes pods with their grace period: Redis gets time to shut
down. A crash, an out-of-memory kill, the loss of a node or a cut in the network do not give it that.
These specs inject them:

| Fault | How it is injected | What happens to the pod |
| ----- | ------------------ | ----------------------- |
| Crash | `DEBUG SEGFAULT` (the clusters enable `enable-debug-command` and turn off `crash-memcheck-enabled`: the fast memory test that Redis runs when it crashes is diagnostic only, and took 85 s in one of 33 crashes of run 52144523785, redkey-operator#282) | The kubelet restarts the container **in the same pod**: same IP. A persistent node reloads its AOF and its identity. On an ephemeral cluster Redis does not start again (the *restart guard* of Robin) and Robin recreates the pod, with a new IP: its replica takes the shard over with its data, instead of synchronizing from an empty node that came back at the same address. |
| Kill | The pod is deleted with a grace period of 0. The kubelet still runs a `preStop` hook on such a delete, so in a pod with one (the [availability settings](#clusters-with-replicas-label-chaos-replicated)) Redis is first shut down with `SHUTDOWN NOSAVE NOW FORCE`, which leaves the hook nothing to hand over. So it is in a persistent pod: a delete without grace removes the pod before its container has stopped, and the new one would read the append-only file while the previous Redis still acknowledges writes, which would be lost (1 of 202209 in a 4 h soak, redkey-operator#317). Kubernetes gives no guarantee against two pods with the same volume [after a force deletion](https://kubernetes.io/docs/tasks/run-application/force-delete-stateful-set-pod/). | The container dies without handing its shard over and the StatefulSet creates the pod again, with a new IP. |
| OOM kill | `maxmemory 0` and `DEBUG POPULATE` beyond the memory limit of the container | The kernel kills the container, which restarts in the same pod like a crash (and, on an ephemeral cluster, the pod is recreated). The spec refuses to run on a pod without a memory limit. |
| Partition | `iptables` DROP rules between the pod and the other Redis pods, and for the port of the cluster bus with any address, for four node timeouts (at least 20 s) | The pod keeps running and serving clients, but the cluster cannot reach it until the rules are lifted. |
| Hang (`Label: hang`) | `DEBUG SLEEP` of 10 minutes, run in the background of the container | Redis answers neither clients nor the cluster bus, while its pod stays Running and Ready (the readiness probe is a TCP check, which the kernel answers). The liveness probe (a `PING`, redkey-robin#147) restarts the container in about a minute: a persistent node comes back in the same pod, and on an ephemeral cluster the restart guard keeps Redis down and Robin recreates the pod. |

Where they run (each on a replica and on a primary unless it says otherwise):

- **Ready cluster, ephemeral:** the four faults, a hang of a primary, and one spec with every fault but the hang on a
  replica and on a primary once, in a seeded random order. The replica must take over the shard of a primary that
  was lost.
- **Ready cluster, persistent:** the four faults and a hang on a primary, and the crash and the kill on a replica.
  A persistent node keeps its identity and its volume, so it may come back before the cluster starts
  a failover: a promotion is not required, the data and the roles must be right afterwards.
- **Scale-up:** each fault on the source primary of a migration, while the rebalance is held in
  progress.
- **Scale-down:** a kill and a crash of a primary of a kept shard that is being moved from an ordinal
  the shrink removes.
- **Upgrade:** each fault on a reserve pod while it synchronizes, and a hang of the old primary of a shard right after
  the coordinated failover that hands its shard to the reserve, as in run 50189908213: a loop in the pod checks its
  role every 50 ms and blocks Redis as soon as it is a replica, because Robin recycles the pod a second or two after
  the failover. The upgrade must recycle it without waiting for it (redkey-robin#146).
- **Soak:** half of the faults it injects are abrupt and are drawn from these, the hang excepted.

They require the same as the other specs. They cannot require every acknowledged write to survive:
Redis replicates asynchronously, a persistent node fsyncs its AOF once a second, and a primary on the
wrong side of a partition accepts writes until it notices. They also prove that the fault was
injected the way it says: the pod has a new UID (kill, and a crash or an OOM kill on an ephemeral
cluster, where the pod is recreated), the previous run of the container ended with the `OOMKilled`
reason (OOM kill) or a non-zero exit code (crash) on a persistent one, or another node flags the
isolated one as failing, or the isolated one flags another (partition), or Redis stops answering `PING` and, on a Ready
cluster, the kubelet records a failed liveness probe (hang). The kubelet sometimes restarts a container without reporting
how the previous run ended; the spec then takes the restart as the proof and logs a `NOTE`.

**The partition** is not a `NetworkPolicy`: on Kind (kindnet) it blocks new connections but not the
ones that are already open, and the cluster bus keeps its connections open. The rules are applied from
an *ephemeral container* with `NET_ADMIN` that shares the network namespace of the pod and lifts them
by itself when it ends (and when it dies). The addresses are the ones of the Redis pods that run at that moment; the
rule for the port of the cluster bus (16379) cuts the pod off from the ones created later too, as those of a scale-up:
one of them that could reach it, and that had received slots, did not vote it failed, and its replica never took the
shard over (#311, run 53065791230). It uses the k6 image, which installs `iptables` when it is
built, so nothing is installed while the specs run and they run the same wherever the cluster is. When
the pods cannot be partitioned (the cluster does not allow `NET_ADMIN` in an ephemeral container, or
the node has no netfilter) a short trial partition finds out, the output says why (`PARTITION not
possible`), the partition specs are skipped and the soak does not draw partitions.

The effect of a partition is looked for with the `CLUSTER NODES` of every Redis pod (one `exec` each,
every second) and with what the nodes logged, from when the rules are applied until the partition has
lasted its length plus 10 s: another node lists the pod as failing, or the pod lists another as failing
(`PARTITION <pod>: the effect showed <t> after it was applied`). A pod that is replaced or reset
meanwhile leaves nothing to prove. The specs fail when nothing shows. The soak does not: it logs a `NOTE`
and counts them (`SOAK partitions: N injected, M that nothing flagged`), because on a loaded runner a
detection that comes late is not a defect of Redkey, and it fails only when more than half of at least
four partitions showed nothing, which means that the fault is not being injected.

#### Client limits

The probe pod writes a key about every 50 ms through the Service, like a cluster-aware client: it
starts from a node that reports `cluster_state:ok` and picks another one after an error. It looks for that
node among the addresses of the headless Service, which also publishes the pods that are being deleted; once
the network of one is gone a connection to it is dropped rather than refused, so the search gives up on an
address after a connection timeout of 300 ms (about 0.6 s in all). With the 2 s bound of the command that it
used before, each dead address that it tried added 2 s to the time without an acknowledged write (#239). It records
each write in a file of the pod, which the specs read a piece at a time, and not only in its container
log: the kubelet rotates that at 10 MiB, about 2.6 hours of writes, and a soak of three hours saw only
its last 25 minutes (#206). A history that does not start at the first write fails the spec. After each
fault or operation, the spec compares what the probe saw between the start of the fault and the
recovery with the limits of that kind of window:

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| A replica, Robin or the operator deleted, or an operation in which no primary is lost (a scale-down, a change of replicas, an upgrade) | 0.5 node timeouts | 4, plus 2 per fault | 3 |
| An abrupt fault on a replica (a crash, a kill, an OOM kill, a partition) | 1 node timeout | 2, plus 2 per fault | 2 |
| A primary lost: alone, with Robin or the operator, with a replica of another shard, a node drain or a migration source; or a primary killed without grace | 3 node timeouts | 2, plus 26 per fault | 6 |
| Pods evicted from a cluster with the availability settings, whose primaries hand their shard over (the [node drains](#node-drains-label-chaos-replicated-drain)) | 1 node timeout | 1, plus 1 per fault | 2 |
| A primary whose container crashes or is OOM-killed (an ephemeral pod is recreated; a persistent one restarts in place) | 3 node timeouts | 2, plus 77 per fault | 10 |
| A primary cut off from the cluster (a partition), also the one that the reserve pod of an upgrade synchronizes from | 3 node timeouts | 2, plus 36 per fault | 6 |
| A primary whose Redis hangs (the liveness probe restarts it) | 4 node timeouts | 2, plus 12 per fault | 6 |
| An upgrade in which an abrupt fault hits the reserve pod that is synchronizing | 1.5 node timeouts | 2, plus 4 per fault | 2 |
| An upgrade in which the reserve pod that is synchronizing is deleted (three coordinated failovers, one of which can be slow once: 3.3 s in run 52095747618) | 1 node timeout | 4, plus 2 per fault | 3 |
| A replica and then the primary of the same shard, before the replica is back | 4 node timeouts | 2, plus 8 per fault | 6 |
| An upgrade or a change of the topology with no fault; the `forced` specs have a window of two operations (the undo of an upgrade that cannot start and the upgrade after it, or two upgrades in a row) and count one fault | 3 node timeouts | 8, plus 8 per fault | 6 |
| A change of the topology and an upgrade in the same update (a scale and then a rolling upgrade, one window of two operations) | 3 node timeouts | 20, plus 8 per fault | 6 |
| An operation of the soak with faults injected while it runs | 3 node timeouts | 24, plus 80 per fault | 36 |
| A whole soak | 3 node timeouts | 2.2 % of the writes | 36 |

The node timeout is the `cluster-node-timeout` of the cluster, read from a Redis node (5 s with
Robin's default), so the limits keep their meaning if it changes. A fault is each Redis pod deleted
in the window, and each failover election that expired in it (below). The probe's writes block for up to 5 s when a node does not answer, so the longest
time without an acknowledged write tends to come in steps of about 5 s: one step is a lost primary
being failed over, two are the worst case seen, and a third one is what the limits are there to
catch.

**Failovers of the window (#208).** Before it compares the probe with the limits, the spec counts the failovers that
the Redis pods logged in the window and prints them when there are any: `FAILOVERS <window>: N elections won, M
expired, K takeovers`. An election is won by the replica of a lost primary and by the reserve of an upgrade step (its
coordinated failover); a takeover is Robin promoting the replica of a dead primary (InditexTech/redkey-robin#164). The
line says whether a long gap had a lost primary behind it. An election that expired (`Failover attempt expired`, a
replica that was denied a vote because, to that primary, its master was still up) delays the failover of its shard
by twice the node timeout, and each one counts as one more fault for the writes that failed: in run 50177348049 a
partition during a scale-up of the soak failed 123 writes with an allowance of 104 for that reason. The gap is not
raised: two steps of 5 s are what it allows. The upgrade spec that cuts off the primary that the reserve pod
synchronizes from uses the writes of a partition and the recovery bounds of an operation: with those of an operation
(8 plus 8 per fault) it failed 9 to 17 writes in run 50189954209. The failed writes in a row of a primary whose
container crashes or is OOM-killed go from 6 to 10: they reached 6 of 6 in run 50509558389 and 5 of 6 in run
50564347445, and with the limit at 8 those 6 would still be 75 % of it, over the 70 % that the report flags. They count
attempts, not time, and the gap (15 s) and the failed writes bound the outage; a failover that does not happen fails
dozens of writes in a row. The other primary windows reached 4 of 6 at most.

**Calibration.** The limits of the rows without an abrupt fault come from five runs of the whole `replicated`
group on Kind (one node, four specs in parallel: 211 windows, 10 of them whole soaks) and five of the
node drains; those of the rows of the abrupt faults, from five runs of the `abrupt` group (24
specs and 5 to 12 windows of each kind per run) and, for the two soak rows, three runs of the soaks (six soaks).
They were measured on a development machine with 12 CPUs and 30 GB of memory, which is more than a GitHub
runner has (4 vCPUs and 16 GB), so they were adjusted with the runs of the whole suite on a hosted runner (#161):
three full runs and three soaks of two hours in `warn` mode (15 jobs and 543 windows of clusters with replicas) and,
once adjusted, two full runs in `enforce` on the same commit (8 jobs and 634 windows) and a third whose soak failed
on a limit (below). The writes that failed in a window with no primary lost went from 2 to 4, in one in which a primary
is lost from 16 to 26 per fault, in a crash or an OOM kill of a primary from 58 to 77 per fault, in a partition from
28 to 36 per fault and in an operation of the soak from 8 plus 40 per fault to 24 plus 80; the failed writes in a
row of the soak from 6 to 12, and of a window with no primary lost from 2 to 3. With those values no window with
replicas of those runs used more than 60 % of the limit of the writes that failed nor more than 67 % of the failed
writes in a row. The
gap, which comes in steps of 5 s, reached 75 % of the 15 s in the worst window: two steps are what the limit allows
and a third is what it is there to catch, so it is not raised.

**Validated on a hosted runner.** Two full runs in `enforce` on the commit `bf2c971` (`Chaos tests on demand`, the
default inputs: one hour per soak, `client-limits=enforce`, `limits-factor=1`) passed, jobs `replicas`, `noreplicas`,
`soak`, `soak-noreplicas` and `drain` in each, with no `LIMITS WARNING` and no window over a limit. The third run
failed in a soak with replicas: in the window of a change to two replicas per primary, a partition of a primary
lasted 20 s and its failover did not complete (a replica asked for the votes with an old epoch and was denied, and
the other was too far behind to take over), so the shard answered nothing for 18 s and 110 writes failed against the 96
that the window allowed. It is how Redis elects, not a defect of Robin, and it was seen once in about 1 000 windows; the
operation of the soak now allows 24 plus 80 writes per fault, which covers it.

A soak of two hours of an ephemeral cluster with replicas (run 50013670152) failed after 50 minutes on the failed writes in
a row of an operation of the soak: 15 against 12, in an upgrade with five faults whose gap was 10.2 s of the 15 s that are
allowed (68 %). The probe's writes block for 5 s when a node does not answer and fail at once when it answers
`CLUSTERDOWN`, so two blocked writes (the 10.2 s) were followed by a dozen quick failures before one succeeded: the
streak counts attempts, not time, and the gap already bounds the outage. The four other windows of that run with the same
gap had a streak of 2 or 3, and of the 91 operations of the two soaks of that day all had 4 or less except that one, so the
failed writes in a row of an operation of the soak go from 12 to 24 (the 15 seen is 63 %), and so do those of a whole soak,
which are the longest of any of its operations. The gap is not raised.

Run 50688103446 left two kinds of window at 75 % of their limit, above the 70 % of the calibration, without any over it (#259).
The streak of a scale-up of the soak was 18 against 24, with a gap of 10.2 s of 15 s (68 %) and 0.80 % of the writes failed
against 2.2 %: the same mechanism as the 15 above, two writes that block for 5 s followed by quick failures, and all the other
windows of the logs saved that have that limit had 8 or less, so the 15 and the 18 are the outliers and the next one can
exceed 24. The failed writes in a row of an operation of the soak and of a whole soak go from 24 to 36 (the 18 seen is 50 %);
the gap, which is what bounds the outage, is not raised. The four windows of a change of the topology together with an
upgrade, which are two operations back to back, failed 2, 2, 5 and 6 writes of the 8 of `LimitsOperation` (75 %, and the
same on Kind for the persistent variant), with a gap of 0.1 s to 0.3 s and never two in a row: isolated failures of the slot
migrations of the scale and the handovers of the upgrade, which add up. They have their own limits, with a base of 12 (the 6
seen is 50 %), and the windows of one operation keep the 8.

The three runs of the first gate (#261, the same commit, 12 more windows of that kind) failed 1 to 10 writes: 1, 2, 10 and 3
in one run, 1, 1, 5 and 7 in another, and 1, 1, 8 and 9 in the third, always isolated (a streak of 1, a gap of 0.5 s at most).
The worst used 83 % of the 12 and another 75 %, above the 70 % of the calibration: 12 was set with four windows, and what fails
grows with the shards that the scale moves and the upgrade hands over, in a window of minutes with thousands of writes. The
base is 20 (the 10 seen is 50 %). The gap and the failed writes in a row, which are what catch an outage, are not changed.
Run the workflow in `warn` mode on a new runner before enforcing it there and compare the `LIMITS` lines
with the values below, which are the worst seen on the hosted runners (all the runs above):

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| No primary lost | 0.6 s | 3 | 2 |
| A change of the topology together with an upgrade (two operations) | 0.5 s | 10 | 1 |
| A primary lost (a primary killed without grace included) | 11.2 s | 16 | 4 |
| A replica and then the primary of the same shard | 5.6 s | 3 | 1 |
| An operation of the soak | 10.8 s | 121 (with 5 faults; 110 with 2) | 18 |
| A whole soak | 10.8 s | 1.31 % | 18 |
| An abrupt fault on a replica | 1.3 s | 1 | 1 |
| A primary whose container crashes or is OOM-killed | 5.2 s | 46 | 4 |
| A primary cut off from the cluster | 0.3 s | 22 | 4 |
| An upgrade with an abrupt fault on the reserve pod | 2.1 s | 3 | 1 |
| The recovery of an upgrade that cannot start (`forced`, the undo: no pod that serves is touched; Kind) | 0.1 s | 0 | 0 |
| A forced upgrade after an upgrade that cannot start (`forced`; Kind) | 0.2 s | 4 | 1 |
| An upgrade and the forced change that waited for it (`forced`, two upgrades in a row; Kind) | 0.2 s | 4 | 1 |

When the output reports `LIMITS <window>: gap 5.1s of 15s, failed 3 of 10, streak 1 of 6`, it shows
how much of each limit that window used.

**Slower runners.** Set `CHAOS_CLIENT_LIMITS_FACTOR` to multiply every limit (for example `2`), and
`CHAOS_CLIENT_LIMITS` to `warn` to log the excess and let the spec pass (the line `LIMITS WARNING`),
or to `off` to skip the check. The default is `enforce`. To calibrate the limits of a new kind of
window, run it in `warn` mode a few times and read the `LIMITS` lines.

**What a breach leaves.** A job that passes leaves no logs, and the pods that were lost took theirs with
them, so when a window exceeds its limits (in `warn` and in `enforce`) the spec prints, before the
`LIMITS WARNING` or the failure, a `WINDOW DIAGNOSTICS` block with what is still there: the pods of the
cluster and whether each was replaced in the window or restarted, the log of Robin since the window began
(the last 120 lines), and, for each Redis pod, the lines of its log about the state of the cluster (state
changes, failures, failovers, address changes and warnings). The nodes that survived log when the cluster
state went to `fail` and back to `ok`, which says for how long the cluster refused writes, and Robin says
what it was doing meanwhile. A whole soak, which lasts an hour, does not print one: its windows do.

#### Control plane health

The cluster converging does not prove that Robin and the operator behaved: Robin recovers a panic in a
goroutine and goes on, and a container that crashes or is OOM-killed comes back by itself, so a spec
can pass over either. The specs therefore check, besides the cluster, that neither of them misbehaved:

- **No restart of its own.** No container of the operator pod or of a Robin pod has a restart count
  above zero, and none was last terminated with `OOMKilled`. The message names the pod, the container,
  the reason and exit code, and the last lines of the previous container's log.
- **No panic in Robin.** `redkey_robin_panics_total` (Robin's metric, read from its `:8080/metrics`
  through the API server) is zero for every component. The message gives the component and the count;
  the stack is in the log of Robin.

The check runs at the end of each recovery (`waitRecovered`, so after every fault, operation and round
of a soak with replicas), at the end of a spec of clusters with replicas (`finish`) and in
`verifyClusterHealthy`, which the specs of clusters without replicas call. A Robin pod that does not
answer (it is starting or being deleted) is skipped: the restart count still covers it. The check is
always enforced; `CHAOS_CLIENT_LIMITS` does not affect it.

A spec that deletes Robin or the operator on purpose (`DeleteRobinPods`, `DeleteOperatorPods`,
`ScaleRobinDown`, `ScaleOperatorDown`) checks them first, because the new pod starts with a clean
record and the evidence of the old one would be lost. A pod that Kubernetes deletes by itself (an
eviction, a drain) takes its evidence with it in the same way: a panic or a restart in the window in
which that happens is not seen.

#### End-of-spec invariants

Some defects leave no trace in what the client sees: an ASM task that Redis retries for hours, an
error that Robin logs and recovers from, a crash of Redis in a window that the probe rode out. So a spec
that passed checks, before its namespace is deleted, what the cluster and the logs of its namespace say
(#211):

- **No open ASM task.** No live Redis pod lists a task of `CLUSTER MIGRATION STATUS ALL` that is not
  completed, canceled or failed. The message lists the tasks.
- **Progressing is `True/Idle`.** The Redkey applies no configuration.
- **No `ERROR` line of Robin** outside an explicit allowlist (`AllowedRobinErrors` in
  `test/chaos/framework/invariants.go`), in any run of its container. Robin logs as an `ERROR` only what
  needs a person; a failure that it retries is a `WARN` (InditexTech/redkey-robin#174). The allowlist is
  empty: an entry is only for an error that Robin recovers from but still logs as an error, says why the
  line is expected and which issue lowers its level, and goes when that issue is closed.
- **No crash of Redis that no fault caused.** A crash report (`REDIS BUG REPORT`) in any run of a Redis
  container is a failure unless the client that crashed it ran `DEBUG` (the `crash` abrupt fault).

The first two wait up to two minutes for the last reconcile. The last two read the logs that the
[recorder](#reading-the-result) wrote, which is why the suite always records: without
`CHAOS_ARTIFACTS_DIR` it records into a temporary directory. A failed invariant fails the spec after
its namespace was cleaned up (or kept, with `CHAOS_KEEP_NAMESPACE_ON_FAILED`), with its recording and
diagnostics like any failure. `CHAOS_INVARIANTS=warn` logs the violations (`INVARIANTS WARNING`) and lets
the spec pass, to calibrate the allowlist; `off` skips the checks.

Every spec, failed or not, also prints the anomalies of its namespace, one `ANOMALY` line per kind:
the `WARN` and `ERROR` lines of Robin grouped by message (and by error for the errors, with the node
IDs, addresses and numbers replaced, and an error of several lines, such as the output of `redis-cli`, kept
on one line with its first and its last line, where `redis-cli` prints the reason), the crash reports of Redis (`crash`, or `crash (injected)`) and
the failed or canceled ASM tasks that the nodes keep (`task`). The summary of a job puts them together
(see [Reading the result](#reading-the-result)), so a run that passes shows what it hid.

**Slots given up with replicas (#301).** `Giving up the slots of a dead primary: no replica of it can take them
over` is how Robin recovers a shard that it lost. Without replicas that is every lost primary; with them it can mean
that data was lost, and only 300 control keys would tell. So a spec of a cluster with replicas in which Robin logs it
prints the full lines (`SLOTS GIVEN UP`, with the node and the slots) and keeps its recording, without failing: the
job uploads it even when it passes, and the summary lists the lines.

#### Recovery time

The client limits say what the clients saw; the recovery says how long the cluster took. Every
`waitRecovered` (after each fault and operation of the specs of clusters with replicas and of the soaks)
logs two lines:

```text
RECOVERY a primary redis-cluster-0: back 55.9s after the first fault, waited 41.9s (Ready 38s, roles 300ms, control keys 3.5s, client 100ms, control plane 0s)
REDUNDANCY primary redis-cluster-0: 52.3s from the first fault until every replica was linked again
```

- **`back … after the first fault`**: from the injection of the first fault of the window until the
  cluster is back. It is left out when the window had no fault (a scale or an upgrade without one).
- **`waited … (stages)`**: how long the spec waited for the recovery, and its stages, in the order the
  spec goes through them: the Redkey `Ready`, the roles with every replica linked, the control keys, a
  client that writes and reads, and the operator and Robin.
- **`REDUNDANCY`**: only for clusters with replicas. It is an **upper bound** of how long a shard was
  left without a linked replica: the roles are verified only once every replica is linked, so the shard
  cannot have been exposed for longer. In the window of an operation (a scale, an upgrade, a change of
  replicas) the first fault lands while the operation runs, so the number includes the operation itself:
  compare it with windows of the same kind, not with a fault on a Ready cluster. The node drains measure
  the exposure exactly.

Since #160 the recovery is bounded too, because a recovery that takes minutes can fail few writes and pass the
client limits, and a shard left with a single copy for as long is the number that says how likely a second fault is to
lose data.

- **The unit.** The bounds are counted in recovery units: the `cluster-node-timeout` (how long a node takes to be
  flagged as failing) plus the time a pod took to be Ready when the cluster was created (how long it takes to be
  replaced), at least 10 s. The spec logs it, `BOUNDS UNIT: node timeout 5s + pod Ready 14s = 19s`, so the bounds hold
  in a slower or a faster environment.
- **What is bounded.** Each kind of window has bounds for the three measures above, as a field of the same
  constants as the client limits, so `checkProbe` compares both with one call. A measure that the window does not have
  (no fault, or a cluster without replicas) is left out. The bounds of a window of faults are multiplied by the number
  of faults in it, because each one restarts the recovery; those of an operation are not.
- **What it prints.** `BOUNDS <window>: back 25.1s of 82.5s, waited 11.5s of 97.5s, exposure 23.1s of 82.5s`, and, when
  one is exceeded, the failure or, in `warn` mode, `LIMITS WARNING: the recovery from <window> took too long ...`.
  `CHAOS_CLIENT_LIMITS` (`enforce`, `warn`, `off`) and `CHAOS_CLIENT_LIMITS_FACTOR` apply to both.

| Window | Back | Waited | Exposure | Worst on the runner (back / waited / exposure) |
| ------ | ---: | -----: | -------: | ---------------------------------------------- |
| A replica deleted, or an abrupt fault on a replica | 8 | 6.5 | 8 | 82.8 s / 65.6 s / 80.8 s |
| A primary lost (deleted, killed, with Robin or the operator), or cut off from the cluster | 5.5 | 4.5 | 5.5 | 54.4 s / 42.1 s / 52.5 s |
| A primary whose container crashes or is OOM-killed | 8 | 5 | 8 | 82.8 s / 51.8 s / 81.1 s |
| A primary whose Redis hangs | 10 | 5 | 10 | 106.2 s / 37.8 s / 100.7 s (Kind, not yet on a runner) |
| An upgrade with a fault on the reserve pod | 13 | 12 | 13 | 133.8 s / 121.8 s / 132.1 s |
| An operation of a spec with a fault in it | 13 | 13 | 13 | 132.7 s / 131.7 s / 131.2 s (the upgrade with a reserve pod deleted: 123.8 s / 109.7 s / 122.1 s) |
| A scale-down in which a primary of a kept shard crashes | 4 | 4 | 4 | 34.5 s / 33.4 s / 33.2 s |
| An operation of the soak | 21 | 12 | 21 | 219.9 s / 122.3 s / 217.7 s |
| Without replicas: a primary lost | 4 | 2.5 | - | 38.5 s / 24.8 s |
| Without replicas: a container that crashes or is OOM-killed | 3.5 | 2 | - | 34.4 s / 14.6 s |
| Without replicas: a primary cut off from the cluster | 3 | 1.5 | - | 30.7 s / 10.4 s |
| Without replicas: an operation | 21 | 12.5 | - | 212.2 s / 129.5 s |

They were calibrated with the same runs as the client limits (#161: three full runs and three soaks of two hours on a
hosted runner, 15 jobs, in `warn` mode) so that no window used more than 70 % of a bound with the smallest unit
(15 s). The two full runs in `enforce` that validated the limits (8 jobs, 634 windows of clusters with replicas) used
no more than that either, except the scale-down in which a primary of a kept shard crashes: it took 2 min in the runs
of `warn` and 3 min 44 s in one of `enforce` (the Redkey was not Ready for 3 min 40 s). Robin waited about 90 s for
the address of the pod that it had deleted (redkey-robin#132); with that fixed, four runs on a hosted runner recover in
24.5 s to 34.5 s (a recovery unit of 19 s to 23 s), so its bounds are 4 units, which fail a return of the stall (5 to 8
units) and leave the worst run at 38 % to 45 %. The upgrade with a fault on the reserve pod takes two minutes because the
operation goes on after the fault, which is why it has the bounds of an operation. A shard without a
second copy for 80 s is what a replica that synchronizes takes in the soak, with its ballast.

#### Calibrating from the logs

The `LIMITS`, `RECOVERY` and `REDUNDANCY` lines of several runs are what the limits and the bounds are
calibrated with. `chaoslog` reads the logs of the jobs and does the count:

```shell
# The log of a job, while its run is still going (gh run view --log only works when the run is over)
gh api --allow-escape-sequences repos/InditexTech/redkey-operator/actions/jobs/<job id>/logs > soak.log

# What each kind of window used of each limit, the windows over a limit, and how long the recoveries took
go run ./test/chaos/hack/chaoslog soak1.log soak2.log full-replicas.log
go run ./test/chaos/hack/chaoslog -hot 0.5 -recovery=false soak1.log   # windows above 50 % of a limit; no recoveries
```

It prints three tables:

- **Client limits, per kind of window.** How many windows there were, the worst usage of each limit (gap,
  failed writes, failed in a row, as a percentage of the limit), how many used more than `-hot` (70 % by
  default, the convention of the calibration) and how many more than all of it, and the most faults that one
  of them had. The faults are only known for the windows of a soak, which prints them (`SOAK <window>: N
  faults during it`); for the others the column is a dash, which is not the same as no faults. The windows
  with the worst usage come first. Pod names and numbers of primaries are normalized, so the windows of
  the same kind are grouped.
- **Windows over a limit.** Each one with the faults injected in it (or a dash), which is what the limits
  of an operation grow with.
- **Recovery.** The median, the 95th percentile and the maximum of the time until the cluster was back,
  of what the spec waited and of the exposure of a shard without a linked replica, per kind of window.

A spec asks for the limits of a window with another description than the one it waits for the recovery
with (for example "replicas added with the primary of ordinal 0 deleted" and "the primary of ordinal 0
deleted while replicas are added"). The limits of a window are always checked right after its recovery,
so `chaoslog` gives them the name of the recovery that precedes them, and the two tables name a window
the same way. Limits with no recovery before them (the whole soak) keep their own name.

The log may have the timestamps that GitHub puts before each line and the colors of Ginkgo.

The summary of every job of the workflow has the same three tables for its own log, in a collapsed
section, so the data of a run is there without downloading anything.

#### Soak (`Label: chaos, replicated, soak`)

The scenarios above each inject a fault once. The soak keeps one cluster under k6 load and the client
probe for `CHAOS_SOAK_DURATION` (default 20 minutes) while **rounds of faults and operations follow
one another**, and requires the same checks after every round and after every fault inside it. It
runs on the ephemeral cluster and, as a second spec, on the persistent one (`soak, persistent`).
The kinds of round, in a seeded random order where each kind occurs once before any repeats:

- **faults:** two or three faults in a row on a Ready cluster, each recovered before the next. The
  kinds are those of the mixed spec: a replica, a primary, Robin and a replica, Robin and a primary,
  the operator and a primary, and a replica plus the primary of another shard;
- **scale:** a scale-up to 4 primaries and a scale-down back to 3. The slot ranges of the new
  topology become the baseline for the following rounds;
- **replicas:** one replica per primary to two, and back to one;
- **upgrade:** a Rolling N+1 upgrade to the other of two Redis images, alternating; the upgrade
  record must be gone when it finishes.

During every operation of a round, faults are injected at a steady, jittered cadence (a third of
`CHAOS_DISRUPTION_INTERVAL`, at least 15 s) until the operation completes, at most five per
operation. **A fault is injected only when every shard has a replica linked to its primary**, so
the soak never deletes the last valid copy of a shard: a pod is lost, the shard recovers, and only
then can another pod be lost. Faults on different shards can overlap. A round in progress always
finishes, so the spec can run past the duration, and it fails if it injected fewer than two faults.

**A victim that is being replaced is skipped (#265).** The fault is planned from the topology that was read when the cluster was ready for it, and the operation that runs meanwhile replaces pods on its own: an upgrade recycles the sources of its step and a scale removes pods. In run 50875555115 the soak chose to partition `redis-cluster-3` in the second in which the upgrade was recreating it, and the spec failed with `redis-cluster-3 is not part of the topology`. The soak checks that the victim is a running pod that is not being deleted (`framework.PodServing`) before it injects and, when the injection fails, again after it: a pod that is gone is a fault already, so it logs `SOAK: <pod> is being replaced, <fault> is skipped`, counts it (`SOAK faults skipped: N`, which the minimum of two faults does not count as injected) and goes on. The specs that choose their victim on purpose do not skip it, and fail.

**A crash or an OOM kill is not repeated on the same container within ten minutes.** The kubelet restarts a
container in place with a delay that doubles at every restart, from 10 s to 5 min, and forgets it after ten minutes
without a crash. Crashing the same persistent pod again and again, which a random draw does (a pod that restarted in
place is the same pod, with the same container), makes each recovery slower, and has nothing to do with what the system
under test does: on Kind, six crashes of one persistent primary in a row took 12.6 s, 22.9 s, 33.4 s, 1 min 4.8 s,
1 min 34 s and 2 min 55 s to be Ready, and in the soak of a persistent cluster without replicas of a full run on a
hosted runner the crashes and OOM kills of `redis-cluster-1` went from 15 s to 29 s, 45 s and 62 s, with 293 writes
failed against a limit of 292 (#199). When the draw picks a crash or an OOM kill of a pod whose Redis container
restarted less than ten minutes ago (`framework.AvoidRestartBackoff`), the soak injects a kill without grace instead,
which recreates the pod, and logs `SOAK: the Redis container of ... becomes a kill without grace`. The limits do not
change.

#### Soak without replicas (`Label: chaos, soak, persistent`)

The same kind of run for a **persistent cluster without replicas** (3 primaries, `replicasPerPrimary: 0`,
`soak, persistent` and **not** `replicated`, which means "with replicas"). Such a cluster has no
failover and a Rolling N+1 upgrade moves each shard through a temporary replica, so it is a different
code path from the one the soak above covers, and the older `load` scenarios never upgrade it or
inject faults in the middle of an operation. It runs for `CHAOS_SOAK_DURATION` too, in a job of its
own (`soak-noreplicas-persistent`).

- **Rounds:** faults, scale and upgrade, in a seeded random order (the replicas round does not apply).
- **Faults:** only primaries can be lost. A primary deleted, alone or with Robin or with the operator,
  and, for half of the faults, a crash, a kill without grace, an OOM kill or a partition of a primary.
  A fault is injected **only when every shard is served**: every pod answers, every node reports
  `cluster_state:ok` and the primaries own the 16 384 slots. So there is never more than one primary
  lost, and no fault is injected while the previous one is over.
- **After every fault and every round:** the same checks as the soak with replicas (the Redkey
  `Ready` and `Healthy`, the roles and the slot ranges, every control key and a client write and
  read), and the client limits below.
- **At the end:** every write that the client probe saw acknowledged is still in the cluster
  (`ACKED: N writes acknowledged, 0 missing` in the output), in an upgrade too. A persistent cluster
  must not lose data when a pod is lost: the pod comes back on its volume.
- **The reserve pod of an upgrade.** It is a replica of the shard that it receives, and Redis promotes
  a replica by itself when its primary is isolated or killed: the primary then drops the writes that it
  acknowledged in the meantime (up to a `cluster-node-timeout` for a partition), as with any asynchronous
  replica. Robin keeps the reserve from doing so in a persistent cluster without replicas
  (`cluster-replica-no-failover`, redkey-robin#130), so that the requirement above holds during the
  upgrade and the spec needs a Robin that includes it; with an older one the spec fails on those writes
  (redkey-operator#177 found it). When the spec fails, the message lists every lost write grouped by
  when it was acknowledged and the slots it belongs to, which are those of one primary.
- **`appendfsync always`.** Without replicas the AOF is the only copy of a shard, and a slot migration
  leaves the keys it moves only in the AOF of the node that received them. With `everysec` a node killed
  within a second of receiving them loses keys that their previous owner had already deleted, which is
  Redis's durability window and not what the soak is looking for. With `always` an acknowledged write
  survives a crash, so the spec can require all of them.

The client limits of this soak are their own, because a primary that is lost has no failover:
clients see the writes that fail while its pod is back, and how many depends on how it was lost.
The probe does not see a long gap, but a few steps of its 5 s timeout and, for a crash, an OOM kill
or a partition, tens or a hundred writes that fail. The writes in a row are not bounded in practice
(225): while a primary is lost the cluster answers `CLUSTERDOWN` at once and the probe's writes fail up to
fifteen times a second, so their number in a row measures how fast they fail and not how long, and the gap
is what bounds the outage (15 s at that rate).

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| A primary deleted or killed without grace, alone or with Robin or the operator | 3 node timeouts | 2, plus 28 per fault | 225 |
| A primary whose container crashes or is OOM-killed | 3 node timeouts | 2, plus 290 per fault | 225 |
| A primary cut off from the cluster (a partition) | 3 node timeouts | 2, plus 200 per fault | 225 |
| An operation (a scale or an upgrade) with faults injected while it runs | 3 node timeouts | 40, plus what the limit of each fault injected allows | 225 |
| A whole soak | 3 node timeouts | 10 % of the writes | 225 |

**Calibration.** Five runs of the spec in `warn` mode on Kind (one node, a soak of 15 minutes, two
runs at a time, on a development machine with 12 CPUs): 161 faults, 51 operations with faults in them
and five whole soaks. All five passed, with 58 843 writes acknowledged and none missing, and no window
used more than 70 % of any limit. The first run of the job on a hosted runner (4 vCPUs, a soak of an
hour, `warn`) passed too, but it used up to 74 % of the limit of a partition (113 writes, now 200 per
fault) and all of the allowance of a scale-down with one fault, which then was 70 writes per fault
whatever the fault was: an operation now allows 40 writes plus what the limit of each fault that it
suffered allows, which keeps all the 101 operations recorded, those of the runner included, under 60 %.
Three more soaks of an hour on a hosted runner, in `warn` mode (229 windows of the persistent cluster), used
no more than 59 % of any limit of the writes that failed and 41 % of the gap, and at most 6 writes in a row,
which was the limit then. The worst values seen on the development machine were:

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| A primary deleted or killed without grace, alone or with Robin or the operator | 5.3 s | 11 | 3 |
| A primary whose container crashes or is OOM-killed | 2.4 s | 154 (an OOM kill) | 4 |
| A primary cut off from the cluster | 0.4 s | 101 | 4 |
| An operation with faults injected while it runs | 5.2 s | 200 (an upgrade with 5 faults) | 4 |
| A whole soak | 5.3 s | 6.9 % | 4 |

The gaps come in steps of about 5 s, the timeout of the probe's writes.

**The writes that fail for a primary that is deleted or killed without grace come in two kinds** (redkey-operator#276). A client that blocks on the pod that is
gone waits for its dial timeout: a gap of 5 s and 1 to 3 failed writes, which is the 11 of the table. A client that fails fast has every write that lands on the
shard refused until the pod is back, about 3 s, which is one third of the writes of the probe (17 per second) and has no gap. In the seven 4 h soaks of a
persistent cluster without replicas on a hosted runner (175 windows of a primary killed without grace), 166 windows were of the first kind and 9 of the second,
with 7, 9, 10, 11, 11, 16, 16, 17 and 19 failed writes. The 16 per fault that the limit had was calibrated on the first kind and the soak of run 51566447511
failed on the 19, with a gap of 300 ms and the cluster back in 15.8 s: the limit is now 28 per fault, the worst seen with a margin of 1.5. How long the pod takes
is bounded by the recovery.

The cluster without replicas is not meant to be available the way one with replicas is, and this
soak does not claim otherwise: it checks that the cluster does not get stuck, that every shard comes
back and that no acknowledged write is lost.

#### Soak without replicas, ephemeral (`Label: chaos, soak`)

The same run on an **ephemeral** cluster without replicas (3 primaries, `soak` and neither
`persistent` nor `replicated`), in a job of its own, `soak-noreplicas-ephemeral`. What the
product is expected to do here is different, and the spec follows it:

- **A primary that is lost loses its data, by design.** Its pod comes back with a new node ID and no
  keys (the restart guard recreates a container that crashed), Robin forgets the lost node, gives its
  slots to the replacement, an empty primary, and the cluster is available again without the data of
  that shard. The rounds and the faults are those of the persistent soak (only primaries can be lost,
  one at a time, and only when every shard is served), and a partition is the exception: it keeps the
  node and its data.
- **After every fault and every round** the cluster has to converge: the Redkey `Ready` and `Healthy`,
  the expected primaries covering the 16 384 slots with no ghost nodes, and a client able to write and
  read. The shards do **not** keep their slot ranges (the lost primary's slots go to its replacement,
  and a rebalance moves others), so that check is not made.
- **The keys of the shards that were not hit must survive.** The 300 control keys may disappear only
  from the slots of a primary that was lost in the window: those it owned when the fault was planned
  and those that any of the surviving nodes says it owns until it is flagged failing or is gone. They
  are read from every survivor and not from one, because a rebalance or a scale may hand it slots as it
  is lost: the node that handed them over knows at once and the others learn it by gossip. A key gone
  from any other slot fails the spec (`keys of a shard that
  was not hit were lost`), and a scale or an upgrade that no fault hits may lose none. After the recovery of a window
  in a cluster that loses its data, the spec also waits until the slots are balanced (every primary owns the share of the
  cluster within the 2 % that Robin's health check tolerates, `framework.SlotsBalanced`): Robin rebalances after it has
  covered the slots of a lost primary, and a fault planned while it does hits a primary that is being handed slots,
  which are lost with it and were not in the ones that the fault was planned with, nor in the views of the
  survivors when the pod that Robin restarts forgets the victim first (redkey-operator#278: 17 control keys in run
  52095747618). That wait is **not part of the recovery**: it comes after `RECOVERY` is logged and its bounds are
  taken, and has its own line, `BALANCE <window>: balanced <t> after the recovery`, because the cluster is usable while
  the rebalance runs and the bounds were calibrated without it (redkey-operator#283: it made a `Robin and a primary`
  window take 40.7 s against a bound of 40 s). The spec logs
  which were lost (`LOST after <window>: N of 300 control keys, all in the slots of a lost primary`) and
  writes them again so that every window starts with all of them; otherwise, after a few faults, no key
  would be left to check.
- **Nothing is required of the acknowledged writes.** The ones of the lost shard are gone.

An ephemeral cluster takes longer to recover from a lost primary (Robin has to forget the node and cover
its slots, and an upgrade moves its shards through temporary replicas while pods are lost), so its limits
are its own. The operations are bounded by the fraction of the writes that fail, because how long they
take varies much more.

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| A primary lost (deleted, killed, crashed or OOM-killed), alone or with Robin or the operator | 5 node timeouts | 2, plus 150 per fault | 375 |
| A primary cut off from the cluster (a partition) | 3 node timeouts | 2, plus 200 per fault | 225 |
| An operation (a scale or an upgrade) with faults injected while it runs | 5 node timeouts | 50 % of the writes | 375 |
| A whole soak | 5 node timeouts | 30 % of the writes | 375 |

The writes in a row are the ones that the gap allows at the rate at which they fail with `CLUSTERDOWN` (up to
fifteen a second): 25 s for these limits and 15 s for the partition. A lower limit fails a run for how fast the writes
fail, as it did with the 60 in a row of a primary that was killed during a scale-down, an outage of 14 s that
was inside the gap.

**Calibration.** Six runs of the spec in `warn` mode on Kind (a soak of 15 minutes, three at a time, on
a development machine with 12 CPUs), all with the version of Robin that includes the fixes of
redkey-robin#119, which this soak found: an upgrade could stay blocked for ever when the pod that had just
taken a shard over was lost (3 of the first 5 runs; see the Robin changelog). All six passed, with 48
operations with faults and six whole soaks, and no window used more than 70 % of any limit. Six more soaks
on a hosted runner (three of two hours and three of one hour, `warn`, 663 windows, with the Robin of
redkey-robin#129) used no more than 62 % of the gap and 62 % of the writes that failed, and exceeded only
the failed writes in a row (6 was the limit; 60 in the worst case), which is why that limit is now what the
gap allows. The worst values seen on the hosted runner were:

| Window | Longest time without an acknowledged write | Writes that failed | Failed in a row |
| ------ | ------------------------------------------ | ------------------ | --------------- |
| A primary lost | 10.3 s | 85 | 9 |
| A primary cut off from the cluster | 0.5 s | 125 | 5 |
| An operation with faults injected while it runs | 15.4 s | 20.9 % of its writes | 60 |
| A whole soak | 15.4 s | 8.9 % | 60 |

#### Node drains (`Label: chaos, replicated, drain`)

These specs need more than one node, so they run in their own Kind cluster
(`test/config/kind-config-drain.yaml`: one control plane and seven workers) with
`make test-chaos-drain`; in the single-node cluster they are skipped. The cluster is created with
`pdb.enabled: true`, `pdbSizeUnavailable: 1` and a required pod anti-affinity override so each of
its six Redis pods has its own node, and the evictions go through the Eviction API (so the budget is
enforced) like `kubectl drain`. The drains run twice, whatever `CHAOS_AVAILABILITY` says: with the
availability settings (cluster-aware readiness and failover on shutdown), and as a baseline with the TCP
readiness, which only measures.

- **Drain of the node of a primary.** The first eviction must be allowed; the specs log how long the
  replacement takes to be Ready, how long until the cluster is redundant again and what the client saw.
  With the availability settings the replacement must be a synced replica once it is Ready, and the client
  may only be redirected (see [Client limits](#client-limits)).
- **A second drain right after the first, on another shard.** The first node is uncordoned (as an upgraded
  node would be) and a pod of another shard is evicted before the first replacement has synchronized. With
  the availability settings the budget must hold that eviction until the replacement is a synced replica
  (`DRAIN second eviction: the budget blocked it for ...`). The baseline waits for the replacement to be
  Ready, and logs whether the budget blocked the eviction or let it through while the first shard was not yet
  redundant (`DRAIN baseline second eviction: GAP ...`); it only requires recovery and no data loss.
- **A drain blocked by a shard that cannot synchronize.** The primary of a shard is told to wait 10 minutes
  before it sends a full synchronization (`repl-diskless-sync-delay`) and its replica is evicted, so the
  new replica stays without data. The budget must hold the eviction of a primary of another shard; after
  `readiness: tcp` it must accept it without any pod being restarted by the change, and the cluster recovers
  once the delay is restored. It needs no anti-affinity.

The same job runs the **placement** spec, which needs three schedulable workers: the Redis pods of a 3×1 cluster are
kept on three of them, two on each (node affinity and a topology spread), so that every replica can run apart from its
primary. No shard may have both copies on one node, after the cluster is created and after it is scaled up to 4
primaries, and the `NodePlacement` condition of the `Redkey` must be `True` with 3 primaries and report the node with
the majority of them with 4. It needs a Robin with redkey-robin#217.

#### Large datasets (`Label: bigdata, replicated`)

The other specs hold about 60 MB (60 000 keys of 1 KiB), which a replica synchronizes in a few seconds.
What depends on the size of the data (the full synchronization of a replica, the migration of slots,
the fork and its copy on write, the time that a shard stays without a second copy) takes longer on a
cluster that holds real data, and the specs of this variant make it long enough to be seen. They are
the same operations on the same fixture, with `CHAOS_BIGDATA_MIB` MiB **per primary** (256 by
default, 768 MiB in the cluster) written with `redis-benchmark`, and `maxmemory` and the memory limit
of the nodes follow the size (`maxmemory` 1.1 times the data plus 140 MiB for the load with TTL, and a
limit twice that, for the copy on write of the fork).

| Spec | What it does |
| ---- | ------------ |
| Replica deleted | Its whole shard is synchronized again from the primary, under load. |
| Primary deleted | The replica takes the shard over and the new pod synchronizes from it. |
| Upgrade | A Rolling N+1 upgrade: the reserve pods of each shard synchronize the whole shard. The time of each synchronization is logged (`BIGDATA upgrade, shard N: the reserve pods synchronized in <t>`). |
| Scale-up 3→4 | The slots that the new primary takes are migrated with their data. |
| Scale-down 4→3 | The slots of the removed primary are migrated away. The total of the data does not change. |
| Node drain of a primary | The node of a primary is drained through the Eviction API with the PodDisruptionBudget (the [node drains](#node-drains-label-chaos-replicated-drain) fixture). The replacement synchronizes a whole shard and is not Ready until it has, so the time that the drain specs print grows with the data. |
| Two consecutive node drains | A second drain, on another shard, as soon as the first replacement answers: with a large dataset the first shard is still synchronizing, and the budget holds the eviction. |

The node drains need the Kind cluster with seven workers, so they run in the `drain` job, with
`make test-chaos-drain LABEL='bigdata && drain'`.

The size is the data of each primary in a cluster of three, so when the cluster grows to four primaries
each holds less, and it holds the same again after it shrinks. The recovery timeouts are the regular
ones up to 256 MiB per primary and grow in proportion above it.

They are **not part of `level=full`** (nor of `make test-chaos` with no label), because they take
longer and need much more memory, and they run on their own: `make test-chaos LABEL=bigdata`, or
`level=bigdata` of the workflow. They log what they measured, and they do not enforce the
[client limits](#client-limits), which were calibrated with the regular dataset (the probe is logged
with `PROBE` as always):

- `BIGDATA <operation>: N MiB per primary (M MiB in the cluster), took <t>`;
- `RECOVERY` and `REDUNDANCY` as in [Recovery time](#recovery-time), where `REDUNDANCY` is the time
  until every replica was linked again, which is what grows with the size of the data.

They require what every spec requires, and also that **no Redis container was restarted**: the data and
the fork of a synchronization must fit the memory of the nodes.

The first measurements, on a Kind cluster with 256 MiB per primary on a workstation (a single run
of each spec, none enforced):

| Spec | Whole window | Replica linked again | Client |
| ---- | ------------ | -------------------- | ------ |
| Replica deleted | 1 min 24 s (35 s with 60 MB) | 1 min 4 s | 0 failed writes of 1 351 |
| Primary deleted | 1 min 47 s | 1 min 26 s | 3 failed of 1 551, longest 5.1 s without an acknowledged write |
| Upgrade | 2 min 48 s | each shard synchronized in 13 to 16 s | 2 failed of 2 698 |
| Scale-up | 46 s | | 2 failed of 744 |
| Scale-down | 57 s | | 0 failed of 885 |

The memory is what limits the size. At 256 MiB, six pods hold 1.5 GiB of data, plus the two pods of
the reserve of an upgrade and the fork of every synchronization; a hosted runner (4 vCPUs and 16 GB)
fits that, and 1 GiB per primary needs a machine with more memory (`CHAOS_BIGDATA_MIB=1024`
locally, or the `bigdata-mib` input of the workflow).

## How to run

The chaos suite needs a Kubernetes cluster plus the operator, Robin and k6 images. By default it
uses an isolated Kind cluster named `redkey-operator-test-chaos`.

```shell
# 1. Build the k6 load-generator image (xk6 + xk6-redis, versions pinned in test/chaos/k6.Dockerfile).
#    Only needed once / when it changes.
make k6-build

# 2. Run the chaos suite. This creates the Kind cluster (if needed), loads the operator, Robin and
#    k6 images, installs the CRDs, and runs the tests.
make test-chaos \
  IMAGE_OPERATOR=localhost:5005/redkey-operator:dev \
  IMAGE_ROBIN=localhost:5005/redkey-robin:dev
```

Run only a subset of scenarios with a Ginkgo label filter via `LABEL`:

```shell
# Only the topology-corruption scenarios
make test-chaos LABEL=topology

# Only the no-purge load scenarios
make test-chaos LABEL=nopurge
```

```shell
# The scenarios for clusters with replicas (without the node drains)
make test-chaos LABEL='replicated && !drain'

# One group of them
make test-chaos LABEL=scale-down

# The abrupt faults
make test-chaos LABEL=abrupt

# The clusters with replicas with the availability settings
make test-chaos LABEL='replicated && !drain' CHAOS_AVAILABILITY=on

# Only the soak, for an hour
make test-chaos LABEL=soak CHAOS_SOAK_DURATION=1h

# Only the soak of the cluster without replicas
make test-chaos LABEL='soak && !replicated' CHAOS_SOAK_DURATION=15m

# The node drains, in a multi-node Kind cluster created for them
make test-chaos-drain

# The same drains with a large dataset
make test-chaos-drain LABEL='bigdata && drain' (256 MiB per primary; opt in, no other filter runs them)
make test-chaos LABEL=bigdata
make test-chaos LABEL=bigdata CHAOS_BIGDATA_MIB=1024
```

The multi-node Kind cluster (one control plane and seven workers) needs the host's
`fs.inotify.max_user_instances` to be at least 512; the usual Linux default is 128. With less, the
kubelets of the workers fail to start (`inotify_init: too many open files` in their logs) and the
cluster creation fails while the workers join. Raise it with
`sudo sysctl -w fs.inotify.max_user_instances=512`, which is lost on reboot; to keep it, put it in a
file under `/etc/sysctl.d/`. When loading images into the eight nodes, `kind load docker-image` has
failed on one node with `device or resource busy`; loading the image again, or one node at a time
(`--nodes <node>`), works.

Prepare or tear down the Kind clusters explicitly:

```shell
make setup-test-chaos          # create the Kind cluster ahead of time
make cleanup-test-chaos        # delete the Kind cluster
make cleanup-test-chaos-drain  # delete the multi-node Kind cluster of the node drains
```

The upgrade scenarios move the cluster to `REDIS_IMAGE_UPGRADE` (default `redis:8.10-alpine`), so
that image must be available to the nodes.

## Running it on GitHub

The `Chaos tests on demand` workflow (`.github/workflows/chaos-on-demand.yml`) runs the suite on GitHub's hosted
runners, so anyone with write access can run it, against any Robin branch, tag or commit, without a
local Kind cluster. It only starts by hand: it takes hours, and the projects change too rarely for a
scheduled run to find what the checks of a PR have not.

Start it from the Actions tab (**Run workflow**, choosing the operator branch in *Use workflow
from*) or with the GitHub CLI:

```shell
# A change in Robin or in the operator, quickly: a handful of representative specs, in one job
gh workflow run chaos-on-demand.yml --ref main -f robin-ref=feature/my-branch -f level=smoke

# What a release needs: every spec, with the default hour of soak and the node drains
gh workflow run chaos-on-demand.yml --ref main -f robin-ref=<robin ref to release>

# Only the soaks (with and without replicas, ephemeral and persistent, four jobs, two hours each), or only the node drains
gh workflow run chaos-on-demand.yml -f level=soak -f soak-duration=2h
gh workflow run chaos-on-demand.yml -f level=drain

# The persistent soaks only, replayed with a seed
gh workflow run chaos-on-demand.yml -f level=soak -f label=persistent -f seed=1234

# The soak of the cluster without replicas only
gh workflow run chaos-on-demand.yml -f level=soak -f 'label=!replicated'

# A Robin branch and one area, without the soak or the drains
gh workflow run chaos-on-demand.yml -f robin-ref=feature/my-branch -f label=upgrade

# The operator branch under test is the one the workflow is started from
gh workflow run chaos-on-demand.yml --ref feature/my-operator-branch -f label=abrupt
```

| Input | Default | Description |
| ----- | ------- | ----------- |
| `robin-ref` | `main` | Robin branch, tag or full 40-character commit SHA. The `Plan` job resolves it to a commit, and every job builds that one. The operator is the one of the ref the workflow runs from. |
| `level` | `full` | What to run. `full` is every spec except the `bigdata` ones (the `replicas`, `noreplicas`, `soak-replicas-ephemeral`, `soak-replicas-persistent`, `soak-noreplicas-ephemeral`, `soak-noreplicas-persistent` and `drain` jobs, each on its own runner) and is what a release needs; `smoke` is a handful of representative specs in one job; `soak` (the four soak jobs) and `drain` run only those groups; `bigdata` runs the [large dataset](#large-datasets-label-bigdata-replicated) specs, in the `replicas` job. |
| `label` | *(empty)* | Optional Ginkgo label filter that narrows the level (`level && label`), combinable with `&&`, `\|\|`, `!` and parentheses (`upgrade`, `persistent`, `abrupt && !soak`, ...). Empty runs the level as it is. The labels are in [Labels and levels](#labels-and-levels), and `Plan` prints them when the filter selects no spec. |
| `soak-duration` | `1h` | How long each soak spec runs (`CHAOS_SOAK_DURATION`), up to `5h`: each soak spec has a job of its own, and `Plan` rejects a longer one, which would be cut by the timeout of its suite. The default of the suite itself, for a local `make test-chaos`, stays at 20 minutes. |
| `seed` | *(empty)* | `CHAOS_SEED`. Empty picks a random one, which every job prints at the start and in its summary; start the workflow again with it to replay the same faults. |
| `client-limits` | `enforce` | `CHAOS_CLIENT_LIMITS`: `enforce`, `warn` or `off`. |
| `limits-factor` | `1` | `CHAOS_CLIENT_LIMITS_FACTOR`. |
| `invariants` | `enforce` | `CHAOS_INVARIANTS`: `enforce`, `warn` or `off` (see [End-of-spec invariants](#end-of-spec-invariants)). |
| `bigdata-mib` | *(empty, 256)* | `CHAOS_BIGDATA_MIB`: MiB of data per primary of the `bigdata` level. |
| `availability` | `off` | `CHAOS_AVAILABILITY`: `on` runs every cluster with replicas with the availability settings (see [Clusters with replicas](#clusters-with-replicas-label-chaos-replicated)). |

A first job, `Plan`, validates the inputs and counts the specs that the filter selects (the level
narrowed by the label; a Ginkgo dry run, without a cluster). It starts one job for each group that
has specs, each on its own runner and cluster, so a group that has none is not run:

| Job | Specs | Cluster |
| --- | ----- | ------- |
| `replicas` | `<filter> && replicated && !soak && !drain` | Single-node Kind. The specs for clusters with replicas except the soak and the node drains, which have their own job, and, at `level=bigdata`, the [large dataset](#large-datasets-label-bigdata-replicated) specs. It is not the `replicas` label, which only selects the 3 specs that change the replicas per primary. |
| `noreplicas` | `<filter> && !replicated && !soak && !drain` | Single-node Kind. The older scenarios (`load`, `topology`) and the [scale-up that loses pod 0](#scale-up-without-replicas-pod-0-lost-label-chaos-scale-up), for clusters without replicas. They are a job of their own so that the two groups of scenarios take about the same time. |
| `soak-replicas-ephemeral` | `<filter> && soak && replicated && !persistent` | Single-node Kind. The [soak with replicas](#soak-label-chaos-replicated-soak) of an ephemeral cluster, apart from the rest so that nothing competes with it for the CPU, like every soak job. |
| `soak-replicas-persistent` | `<filter> && soak && replicated && persistent` | Single-node Kind. The soak with replicas of a persistent cluster. |
| `soak-noreplicas-ephemeral` | `<filter> && soak && !replicated && !persistent` | Single-node Kind. The [ephemeral soak without replicas](#soak-without-replicas-ephemeral-label-chaos-soak). |
| `soak-noreplicas-persistent` | `<filter> && soak && !replicated && persistent` | Single-node Kind. The [persistent soak without replicas](#soak-without-replicas-label-chaos-soak-persistent). |
| `drain` | `<filter> && drain` | Kind with 1 control plane and 7 workers. The workflow first raises `fs.inotify.max_user_instances` to 512 on the runner. At `level=bigdata` it runs the [node drains with a large dataset](#large-datasets-label-bigdata-replicated). |
| `smoke` | `<filter>`, with the `smoke` level | Single-node Kind. The only job of the `smoke` level: its specs are few and short, so they are not split by replicas. |

Robin is not checked out on the runner. `Plan` resolves `robin-ref` to a commit, and every job builds
the image with `docker build` from the Robin repository at that commit, giving its Dockerfile the
operator checkout as the named context it asks for. The code of the Robin ref only runs inside the
BuildKit sandbox, never on the runner (which could write to the cache of the default branch, and
CodeQL flags that as cache poisoning), and the three jobs build the same commit even if the branch
moves meanwhile. This is not `make docker-build` of Robin, which runs all its tests before building,
so the workflow does not run the tests of Robin: its own CI does. The image gets the commit as its
version, which the Robin pods report in their logs and in `redkey_robin_build_info`.

The specs of a group run one after the other. A job has 355 minutes (a hosted runner stops at 6
hours) and the suite 320 minutes of them (`CHAOS_TIMEOUT`). Measured on a runner in the first full
run (one process per job, a soak of 20 minutes per spec): the node drains took 4.5 minutes, the soak
45 minutes, and the 54 other specs, still in a single group, 3 hours and 47 minutes, 4.2 minutes
each on average. They were not spread evenly: the 43 specs for clusters with replicas took 1 hour and
45 minutes, and the 11 older ones for clusters without replicas 2 hours, 29 minutes of them a spec
that failed and waited until its limit (without it, 1 hour and 32 minutes). That is why the specs
are split in two jobs by replicas. The soaks have a job each, since #210 (below).

The second full run, at the default level (a soak of one hour per spec, `client-limits=warn`), took
**2 hours and 16 minutes** from start to finish, and every job passed:

| Job | Specs | Time of the specs |
| --- | ----- | ----------------- |
| `drain` | 2 | 9 minutes |
| `replicas` | 43 | 1 hour and 46 minutes |
| `noreplicas` | 11 | 1 hour and 47 minutes (none waited for its limit) |
| `soak` | 2 | 2 hours and 4 minutes (about 62 minutes each) |

The soak is the job that sets the time, and a job needs about 9 minutes more for the builds and the
cluster. The soak did not print any `LIMITS WARNING`, so the client limits, calibrated with soaks of
12 to 25 minutes, held for an hour.

The `soak-noreplicas` job was added after that run, with the persistent soak and then the ephemeral
one. Each spec lasts the soak plus the round in progress when the time is up and the setup (between 16
and 19 minutes for a soak of 15), so about 1 hour and 5 minutes with the default hour, and the job about
2 hours and 15 minutes with the build. That is what the soak job takes, so the time of a full run does
not change.

Since #210 each soak spec has a job of its own, named since #221 by both axes like the other groups
(`soak-replicas-ephemeral`, `soak-replicas-persistent`, `soak-noreplicas-ephemeral` and `soak-noreplicas-persistent`;
they were `soak`, `soak-persistent`, `soak-noreplicas` and `soak-noreplicas-persistent`, the names the runs above
show). The jobs are named by their group alone: the graph of a run cuts the names at about 22 characters, and a
`Chaos (…)` prefix made two soak groups look the same. Two soaks in a job took twice the soak plus the set-up, so a full run
with soaks of two hours took about 4 hours, and with three hours the second soak was cut halfway by the
timeout of the suite (`panic: test timed out after 5h20m0s`, run 50189982234). Now a full run takes about
the soak plus 15 minutes, and a soak can last up to 5 hours, the most that fits in the 320 minutes of the
suite with the set-up and the round in progress when the time is up; `Plan` rejects a longer
`soak-duration`. A soak that fails no longer takes the other one with it, and each has its own artifact.
A full run uses eight runners: running several at once can hit the limits of the build of the k6 image
(the Go modules it downloads), which made groups of four simultaneous runs fail.

The limits of the clients were calibrated on a machine with 12 CPUs running four specs at a time,
and a hosted runner has 4 vCPUs. If a run fails only on `client limits` that the change under test
cannot explain, start it again with `client-limits=warn` (the summary of the job lists the
`LIMITS WARNING` lines) or with a `limits-factor` above 1. The other checks, which are about data
and topology, do not depend on the runner.

### Labels and levels

The `level` input picks the group of specs and the `label` input narrows it. A spec carries several
labels, so the counts below overlap. `go run github.com/onsi/ginkgo/v2/ginkgo labels ./test/chaos/`
lists the labels of the suite, and the same filter works locally (`make test-chaos LABEL=...`).

| Axis | Label | Specs | What it selects |
| ---- | ----- | ----- | --------------- |
| Everything | `chaos` | 99 | Every spec: the suite carries the label. `level=full` and `make test-chaos` run it as `chaos && !bigdata`, 92 specs. |
| | `smoke` | 8 | A handful of representative specs, one per area plus one abrupt fault, a persistent cluster and a cluster without replicas. It is what `level=smoke` runs; see [the smoke level](#the-smoke-level). |
| Cluster | `replicated` | 82 | Clusters with replicas (one per primary), soak, node drains and large datasets included. |
| | `r2` | 6 | Two replicas per primary. |
| | `load` | 8 | The older scenarios for clusters **without** replicas, under k6 load. `purge` (4) and `nopurge` (4) are the same ones with and without purging the keys on a rebalance. |
| | `topology` | 3 | The older scenarios of a corrupted topology, for clusters without replicas. |
| Area | `ready` | 6 | Faults on a Ready cluster. |
| | `scale-up` | 7 | A scale-up interrupted by faults. |
| | `scale-down` | 9 | A scale-down interrupted by faults, with replicas and, persistent, without them. |
| | `replicas` | 6 | Changing the replicas per primary (1 → 2 → 1, and 2 → 1). |
| | `upgrade` | 20 | A Rolling N+1 upgrade with faults, and an upgrade together with a change of the topology. |
| Kind of fault | `abrupt` | 39 | Crash of Redis, kill without grace, OOM, network partition and hang. |
| | `hang` | 3 | The Redis of a primary hangs: on a Ready ephemeral and persistent cluster, and the old primary of a shard right after its failover in an upgrade. |
| Override | `no-override` | 1 | The only spec whose cluster has no `spec.override`: the crash of a replica of an ephemeral cluster. Every other cluster has one (see [Clusters with replicas](#clusters-with-replicas-label-chaos-replicated)). |
| Storage | `persistent` | 17 | Clusters with persistent volumes. |
| Duration | `soak` | 4 | The long runs of faults and operations: on an ephemeral and on a persistent cluster with replicas, and on a persistent and on an ephemeral cluster [without replicas](#soak-without-replicas-label-chaos-soak-persistent). |
| Environment | `drain` | 8 | Node drains: 2 with the availability settings, 2 as a baseline, 1 blocked by a shard that cannot synchronize and 2 with a large dataset (`bigdata`), and the placement of the replicas. They run in their own job, on the Kind cluster with 7 workers. |
| Size | `bigdata` | 7 | A replica, a primary, an upgrade, a scale-up, a scale-down and two node drains with a large dataset. Only `level=bigdata` and `LABEL=bigdata` run them; see [Large datasets](#large-datasets-label-bigdata-replicated). |

What to run when:

- **A change in Robin or in the operator, to know quickly whether something broke:** `level=smoke`
  (see below). It does not replace the area of the change: add `label=` to run that area.
- **A change in one area:** the default level with that label, for example `label=upgrade`. It runs
  only those specs, with no soak and no node drains.
- **A change in how a cluster without replicas scales or rebalances:** `label=nopurge` (or `load`).
  The smoke level has one of those specs, with purge; the no-purge ones take 12 to 29 minutes each and
  are what found the defects of that path.
- **A release, or a change that touches several areas:** `level=full`, which is every spec but the
  large dataset ones, with the soak at its default hour and the node drains as their own job.
- **A change that depends on how much data a node holds** (replication, the migration of slots, the
  memory of the nodes): `level=bigdata`, with `bigdata-mib` to change the size.
- **Only the soak or only the node drains:** `level=soak` or `level=drain`, and a label narrows them,
  for example `level=soak` with `label=persistent` for the persistent soaks, or with `label=!replicated`
  for the one without replicas.
- **Replaying a failure:** the same `seed`, `level` and `label` (the seed is printed at the start of
  every job). A seed only fixes the random faults, so a spec that failed for another reason may not
  fail again.

#### The smoke level

`smoke` is the quick question "does my change break something that chaos catches?": 8 specs, in one job on a
single-node cluster, without the soak and without the node drains. They are chosen to touch each
area once, on an ephemeral cluster with one replica unless it says otherwise:

| Area | Spec | Minutes |
| ---- | ---- | ------- |
| `ready` | a replica and then its primary are deleted under load | 2.5 |
| `scale-up` | a migration source is deleted during the rebalance | 2.0 |
| `scale-down` | Robin restarts around the failover that moves a kept shard | 1.5 |
| `replicas` | 1 → 2 → 1: the primary of ordinal 0 is deleted while the new replica pods start | 1.6 |
| `upgrade` | a Rolling N+1 upgrade finishes when a reserve pod is deleted while it synchronizes | 3.5 |
| `abrupt` | a primary crashes (it also covers the restart guard of the Redis container) | 2.5 |
| `persistent` | a primary and a replica are recreated on their volumes | 1.8 |
| `load` | continuous scaling and pod deletion under load, on a cluster without replicas | 5.3 |

The minutes are those measured in the first full run, so the specs take about 21 minutes and the job
about half an hour with the builds and the cluster. It is a signal, not coverage: an area that the
change touches deserves its own label, and `full` is still what a release needs. To change what it
runs, add or remove the `smoke` label of a spec (`smokeIf` does it for a spec generated in a loop).

### Reading the result

The summary of the `Plan` job says what the run is going to do: the seed, the Robin commit, the level, the
label and the filter, the specs of each group with what depends on the inputs (`soak: 2 specs, 1h each`,
`replicas: 5 specs, 256 MiB per primary`), and a *Configuration* section with the mode and factor of the limits
(`client-limits`, `limits-factor`: the client limits and the bounds of the recoveries), the soak duration
when a soak group runs and the data per primary when a group has bigdata specs. A value that was left empty is
shown with what the specs do then (`enforce`, 1, 20m, 256 MiB). It also gives the mode of the
[end-of-spec invariants](#end-of-spec-invariants) (`invariants`).

The summary of each job lists the Ginkgo result (`Ran N of M Specs`, the failed specs), the
operator and Robin commits, the seed, the limits, the soak duration in the soak jobs, the data per primary in the
jobs that run bigdata specs, the client limit warnings, the invariant warnings and, in the drain job, the
outcome of each second eviction. A collapsed section, *Client limits and recoveries per kind of window*,
has the tables of [Calibrating from the logs](#calibrating-from-the-logs) for that job, so a run that passes
leaves its data without anyone downloading its log; another, *Anomalies of the logs and windows close to a
limit*, groups the `ANOMALY` lines of its specs (how many times and in how many specs; what fails a spec
first) and lists the windows that used more than 70 % of a limit. To put several jobs together, give their
logs to `chaoslog` at once (`-report limits`, `-report anomalies`, or both by default).

When a job fails or is cancelled it uploads the artifact `chaos-<group>-<run id>` (kept for 14 days):

- `ginkgo.log`: the whole Ginkgo output, with the [diagnostics block](#diagnosing-failures) of each
  failed spec, which ends with the last 200 lines of the k6 load pod (the k6 summary: its progress
  and the `[K6_ERROR]` lines).
- `namespaces/<namespace>/`: the namespaces that failed specs left in the cluster (the workflow sets
  `CHAOS_KEEP_NAMESPACE_ON_FAILED`, so they stay while the following specs run) or that were running
  when the job was cancelled: `redkey-status.yaml` (the Redkey and RedkeyConfig status),
  `pods.txt`, `events.txt`, `pods-describe.txt`, `logs/<pod>.log` of the operator, Robin and Redis
  pods (and `<pod>.previous.log` when a container restarted) and `cluster-nodes/<pod>.txt`, the
  `CLUSTER NODES` that each Redis node reports.
- `namespaces/cluster.txt`: the nodes of the Kind cluster.
- `recordings/<namespace>/` (#207): what was recorded from the start of each failed spec, or of each spec
  that was running when the job was cancelled, while the end-of-job collection above only sees what is
  left: `logs/<pod>_<uid>_<container>_r<restarts>.log` of every container of every pod (operator, Robin,
  Redis, k6, client probe), one file per pod and container start, so the logs of a pod that was deleted
  or of a container that restarted are kept, each up to 64 MiB; `events.log`, every event of the
  namespace as it was seen (Kubernetes keeps them for an hour); and `snapshot/`, written when the spec
  failed and before any other diagnostic: the Redkey and RedkeyConfigs (`redkey.json`,
  `redkeyconfigs.json`), `pods.json`, `events.json` and, for every running Redis pod, `redis-<pod>.txt`
  with `CLUSTER INFO`, `CLUSTER NODES`, `CLUSTER MIGRATION STATUS ALL` and `INFO replication`, or, when
  its Redis does not answer `PING`, the `State` and the `wchan` of its `redis-server` process. The
  recording of a spec that passes is removed, except when Robin gave up slots in a cluster with replicas (see
  [End-of-spec invariants](#end-of-spec-invariants)): a job that passes uploads those alone, as
  `chaos-<group>-<run id>-recordings`.

`test/chaos/collect-artifacts.sh <dir>` writes the same files for the namespaces left in the cluster
of your `kubectl` context, which is also useful after a local run with
`CHAOS_KEEP_NAMESPACE_ON_FAILED=true`.

### Changing the workflow

A workflow can only be started by hand when it exists on the default branch. To try a change to it
before merging, make a throwaway branch (for example `trial/chaos`) and add a `push` trigger
limited to that branch in the workflow of that branch, so nothing has to be removed from the branch
of the pull request and the E2E workflow is not run again. With that trigger the inputs are empty
and their defaults apply (Robin `main`, level `full`, `enforce`), so narrow the level or the label
and set `CHAOS_SOAK_DURATION` to a few minutes in the same commit to avoid a run of hours. The inputs
of `workflow_dispatch` themselves can only be tried once the workflow is on the default branch.

## Environment variables

| Variable | Default | Description |
| -------- | ------- | ----------- |
| `IMAGE_OPERATOR` | `localhost:5005/redkey-operator:dev` | Operator image deployed (namespace-scoped) into each chaos namespace. |
| `IMAGE_ROBIN` | `localhost:5005/redkey-robin:dev` | Robin image used by the cluster spec. |
| `REDIS_IMAGE` | `redis:8.10` | Redis image for cluster nodes. |
| `K6_IMG` | `localhost:5005/redkey-k6:dev` | k6 load-generator image (built with the xk6-redis extension via `make k6-build`). |
| `CHAOS_ITERATIONS` | `3` | Number of fault-injection iterations per scenario. More iterations increase coverage and run time. |
| `CHAOS_SOAK_DURATION` | `20m` | How long each soak spec keeps the cluster under load and disruption, as a Go duration (`12m`, `1h`). |
| `CHAOS_SEED` | *(auto: Ginkgo random seed)* | Fixed RNG seed for reproducibility. The seed used is printed at suite start so a failing run can be replayed. |
| `CHAOS_K6_VUS` | `10` | Number of k6 virtual users generating load. |
| `CHAOS_CLIENT_LIMITS` | `enforce` | What a spec of the clusters with replicas does when the client probe saw more than its [limits](#client-limits), or a recovery took more than its [bounds](#recovery-time): `enforce` fails it, `warn` only logs `LIMITS WARNING`, `off` skips the check. |
| `CHAOS_CLIENT_LIMITS_FACTOR` | `1` | Number greater than 0 that multiplies every client limit and every bound of a recovery, for a runner slower than the one they were calibrated on (for example `2`). |
| `CHAOS_INVARIANTS` | `enforce` | What a spec that passed does when an [end-of-spec invariant](#end-of-spec-invariants) does not hold (an open ASM task, Progressing not `True/Idle`, an `ERROR` line of Robin outside the allowlist, a crash of Redis that no fault caused): `enforce` fails it, `warn` logs `INVARIANTS WARNING` and lets it pass, `off` skips the checks. The `ANOMALY` lines are printed in every mode. |
| `CHAOS_TIMEOUT` | `180m` (`120m` with `TEST_PARALLEL_PROCESS` above 1) | Time limit of the whole Ginkgo run, as a Go duration. Raise it when the soak lasts hours (for example `CHAOS_TIMEOUT=330m`). |
| `CHAOS_BIGDATA_MIB` | `256` | MiB of data on each primary of the [`bigdata` specs](#large-datasets-label-bigdata-replicated), in a cluster of three primaries. The recovery timeouts grow in proportion above 256. |
| `CHAOS_BALLAST_KEYS`, `CHAOS_BALLAST_SIZE` | `60000`, `1024` | Number of keys without TTL that the regular specs write before each spec, and the size of each value in bytes. |
| `CHAOS_AVAILABILITY` | `off` | `on` creates the clusters with replicas with `availability.readiness: clusterAware`, `availability.failoverOnShutdown` and a PodDisruptionBudget of one pod. The [node drains](#node-drains-label-chaos-replicated-drain) set their own. |
| `CHAOS_DISRUPTION_INTERVAL` | `30` | Base cadence, in seconds (jittered ±25%), at which the background disruptor deletes pods while active. The disruptor stays active until the cluster converges, so this must be larger than the single-pod recovery time; too low and the cluster never reaches a clean window and readiness never converges (the spec times out). |
| `CHAOS_DISRUPTION_REBALANCE_INTERVAL` | `120` | Slower cadence, in seconds, used once the cluster is structurally healthy and only a slot rebalance is pending. A rebalance is a multi-slot migration that any pod deletion aborts, so the disruptor slows down to give it a window to finish while still exercising disruption. |
| `CHAOS_KEEP_NAMESPACE_ON_FAILED` | *(unset)* | When set to a truthy value, the namespace of a failed spec is preserved instead of deleted, for post-mortem inspection with `kubectl`. Clean it up manually afterwards. |
| `CHAOS_ARTIFACTS_DIR` | *(unset)* | Absolute directory where the suite records, for each namespace, the logs of every container and the events from the start of its spec, and a snapshot of the cluster when the spec fails (see the `recordings/` [artifacts](#running-it-on-github)). The recording of a spec that passes is removed. Unset records into a temporary directory, which the [end-of-spec invariants](#end-of-spec-invariants) read; the suite prints where the recording of a failed spec is. |
| `TEST_PARALLEL_PROCESS` | `1` | Number of parallel Ginkgo processes. Each process runs a scenario in its own isolated namespace with a dedicated operator, so higher values require proportionally more cluster resources. |
| `REDIS_IMAGE_UPGRADE` | `redis:8.10-alpine` | Image the Rolling N+1 upgrade scenarios of clusters with replicas move the cluster to. |
| `LABEL` | *(unset)* | Ginkgo label filter (`load`, `nopurge`, `topology`, `replicated`, `drain`, `chaos`, ...). The `bigdata` specs run only when it names `bigdata`: any other filter gets `&& !bigdata`. |

## Diagnosing failures

When a spec fails, the suite prints a diagnostics block containing the cluster phase and conditions,
the pod inventory, and the last log lines of the operator, Redis, Robin and k6 pods. The whole logs of every
container from the start of the spec, its events and a snapshot of the cluster taken at the failure are in
`<dir>/<namespace>/`, under `CHAOS_ARTIFACTS_DIR` or a temporary directory (the suite prints where). Set
`CHAOS_KEEP_NAMESPACE_ON_FAILED=true` to keep the failed namespace alive and inspect it directly:

```shell
kubectl get redkey,pods -n <namespace>
kubectl exec -n <namespace> <redis-pod> -- redis-cli --cluster check localhost:6379
kubectl logs -n <namespace> -l control-plane=redkey-operator
kubectl logs -n <namespace> -l redkey.inditex.dev/component=robin
```
