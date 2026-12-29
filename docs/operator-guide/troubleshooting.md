<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Troubleshooting

The Redkey Operator is a complex piece of software. In some cases it can self-recover from service losses but in other cases a cluster administrator has to intervene. This document helps administrators how to solve failing clusters.

The first section describes [cluster failure scenarios](#cluster-failure-scenarios) and show to solve them.

The second section lists [commands](#cluster-manager-commands) used to solve the failures described in the first section.

## Cluster failure scenarios

### Openshift 3 does not support OLM and runs on an older kube-api version

Redkey Operator is deployed in a production intranet cluster, which runs on Openshift 3. Openshift 3 uses an old `kube-api` version which comes with `CRD apiextension v1beta1`. The solution is to [generate Openshift 3 CRDs](#generate-openshift-3-crds).

### Downgrade a failing operator

See [this thread](https://github.com/operator-framework/operator-lifecycle-manager/issues/1177) in the OLM repository.

To summarize, downgrading is not supported as of October 2020. OLM is designed to upgrade to the next version and downgrading is a form of upgrading. One issue that can come up is that CRs may have to migrated first before you can downgrade a CDR. If there are breaking changes downgrading may not be possible. The solution again is to upgrade to a newer version.

### A failing primary node did not rejoin the cluster

Run the [forget command](#forget-a-node) so all nodes forget about this failing primary. Now run the [check command](#check-the-cluster) to see if the new primary has rejoined correctly and then run the [fix command](#fixing-the-cluster) to fix the slot allocation.

### The cluster has slave node

If a slave node is present in a primaries-only cluster, ix this by running the [reset command](#reset-a-node) on the slave to reset its configuration, so it will become a primary. Now run the [check command](#check-the-cluster) to see if the new primary has rejoined correctly and then run the [fix command](#fixing-the-cluster) to fix the slot allocation.

### Nodes IPs are inconsistent

You can find the node IP information by running the [nodes command](#gathering-nodes-information). If the IPs are inconsistent run the [cluster meet](#cluster-meet) from a correctly configured node to the incorrect node.

### A Redis container is restarted (`Liveness probe failed`)

The kubelet restarts the `redis` container when Redis has not answered `PING` for about a minute (see
[Probes of the Redis container](../cluster-health-checks.md#probes-of-the-redis-container)). The events of the pod
show it:

```text
Warning  Unhealthy  pod/<cluster>-1  Liveness probe failed: redis does not answer PING within 4s: no reply
Normal   Killing    pod/<cluster>-1  Container redis failed liveness probe, will be restarted
```

In an ephemeral cluster the restarted container does not start Redis (it exits with 78 and logs that it was
restarted in place) and Robin deletes the pod shortly after, so it comes back as a new pod; in a persistent cluster
Redis starts again in the same pod. In both cases the replica of a primary takes its shard, and the cluster is
complete again once the pod is back. Nothing has to be done to recover.

To find out why Redis stopped answering, read the log of the container before the restart while the pod still
exists (in an ephemeral cluster, until Robin deletes it):

```shell
kubectl logs -n <namespace> <cluster>-1 -c redis --previous
kubectl exec -n <namespace> <cluster>-1 -c redis -- redis-cli slowlog get 10
```

Common causes are a command that blocks Redis for long (`KEYS`, `FLUSHALL` without `ASYNC`, the `DEL` of a very
large key, a long Lua script), a CPU limit that throttles the container, or a node under memory pressure. If the
workload has legitimate commands that block Redis for close to a minute, give the probe more time with an
[override of its thresholds](object-overrides.md#probes) rather than replacing it.

### An upgrade is stuck on a partition

During a [Rolling N+1 upgrade](upgrade.md) the cluster status stays `Upgrading` and the
`substatus.upgradingPartition` does not advance over several reconcile intervals. Robin logs why
it waits on every reconcile (`Rolling upgrade: waiting` with a `reason`, or `Rolling upgrade:
blocked`). The step in progress, with the pods the shard moves from and to, is in the
`<cluster>-upgrade-state` ConfigMap; do not delete it. Common causes:

- **A pod is not ready or not reachable.** Robin only acts when every pod of the cluster,
  regular and extra, is Ready. Check `kubectl get pods`.
- **A reserve pod was OOM-killed** while receiving the shard (`were OOM-killed` in the reason).
  The new pod template may not have enough memory for the shard's dataset: raise the memory
  limit in a new change, or delete the pod to retry.
- **A replica that never synced** — Robin waits for `master_link_status:up` and no sync in
  progress. Check `redis-cli -h <pod> INFO replication`; a replica stuck at
  `master_link_status:down` points to a connectivity or auth problem with its primary, or to
  `client-output-buffer-limit replica` cutting a long full synchronization under heavy writes.
- **A failover does not complete.** A coordinated `CLUSTER FAILOVER` needs the shard's primary to
  be reachable and a majority of primaries to vote. Check the [nodes command](#gathering-nodes-information)
  for nodes in `fail` state.
- **Two pods of the step claim the same slots** (`waiting for the cluster to agree on pod N, which has
  the highest config epoch` in the reason). The primary of the shard being upgraded is cut off from the
  other nodes and Redis promoted its replica, or a failover is in progress: both claim the slots of the
  shard until they can talk again, and then the cluster gives them to the pod with the higher config
  epoch by itself. Nothing has to be done; if the reason lasts, look for a network problem between the
  Redis pods (`cluster nodes` on each one shows which nodes it cannot reach). Robins before
  InditexTech/redkey-robin#152 reported this as `Rolling upgrade: blocked`.
- **The upgrade was started by Robin 0.2.x** (`cannot resume an upgrade started by an older Robin`
  in the logs, substatus `DrainingNode`, `MovingLastSlots` or `RollingUpdate` without the
  ConfigMap). Restore the previous Robin image until the upgrade finishes, then update Robin.
- **Blocked: a shard has more replicas than expected and no record.** A transfer was interrupted
  and the record was deleted. Robin does not guess which pods to recycle: restore the topology
  manually (each shard with `replicasPerPrimary` replicas) and Robin starts a new step.

Once the underlying cause is fixed, Robin resumes the recorded step on the next reconcile — no
manual status edit is required.

### An upgrade does not start (`Upgrading` for ever)

A change that recycles the pods (a new `image`, for instance) can be one that the cluster cannot apply: the most common
case is an image tag that does not exist. Robin starts the [Rolling N+1 upgrade](upgrade.md) by adding its extra pods with
the new pod template and waits for them to be Ready, and they never are. The pods that serve keep running with the
previous image and **no data has moved**, but Robin applies the configurations one at a time, so the change that corrects
the image waits (`Pending`) behind the one that cannot complete. Robin does not abandon an operation because it takes
long, so the cluster stays like that until you say what to do.

**How to see it.** The `Redkey` stays in `Upgrading` with the substatus `AddingExtraNode`, and the extra pods (the highest
ordinals) do not start:

```console
$ kubectl get rk redis-cluster -o wide
NAME            MODE      PRIMARIES   REPLICAS   EPHEMERAL   PURGEKEYS   STORAGE   DELETEPVC   PHASE         STATUS      SUBSTATUS         PARTITION
redis-cluster   cluster   3           1          true        false                 true        Configuring   Upgrading   AddingExtraNode   0

$ kubectl get pods
NAME                                   READY   STATUS             RESTARTS   AGE
redis-cluster-0                        1/1     Running            0          4m20s
...
redis-cluster-5                        1/1     Running            0          4m20s
redis-cluster-6                        0/1     ImagePullBackOff   0          94s
redis-cluster-7                        0/1     ImagePullBackOff   0          94s
```

After one hour without a change of the status, the substatus or the pods (the default; `spec.robin.config.reconciler.noProgressThresholdSeconds`
changes it per Redkey, see [Dynamic Configuration](dynamic-configuration.md)), the
[`Progressing` condition](../redkey-cluster-status.md#progressing-condition) is `False` with the reason
`NoProgress`, and its message names what the operation is doing and the pods that are not Ready and why:

```console
$ kubectl get rk redis-cluster -o jsonpath='{.status.conditions[?(@.type=="Progressing")]}'
{"message":"Upgrading/AddingExtraNode has made no progress since 2026-12-17T14:44:25Z; pods that are not Ready: redis-cluster-6 (ImagePullBackOff), redis-cluster-7 (ImagePullBackOff)","reason":"NoProgress","status":"False","type":"Progressing", ...}
```

The same condition is exported as the `redkey_status_condition` metric, so it can be alerted on (see
[Status condition metric](../observability.md#status-condition-metric)):

```promql
max by (namespace, name, reason) (redkey_status_condition{condition="Progressing", status="false", reason="NoProgress"} == 1)
```

This needs a Robin that includes redkey-robin#42. With an older Robin the condition is `Unknown` with the reason
`Reconciling` while the upgrade runs, and the mark below is ignored.

**How to recover.** Correct the change and ask for it to be **forced**, in a single update, so that the mark and the
correction go together. It is a one-shot, imperative annotation (see [Forced configurations](../architecture.md#forced-configurations)):

```shell
kubectl patch rk redis-cluster --type merge \
  -p '{"metadata":{"annotations":{"redkey.inditex.dev/config-force-apply":"true"}},"spec":{"image":"redis:8.10"}}'
```

The operator creates the `RedkeyConfig` of that change marked as forced and removes the annotation from the `Redkey`, and
Robin replaces the upgrade that cannot start with it: it puts the ConfigMap, the pod template, the Service and the
PodDisruptionBudget back as the last applied configuration left them, removes the extra pods and the upgrade record, and
applies the forced configuration the usual way. If the correction is the image the cluster already runs, as above, there is
nothing else to do and it is applied at once; with another valid image, a new upgrade starts. The pods that serve are
not restarted. Shortly after:

```console
$ kubectl get redkeyconfig -o custom-columns='NAME:.metadata.name,PHASE:.status.configPhase,FORCED:.metadata.annotations.redkey\.inditex\.dev/config-forced'
NAME              PHASE     FORCED
redis-cluster-3   Applied   true

$ kubectl get rk redis-cluster -o jsonpath='{.metadata.annotations}'
{"redkey.inditex.dev/pvc-policies-version":"1"}

$ kubectl get rk redis-cluster -o wide
NAME            MODE      PRIMARIES   REPLICAS   EPHEMERAL   PURGEKEYS   STORAGE   DELETEPVC   PHASE   STATUS   SUBSTATUS   PARTITION
redis-cluster   cluster   3           1          true        false                 true        Ready   Ready                0
```

Check that the `Redkey` is `Ready` and no longer has `config-force-apply`, and that the new `RedkeyConfig` has
`config-forced: "true"`. That mark is the record that the configuration was forced, and it lasts while it is the applied
one: the operator keeps only the latest applied `RedkeyConfig`, so it goes when the next change is applied.

**When it is not forced.** Robin only replaces an upgrade that has moved no data. If the upgrade has already started
to move shards (`SyncingReplicas`, `FailingOver`, `RollingUpdate`, `ReleasingExtraNodes` or `RemovingExtraNode`), or its extra
pods are Ready, or the operation is not an upgrade, the forced configuration **waits** behind it and is applied when the
one in progress finishes. Robin logs why each time it changes, and once the threshold has passed the message of `Progressing`
says it too:

```console
$ kubectl logs deploy/redis-cluster-robin | grep "forced configuration"
level=WARN msg="The forced configuration cannot replace the one that is in progress" forced=redis-cluster-6 inProgress=redis-cluster-5 reason="the upgrade has already started to move shards (SyncingReplicas)"
```

In that case fix the cause as described in [An upgrade is stuck on a partition](#an-upgrade-is-stuck-on-a-partition). The
table of [An upgrade that cannot start](upgrade.md#an-upgrade-that-cannot-start) lists what is replaced and what waits.

### A node drain waits: the Redis pods are not Ready

With `spec.availability.readiness: clusterAware`, a Redis pod is `Ready` only while the whole cluster is safe:
`CLUSTER INFO` is ok with every slot assigned, every primary with slots has its `replicasPerPrimary` replicas connected,
and the pod itself is synced. While a shard is degraded, **every** pod of the cluster is not `Ready`, so the
PodDisruptionBudget does not let any of them be evicted and a drain waits. That is the expected behavior: the pods are
`Ready` again when the redundancy is back.

The events of a pod say which condition fails:

```console
$ kubectl describe pod <pod> | grep "Readiness probe failed"
```

A message such as `the primary <id> has 0 connected replicas, it needs 1` points at the shard to look at. A drain that
waits for long usually means that a pod cannot be scheduled (no node with room, a node affinity or a topology
constraint) or that Robin cannot repair the cluster: check the pending pods and the logs of Robin.

If every Redis pod is running and its Redis answers, you can let the drain go on by switching to `tcp`, with which a pod
is `Ready` while its Redis answers:

```console
$ kubectl patch redkey <name> --type=merge -p '{"spec":{"availability":{"readiness":"tcp"}}}'
```

It restarts no pod and takes about a minute and a half to reach the pods. Evicting a pod of a degraded shard can lose the
service of that shard, and its data in an ephemeral cluster. Set `clusterAware` back once the drain is over. Editing the
ConfigMap `<name>-availability` by hand does not work: Robin restores it. It does not help while a pod is missing, for
example `Pending`: the budget allows one unavailable pod and that one is it.

#### If an operation is in progress

Robin applies configurations in order, so the change of `readiness` waits until the operation in progress finishes.

- **An upgrade stuck adding its extra pods** (for example, no node has room for them): force the configuration that
  switches to `tcp`, as [above](#an-upgrade-does-not-start-upgrading-for-ever). Robin undoes the upgrade, applies `tcp`
  and starts the upgrade again.

  ```console
  $ kubectl annotate redkey <name> redkey.inditex.dev/config-force-apply=true
  $ kubectl patch redkey <name> --type=merge -p '{"spec":{"availability":{"readiness":"tcp"}}}'
  ```

- **Any other operation** (an upgrade that has moved data, a scale): the annotation does not help. Delete the
  PodDisruptionBudget to let the drain go on:

  ```console
  $ kubectl delete pdb <name>-pdb
  ```

  The cluster has no protection from evictions until it is back, and **Robin does not recreate it by itself**. Once the
  drain and the operation are over, turn it off and on again, and check it with `kubectl get pdb <name>-pdb`. With Helm,
  a `helm upgrade` without changes does not recreate it.

  ```console
  $ kubectl patch redkey <name> --type=merge -p '{"spec":{"pdb":{"enabled":false}}}'
  $ kubectl patch redkey <name> --type=merge -p '{"spec":{"pdb":{"enabled":true}}}'
  ```

## Cluster manager commands

Below are a list of commands and code snippets for inspecting and repairing the cluster. Most commands use kubectl combined with the Redkey cluster manager tool. This tool is invoked with

```shell
redis-cli --cluster ...
```

For more information see the [Redis cluster tutorial](https://redis.io/topics/cluster-tutorial).

### Check the cluster

Check whether the cluster’s nodes are available and the slots are allocated properly.

```shell
kubectl exec -it [redis-pod-name] -- redis-cli --cluster check localhost 6379
```

#### Good Status - All 16384 slots covered

```shell
$ kubectl exec -it [redis-pod-name] -- redis-cli --cluster check localhost 6379
localhost:6379 (89617d3e...) -> 0 keys | 5461 slots | 0 slaves.
10.244.1.123:6379 (c0aa78d2...) -> 0 keys | 5462 slots | 0 slaves.
10.244.0.57:6379 (11d23d3c...) -> 0 keys | 5461 slots | 0 slaves.
[OK] 0 keys in 3 masters.
0.00 keys per slot on average.
>>> Performing Cluster Check (using node localhost:6379)
M: 89617d3e8895cc17d1062601d7ee892bc7bc45aa localhost:6379
   slots:[0-5460] (5461 slots) master
M: c0aa78d2c2e5aa21bb968886f6036e19065a5dd6 10.244.1.123:6379
   slots:[10922-16383] (5462 slots) master
M: 11d23d3c2cbac49201825415b38015c862313ec9 10.244.0.57:6379
   slots:[5461-10921] (5461 slots) master
[OK] All nodes agree about slots configuration.
>>> Check for open slots...
>>> Check slots coverage...
[OK] All 16384 slots covered.
```

#### Bad Status - Slots in incoherent state

```shell
$ kubectl exec -it [redis-pod-name] -- redis-cli --cluster check localhost 6379
localhost:6379 (89617d3e...) -> 0 keys | 5461 slots | 0 slaves.
10.244.1.123:6379 (c0aa78d2...) -> 0 keys | 5462 slots | 0 slaves.
10.244.0.57:6379 (11d23d3c...) -> 0 keys | 5461 slots | 0 slaves.
[OK] 0 keys in 3 masters.
0.00 keys per slot on average.
>>> Performing Cluster Check (using node localhost:6379)
M: 89617d3e8895cc17d1062601d7ee892bc7bc45aa localhost:6379
   slots:[0-5460] (5461 slots) master
M: c0aa78d2c2e5aa21bb968886f6036e19065a5dd6 10.244.1.123:6379
   slots:[10922-16383] (5462 slots) master
M: 11d23d3c2cbac49201825415b38015c862313ec9 10.244.0.57:6379
   slots:[5461-10921] (5461 slots) master
[OK] All nodes agree about slots configuration.
>>> Check for open slots...
[WARNING] Node localhost:6379 has slots in migrating state 1,2,3,4.
[WARNING] Node 10.244.0.57:6379 has slots in importing state 1,2.
[WARNING] The following slots are open: 4,2,1,3.
>>> Check slots coverage...
[OK] All 16384 slots covered.
command terminated with exit code 1
```

#### Bad Status - Missing slots

```shell
$ kubectl exec -it [redis-pod-name] -- redis-cli --cluster check localhost 6379
localhost:6379 (89617d3e...) -> 0 keys | 5460 slots | 0 slaves.
10.244.1.123:6379 (c0aa78d2...) -> 0 keys | 5462 slots | 0 slaves.
10.244.0.57:6379 (11d23d3c...) -> 0 keys | 5461 slots | 0 slaves.
[OK] 0 keys in 3 masters.
0.00 keys per slot on average.
>>> Performing Cluster Check (using node localhost:6379)
M: 89617d3e8895cc17d1062601d7ee892bc7bc45aa localhost:6379
   slots:[0],[2-5460] (5460 slots) master
M: c0aa78d2c2e5aa21bb968886f6036e19065a5dd6 10.244.1.123:6379
   slots:[10922-16383] (5462 slots) master
M: 11d23d3c2cbac49201825415b38015c862313ec9 10.244.0.57:6379
   slots:[5461-10921] (5461 slots) master
[ERR] Nodes don't agree about configuration!
>>> Check for open slots...
>>> Check slots coverage...
[ERR] Not all 16384 slots are covered by nodes.
```

### Gathering nodes information

For each pod list the status of each node: its role, primary or slave, whether it is failing, and which slots are allocated to it.

```shell
for pod in $(kubectl get pods -l redkey-cluster-name=[redkey-cluster-name] -o json | jq -r '.items[] | .metadata.name'); do echo "POD ${pod} NODES"; kubectl exec -it ${pod} -- redis-cli CLUSTER NODES  | sort; done
```

### Cluster meet

The cluster meet command makes a node join the cluster. This command should be run from a correctly configured pod to have it meet the node joining the cluster.

```shell
kubectl exec -it [redis-pod-name] -- redis-cli cluster meet [ip-new-node] 6379
```

To do cluster meet among all cluster nodes:

```shell
# File: ./redis-cli-meet-all-nodes.sh
# Example: ./redis-cli-meet-all-nodes.sh redis-cluster-mecprada-2
if [ -z "$1" ]; then
    echo "Usage $0 <redis-cluster>"
    exit 1
fi
cluster_redis=$1
echo "Meeting all with all nodes: " $cluster_redis

for pod in $(oc get pod -l redkey-cluster-name=$cluster_redis,redis.redkey.operator/component=redis -o json | jq -r '.items[].metadata.name'); do
    for ip in $(oc get pod -l redkey-cluster-name=$cluster_redis,redis.redkey.operator/component=redis -o json | jq -r '.items[].status.podIP'); do
        oc exec $pod -- redis-cli cluster meet $ip 3689
    done
done
```

### Fixing the cluster

Make sure all nodes agree about slots configuration.

```shell
$ kubectl exec -it [redis-pod-name] -- redis-cli --cluster fix localhost 6379
localhost:6379 (89617d3e...) -> 0 keys | 5460 slots | 0 slaves.
10.244.1.123:6379 (c0aa78d2...) -> 0 keys | 5462 slots | 0 slaves.
10.244.0.57:6379 (11d23d3c...) -> 0 keys | 5461 slots | 0 slaves.
[OK] 0 keys in 3 masters.
0.00 keys per slot on average.
>>> Performing Cluster Check (using node localhost:6379)
M: 89617d3e8895cc17d1062601d7ee892bc7bc45aa localhost:6379
slots:[0],[2-5460] (5460 slots) master
M: c0aa78d2c2e5aa21bb968886f6036e19065a5dd6 10.244.1.123:6379
slots:[10922-16383] (5462 slots) master
M: 11d23d3c2cbac49201825415b38015c862313ec9 10.244.0.57:6379
slots:[5461-10921] (5461 slots) master
[ERR] Nodes don't agree about configuration!
>>> Check for open slots...
>>> Check slots coverage...
[ERR] Not all 16384 slots are covered by nodes.

>>> Fixing slots coverage...
The following uncovered slots have no keys across the cluster:
[1]
Fix these slots by covering with a random node? (type 'yes' to accept): yes
>>> Covering slot 1 with 10.244.1.123:6379
```

Now run the [cluster check command](#check-the-cluster) again to see if the cluster is fixed.

### Reset a node

Perform a soft reset which resets the node config but keeps the node id.

```shell
kubectl exec -it [redis-pod-name] -- redis-cli cluster reset
```

### Forget a node

Have all nodes in the cluster forget a failing node. First get the node id via the [cluster nodes command](#gathering-nodes-information).

```shell
for pod in $(kubectl get pods -l redkey-cluster-name=[redkey-cluster-name] -o json | jq -r '.items[] | .metadata.name'); do echo "POD ${pod} NODES"; kubectl exec -it ${pod} -- redis-cli CLUSTER FORGET [node-id] | sort; done
```

If there is a set of disconnected or failing nodes they can forget all at once with the following script:

```shell
# File: ./redis-cli-forget-all-disconnected.sh
# Example: ./redis-cli-forget-all-disconnected.sh redis-cluster-mecprada-2
if [ -z "$1" ]; then
    echo "Usage $0 <redis-cluster>"
    exit 1
fi
cluster_redis=$1
echo "Forgetting disconnect in: " $cluster_redis
for pod in $(oc get pod -l redkey-cluster-name=$cluster_redis,redis.redkey.operator/component=redis -o json | jq -r '.items[].metadata.name'); do
    for node in $(oc exec $pod -- cat /tmp/nodes.conf | egrep '(fail|disconnected)' | cut -f1 -d" "); do
        oc exec  $pod -- redis-cli cluster forget $node
    done
done
```

### Generate Openshift 3 CRDs

Generate a CRD for the older kube-api version using operator-sdk command.

```shell
operator-sdk generate crds --crd-version=v1
```
