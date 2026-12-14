<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Change Log
All notable changes to this project will be documented in this file.

Format is based on [Keep a Changelog](http://keepachangelog.com/).

## [Unreleased] - dd.mm.yyyy
### Added
- `redkey_status_condition` operator metric: every condition on each Redkey's status as a state set (`namespace`, `name`, `condition`, `status` = `true`/`false`/`unknown`, `reason`), published even when the Redkey has no active RedkeyConfig (e.g. scaled to zero). It reflects the CR status only; the operator does not probe Redis. Series are replaced when a condition changes or disappears and removed when the Redkey is deleted (#134).
- "Scaled to Zero" and "Unhealthy" stats and "Condition Status by Type", "Scaled-to-Zero Redkeys" and "Redkey Conditions" tables in the Managed Redkey Fleet row of the reference operator Grafana dashboard. Existing fleet and config counts are unchanged (#134).
- `scale_from_zero` stage in `redkey_reconcile_stage_errors_total` (#134).
- Separate PVC cleanup policies in the Redkey API and bundled Helm chart: `deletePVCOnScaleDown` defaults to `false` and `deletePVCOnDeletion` defaults to `true`. The legacy `deletePVC: true` still enables both. When cleanup on deletion is enabled, the operator keeps the Redkey CR terminating until its PVCs are gone; it does not wait for PV deletion (#135).
- E2E spec `persistence` (`test/e2e/persistence_config_test.go`) covering the persistence ownership: an ephemeral cluster gets a single `appendonly no` / `save ""` from Robin, a persistent cluster without persistence directives runs with the Redis defaults, and a persistent cluster switches AOF on → off → on through `spec.config` without repeated directives or data loss (#113).
- E2E specs for Rolling N+1 upgrades on non-canonical layouts and under disruptions, which reproduce redkey-robin#92 and need a Robin version with its fix (#138):
  - `upgrade-swapped-roles` (`test/e2e/upgrade_swapped_roles_test.go`): upgrades after a failover swapped the roles of a shard (ephemeral and persistent, then a second upgrade), after scaling up primaries with replicas, and with two replicas per primary; and upgrades disrupted on a shard not processed yet and on one already upgraded.
  - `upgrade-disruptions` (`test/e2e/upgrade_disruptions_test.go`): the source primary deleted while the reserve syncs and the new primary deleted right after the failover, Robin restarted mid-upgrade (the upgrade resumes the same step), and continuous writes during the upgrade.
  - `scale-down-survivors` (`test/e2e/scaling_test.go`): a scale-down whose kept primaries sit on the ordinals the StatefulSet shrink removes; no slot owner may be flagged `fail`.
  They require every key (and every acknowledged write) to survive, identical slot ranges per shard, and the expected primaries and replicas by role.
- Chaos specs for clusters with replicas (`test/chaos/replicated_*_test.go`, `drain_test.go`; label `replicated`) (#138). They inject faults at known moments under k6 load and a client probe, and check the roles from each node's own view (never from ordinals), that every control key is served by the primaries and held by every replica, and that a client can write and read:
  - `ready`: replica then primary of a shard, a primary lost while Robin and the operator are down, mixed faults on Redis, Robin and the operator, a persistent cluster recreated on its PVCs, and overlapping faults on one shard with two replicas.
  - `scale-down`, `scale-up`, `replicas`: scaling interrupted by Robin restarts (at the failover of a kept shard and during an atomic slot migration held in progress) and by a replica or a migration source deleted; a scale-down never takes down a node that serves slots.
  - `upgrade`: a reserve pod deleted while it synchronizes, and Robin restarted in the final handover of the extra pods.
  - `soak`: rounds of faults, scaling, replica changes and upgrades with faults during each operation, for `CHAOS_SOAK_DURATION` (default 20m), on an ephemeral and a persistent cluster. A fault is injected only when every shard has a linked replica.
  - `drain` (`make test-chaos-drain`, multi-node Kind): evictions through the Eviction API with the PodDisruptionBudget and today's TCP readiness, measuring the interval between a replacement pod being Ready and the shard being redundant, and whether the budget lets a second eviction through in it.
- Client limits in the chaos specs for clusters with replicas (#140): each spec compares what the client probe saw (the longest time without an acknowledged write, the writes that failed and the failures in a row) with the limits of its kind of fault, relative to `cluster-node-timeout`, and fails when it exceeds them. The limits were calibrated with five runs of the whole group and of the node drains. `CHAOS_CLIENT_LIMITS` (`enforce`, `warn` or `off`) and `CHAOS_CLIENT_LIMITS_FACTOR` adjust them, and `make test` now also runs the unit tests of `test/chaos/framework` and `test/e2e/framework`.
- Abrupt faults in the chaos specs for clusters with replicas (label `abrupt`) (#141): a crash of the Redis process (`DEBUG SEGFAULT`), a pod killed without grace, an OOM kill of the container and a network partition (`iptables` rules applied from an ephemeral container that uses the k6 image, which now installs `iptables`; the specs are skipped, and the soak draws no partitions, when the cluster does not allow it). They run on a replica and on a primary of a Ready cluster (ephemeral and persistent), on the source of a migration of a scale-up, on a kept shard of a scale-down, on a reserve pod during an upgrade and in the soak, and prove the fault was injected the way it says. On an ephemeral cluster Robin does not start Redis again in a container restarted in place and recreates the pod (redkey-robin#99), so a crash or an OOM kill is followed by a pod with a new IP, which the specs wait for; a spec that crashes a primary while Robin and the operator are down checks that the replica is promoted by Redis alone with its data and the pod is recreated when Robin returns.
- `make test-chaos-drain` and `make cleanup-test-chaos-drain` for a multi-node Kind cluster (`test/config/kind-config-drain.yaml`), and `KIND_CONFIG` to choose the Kind configuration of `setup-kind`.
- `ReplicasLinked` health condition on the Redkey status (and its entry in `redkey_status_condition`): `True` when every replica is attached to the primary of its shard and its replication link is up, `False` while a replica is detached or following a stale address. It mirrors the Robin health report (#138).
### Fixed
- Health conditions of a Redkey that has completed scaling to zero (created at zero or scaled down) are now `Unknown` with reason `ScaledToZero` instead of keeping the last positive or negative observation from before the shutdown, which could fire misleading alerts (#134).
- A scale to zero is no longer reported as completed (`Ready=True/ScaledToZero`) while its RedkeyConfig failed, or while the operator cache has not yet observed a config that exists in the API server (#134).
- When a Redkey is scaled up from zero, its `ScaledToZero` conditions are replaced immediately with `ScalingFromZero` (`Ready=False`, `ConfigPending=True`), so a previous shutdown is never presented as confirmation of the new desired state while the new config is created (#134).
- Operator memory no longer grows with the size of the cluster: the manager cache now only holds the Deployments, ServiceAccounts, Roles and RoleBindings labelled `redkey.inditex.dev/component=robin` (instead of every such object in the cluster) and strips `managedFields` from cached objects. On large clusters the previous behaviour caused the manager to be OOMKilled on startup. Robin objects missing the label are read from the API server and relabelled (#122).
### Changed
- Conditions written by the operator on the Redkey status now carry `observedGeneration` (#134).
- The ServiceMonitors in the Helm chart (`metrics.serviceMonitor`) and in `config/prometheus` now set `honorLabels: true`, so fleet metrics keep the Redkey's own `namespace` label instead of `exported_namespace`. Queries relying on `exported_namespace` must be updated (#134).
- Alerts on health conditions must account for intentional shutdowns: select `status="false"` with value 1 for negative health, and exclude `reason="ScaledToZero"` from unknown-health alerts. Docs: new "Status condition metric" section in `observability.md`, lifecycle condition reasons in `redkey-cluster-status.md`, and the status after scaling to zero in `operator-guide/scaling.md` (#134).
- Raise the default operator manager memory to `requests: 128Mi` / `limits: 512Mi` (`config/manager/manager.yaml`, and therefore the OLM bundle) (#122).
- The Robin Deployment now sets `revisionHistoryLimit: 2` instead of the Kubernetes default of 10, so each Redkey keeps at most two old ReplicaSets after a Robin rollout. Existing Deployments are brought down to 2 on the next reconcile without restarting the Robin pod, and the operator reverts a manual change of the field. It is not configurable because `spec.robin.template` only overrides the pod template (#87).
- Persistence directives are now owned by exactly one layer (requires the matching Robin change, which no longer forces `appendonly yes` on persistent clusters). Removed the redundant `appendonly no` / `save ""` from the ephemeral samples (`config/samples/{ephemeral,auth,replicas}`) and from the default `config` of `charts/redkey`. The E2E framework sets persistence explicitly on persistent clusters (`WithPVC` disables it, `WithPersistence` enables AOF) and no longer sets it on ephemeral ones (#113).
- Docs: the persistence parameters in `cluster-configuration.md` (who writes `appendonly`/`save`, Redis defaults, and changing persistence on a running cluster, including the standalone AOF caveat), the persistent example in `redkey-deployment.md`, the standalone storage notes, and `backup-configuration.md`, which wrongly stated that the operator configures RDB backups every 15 minutes (#113).
- **Breaking:** Rolling N+1 substatus constants follow the shard-by-shard upgrade of Robin: `SyncingReplicas`, `FailingOver` (also used by scale-down) and `ReleasingExtraNodes` are added; `DrainingNode` and `MovingLastSlots` are kept only to recognize an upgrade started by Robin 0.2.x. Tooling that matches on substatus values must be updated (#138).
- Docs: `upgrade.md` describes the shard-by-shard Rolling N+1 upgrade (replication and coordinated failover, no slot migration), its client impact, how it resumes from the `<cluster>-upgrade-state` record, that roles come from the live topology, and the manual workaround for Robin 0.2.2 and earlier; `scaling.md` describes how scale-down keeps the shards on surviving ordinals; `redkey-cluster-status.md` and `troubleshooting.md` cover the new substatus values and the record (#138).

## [0.2.1] - 22.10.2026
### Added
- "Robin Version" stat in the Redkey Robin Grafana dashboard (Overview row), based on Robin's new `redkey_robin_build_info` metric, and a "Build Info Metrics" section in `docs/metrics.md`.
- Go native fuzz tests for `mergeMeta` and `needsNewConfig`, plus a `make fuzz` target.
- `--version` flag for the operator manager binary, printing the version and exiting.
- E2E tests for persistent clusters with `deletePVC: false`: two consecutive Rolling N+1 upgrades (with and without replicas), upgrade + scale 3→0→3 + upgrade, scale 3→0→3 restoring data (with and without replicas), scale 3→0→3 with `deletePVC: true`, and scale 3→1→3 reusing retained PVCs. The E2E framework gains `ClusterOptions.WithDeletePVC` and `ClusterOptions.WithPersistence` (keeps AOF enabled, which the default E2E config disables, so data really survives pod restarts).
### Fixed
- Bump `golang.org/x/net` to v0.61.0 to fix HTTP/2 vulnerabilities GO-2026-6603, GO-2026-6610, GO-2026-6611, GO-2026-6612 and GO-2026-6617.
- Configure the controller-runtime logger in the e2e suite to stop the `log.SetLogger(...) was never called` warning when setup exceeds 30s (#100).
### Changed
- Bump Go to 1.27.2, controller-runtime to v0.25.2, `k8s.io/*` to v0.37.1 and the remaining direct dependencies to their latest versions.
- Bump controller-gen to v0.22.0 (markers migrated to `+required`/`+optional`) and golangci-lint to v2.14.0.
- Pin envtest and the kind e2e/chaos cluster to Kubernetes 1.33 (production target) and bump kind to v0.33.0.
- The operator version is now injected at build time from the Makefile `VERSION` (`-ldflags -X main.version`, `dev` for plain `go build`) instead of the hardcoded `USER_AGENT_VERSION` constant; it feeds `redkey_operator_build_info` and the API client `User-Agent`.
### Removed
- Unused `RedkeyReconciler.createIfNotExists` helper and its dedicated unit test.
- `USER_AGENT_VERSION` check from the release workflow, and the unused `version-next`/`version-set` Makefile targets.
