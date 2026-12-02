<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# PVC cleanup policies

Persistent Redkeys have two independent, mutable policies:

| Field | Default | Scope |
| ----- | ------- | ----- |
| `deletePVCOnScaleDown` | `false` | Removed nodes, including scale-to-zero and temporary N+1 upgrade nodes |
| `deletePVCOnDeletion` | `true` | All remaining cluster PVCs when the Redkey CR is deleted |
| `deletePVC` | `false` | Deprecated global switch: `true` forces **both** policies, even if a specific policy is `false` |

With the defaults, scaling to zero preserves data, but subsequently deleting the CR
deletes its PVCs, even when the StatefulSet, Robin and RedkeyConfigs no longer exist.
These settings do not allocate storage for ephemeral Redkeys.

```yaml
apiVersion: redkey.inditex.dev/v1beta1
kind: Redkey
...
spec:
  ...
  deletePVC: false
  deletePVCOnScaleDown: false
  deletePVCOnDeletion: true
```

The effective policies are `deletePVC OR deletePVCOnScaleDown` and
`deletePVC OR deletePVCOnDeletion`. Changing only the deletion policy does not restart
Redis pods or trigger a rolling upgrade. A no-op RedkeyConfig revision may be created.
Robin still receives the effective scale-down policy as `RedkeyConfig.spec.deletePVC`;
it never decides the final deletion policy.

## Migration and compatibility

**Existing Redkeys also default to deletion enabled.** Before deleting an existing CR,
set `deletePVC: false` and `deletePVCOnDeletion: false` if its PVCs must survive.
Apply the updated CRDs first (Helm does not upgrade CRDs in `crds/`), then deploy
compatible Operator and Robin images. Before deleting or scaling an existing Redkey
to zero, verify that the CR has the PVC cleanup finalizer, the StatefulSet has
`whenDeleted: Retain`, and its PVCs no longer reference the StatefulSet under the old
policy. Robin normalizes existing StatefulSets without changing their pod templates.
Foreground deletion can start Kubernetes garbage collection before the Operator
normalizes legacy resources; the Redkey finalizer does not prevent that.

The Operator persists missing specific policies with their own defaults (`false`/`true`)
on every managed, non-deleting Redkey, including ephemeral and zero-primary CRs. It
preserves explicit values and the legacy field. A versioned
`redkey.inditex.dev/pvc-policies-version` annotation records this one-time initialization:
API-server read defaults alone are not proof that fields were stored.
Legacy `true` is not expanded into the specific fields; switching it off restores their
individual settings.

## Completed cleanup and the finalizer

Persistent Redkeys receive `redkey.inditex.dev/pvc-cleanup` before dependent resources
are created, regardless of either policy or the primary count. On CR deletion:

1. The Operator stops Robin and waits for its workload and pods to terminate.
2. It deletes the StatefulSet and waits for Redis pods to terminate.
3. If the **live CR's** effective deletion policy is enabled, it deletes all associated
   PVCs in the namespace, including retained scale-down/N+1 claims, and waits until
   they actually disappear.
4. It removes only its own finalizer. Ordinary resources still use owner references
   and Kubernetes garbage collection.

The StatefulSet always uses `whenDeleted: Retain`; `whenScaled` follows the effective
scale-down policy. Overrides cannot change either policy. Manually deleting only the
StatefulSet therefore retains its PVCs. When preserving PVCs, finalization also waits
for the StatefulSet controller to remove obsolete workload owner references before
deleting the StatefulSet. A PVC already marked for deletion cannot be rescued and
does not block Redis shutdown when preserving the remaining PVCs.

Cleanup errors are retried; they do not release the CR. A blocked Pod, unavailable
Operator/API server, or PVC protection/controller problem can keep the CR in
`Terminating` indefinitely. Resolve the cause and cleanup resumes. The Operator never
strips PVC/PV protection finalizers and has no automatic force-completion timeout.
Inspect Operator logs and the CR, Pods and PVCs when diagnosing a blocked deletion.
Manually removing the CR finalizer abandons the guarantee and can orphan PVCs.

Completion means **PVC disappearance**, not PV deletion or physical storage erasure.
The StorageClass/PV reclaim policy is not changed. A `Retain` PV can remain after
the CR has gone.

### Helm uninstall

Uninstall without waiting can succeed while the CR is still `Terminating`. To wait
for actual release-resource deletion, use:

```shell
helm uninstall <release> -n <namespace> --wait --cascade foreground --timeout 5m
```

If a PVC remains blocked, Helm times out, but cleanup continues; the timeout neither
cancels Kubernetes deletion nor removes finalizers. Helm's release record can already
be gone, so verify CR/PVC disappearance rather than relying on `helm list`.
Keep the Operator running until managed CRs have finished finalizing.

## Data on the PVC during a Rolling N+1 upgrade

On persistent clusters (`ephemeral: false`), a [Rolling N+1 upgrade](upgrade.md) recycles
one node at a time. Before a drained node's pod is deleted, Robin resets it to a pristine
empty master (`FLUSHALL`, `CLUSTER RESET HARD`, `FLUSHALL` and a synchronous `SAVE`). By that
point the node no longer owns any slots (its slots have already been migrated away), so its
remaining keys and cluster identity are stale. Persisting an empty dataset and a fresh
`nodes.conf` guarantees the restarted pod does not reload the pre-reshard data (from the RDB or
the AOF) nor rejoin under its old identity.

This affects only the per-node data written to the PVC during the upgrade — it does not
remove or recreate the PVC itself, and it does not affect data on nodes that still own
slots. Ephemeral clusters skip this step entirely.

## Reused ordinals with `deletePVC: false`

With both `deletePVC: false` and `deletePVCOnScaleDown: false`, the PVCs of the ordinals
removed by a scale-down are retained, so a later
operation that re-creates those ordinals remounts them: the extra (N+1) nodes of every Rolling N+1
upgrade, or the new nodes of a scale-up. Those volumes hold the identity the removed node persisted
in `nodes.conf` (often as a replica) and possibly stale keys. Robin detects such pods before
integrating them into the cluster (they are not cluster members but are not pristine either) and
resets them to pristine empty masters, so they join exactly like brand-new pods. See
[Retained PVCs of the extra nodes](upgrade.md#retained-pvcs-of-the-extra-nodes).

Scaling a cluster to zero and back with both settings false is different: every node remounts its
own volume and the whole cluster is restored from its persisted state, data included.

