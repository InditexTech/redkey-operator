<!--
SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)

SPDX-License-Identifier: CC-BY-SA-4.0
-->

# Change Log
All notable changes to this project will be documented in this file.

Format is based on [Keep a Changelog](http://keepachangelog.com/).

## [Unreleased] - dd.mm.yyyy
### Added
- Separate PVC cleanup policies in the Redkey API and bundled Helm chart: `deletePVCOnScaleDown` defaults to `false` and `deletePVCOnDeletion` defaults to `true`. The legacy `deletePVC: true` still enables both. When cleanup on deletion is enabled, the operator keeps the Redkey CR terminating until its PVCs are gone; it does not wait for PV deletion (#135).
- E2E spec `persistence` (`test/e2e/persistence_config_test.go`) covering the persistence ownership: an ephemeral cluster gets a single `appendonly no` / `save ""` from Robin, a persistent cluster without persistence directives runs with the Redis defaults, and a persistent cluster switches AOF on → off → on through `spec.config` without repeated directives or data loss (#113).
- E2E specs `upgrade-swapped-roles` (`test/e2e/upgrade_swapped_roles_test.go`): a Rolling N+1 upgrade after a failover swapped the roles of a shard (ephemeral and persistent), and upgrades disrupted on a shard not processed yet and on one already upgraded (primary pod deletions on an ephemeral cluster; a pod deletion and a coordinated failover on a persistent one). They require every key to survive and the primaries to end on ordinals 0..P-1. They reproduce redkey-robin#92 and need a Robin version with its fix (#138).
### Fixed
- Operator memory no longer grows with the size of the cluster: the manager cache now only holds the Deployments, ServiceAccounts, Roles and RoleBindings labelled `redkey.inditex.dev/component=robin` (instead of every such object in the cluster) and strips `managedFields` from cached objects. On large clusters the previous behaviour caused the manager to be OOMKilled on startup. Robin objects missing the label are read from the API server and relabelled (#122).
### Changed
- Raise the default operator manager memory to `requests: 128Mi` / `limits: 512Mi` (`config/manager/manager.yaml`, and therefore the OLM bundle) (#122).
- Persistence directives are now owned by exactly one layer (requires the matching Robin change, which no longer forces `appendonly yes` on persistent clusters). Removed the redundant `appendonly no` / `save ""` from the ephemeral samples (`config/samples/{ephemeral,auth,replicas}`) and from the default `config` of `charts/redkey`. The E2E framework sets persistence explicitly on persistent clusters (`WithPVC` disables it, `WithPersistence` enables AOF) and no longer sets it on ephemeral ones (#113).
- Docs: the persistence parameters in `cluster-configuration.md` (who writes `appendonly`/`save`, Redis defaults, and changing persistence on a running cluster, including the standalone AOF caveat), the persistent example in `redkey-deployment.md`, the standalone storage notes, and `backup-configuration.md`, which wrongly stated that the operator configures RDB backups every 15 minutes (#113).
- Docs: `upgrade.md` explains how the Rolling N+1 upgrade restores the roles swapped by a failover (new section "Roles after a failover", with the manual workaround for Robin 0.2.2 and earlier) and that it never removes a node serving slots; `scaling.md` no longer states that the lowest ordinals are always primaries (#138).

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
