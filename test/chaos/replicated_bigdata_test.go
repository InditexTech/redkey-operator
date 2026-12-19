// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// The bigdata variant: the same operations and faults as the specs for clusters with replicas, with a dataset
// of CHAOS_BIGDATA_MIB per primary (256 by default) instead of about 60 MB, so what depends on its size
// takes long enough to be seen: the synchronization of a replica, the migration of slots and the time a
// shard stays without a second copy. The specs carry the label bigdata, which make test-chaos and level=full
// of the workflow leave out (the suite itself carries chaos, so the label cannot be left off): they are run on
// their own (make test-chaos LABEL=bigdata, or level=bigdata of the workflow). They log how long each one took
// (BIGDATA lines, next to the RECOVERY and REDUNDANCY ones), do not compare what the client saw with the
// limits, which were calibrated with the regular dataset, and require that no Redis container was restarted:
// the dataset must not OOM kill it.

// scaleTimeoutsForDataset multiplies the recovery timeouts by what a dataset of perPrimaryMiB per primary needs
// (see framework.BigdataTimeoutFactor) and returns the function that restores them.
func scaleTimeoutsForDataset(perPrimaryMiB int) (restore func()) {
	factor := framework.BigdataTimeoutFactor(perPrimaryMiB)
	recovery, ready, replace := recoveryTimeout, chaosReadyTimeout, podReplaceBudget
	scale := func(d time.Duration) time.Duration { return time.Duration(float64(d) * factor) }
	recoveryTimeout, chaosReadyTimeout, podReplaceBudget = scale(recovery), scale(ready), scale(replace)
	return func() { recoveryTimeout, chaosReadyTimeout, podReplaceBudget = recovery, ready, replace }
}

// logBigdata logs how long an operation or a recovery took with the dataset of the spec.
func (fx *replicatedFixture) logBigdata(what string, start time.Time, perPrimaryMiB int) {
	GinkgoWriter.Printf("BIGDATA %s: %d MiB per primary (%d MiB in the cluster), took %s\n", what, perPrimaryMiB,
		perPrimaryMiB*framework.BigdataReferencePrimaries, time.Since(start).Round(100*time.Millisecond))
}

// expectNoRedisRestarts requires that no Redis container of the cluster was restarted: the dataset, with the
// fork of a synchronization, must fit the memory of the nodes. A pod that a spec deleted is a new pod.
func (fx *replicatedFixture) expectNoRedisRestarts() {
	GinkgoHelper()
	for _, p := range fx.topology().Pods {
		restarts, err := framework.RedisRestarts(ctx, k8sClientset, fx.ns(), p.Pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(restarts).To(BeZero(), "the Redis container of %s was restarted: the dataset must not OOM kill it", p.Pod)
	}
}

// logSyncTimes logs how long each shard of an upgrade spent synchronizing its reserve pods.
func logSyncTimes(steps []e2e.UpgradeStep, sequence int) {
	var active []e2e.UpgradeStep
	for _, s := range steps {
		if s.Sequence == sequence && s.Status == redkeyv1beta1.ClusterStatusUpgrading {
			active = append(active, s)
		}
	}
	for i := 0; i+1 < len(active); i++ {
		if active[i].Substatus == redkeyv1beta1.SubstatusUpgradeSyncingReplicas {
			GinkgoWriter.Printf("BIGDATA upgrade, shard %d: the reserve pods synchronized in %s\n", active[i].Partition,
				active[i+1].Time.Sub(active[i].Time).Round(100*time.Millisecond))
		}
	}
}

var _ = Describe("Chaos with replicas, larger datasets (3 primaries, 1 replica)",
	Label("bigdata", "replicated"), func() {
		var (
			fx            *replicatedFixture
			perPrimaryMiB int
			restore       func()
		)

		BeforeEach(func() {
			perPrimaryMiB = framework.BigdataMiB()
			restore = scaleTimeoutsForDataset(perPrimaryMiB)
		})

		AfterEach(func() {
			// The teardown fails a spec whose end-of-spec invariants do not hold; what was changed is restored anyway.
			defer restore()
			fx.teardown()
		})

		// newFixture creates the cluster with primaries primaries and the dataset, and starts the load.
		newFixture := func(prefix string, primaries int32) {
			GinkgoHelper()
			opts := framework.BigdataClusterOptions(clusterName, "", primaries, 1, perPrimaryMiB)
			fx = newReplicatedFixtureWithBallast(fmt.Sprintf("%s-%d", prefix, GinkgoParallelProcess()), opts,
				framework.BigdataBallastKeys(perPrimaryMiB, ballastSize), ballastSize)
			fx.logOnly = true
			fx.startLoad()
		}

		It("recovers a replica that is deleted and synchronizes its whole shard again", func() {
			newFixture("chaos-big-rep", 3)
			t := fx.topology()
			replica := linkedReplica(t, t.SlotOwners()[0])
			Expect(replica).NotTo(BeEmpty(), "the shard has no replica to delete")

			start := time.Now()
			fx.deleteAndRecover(replica, "a replica deleted with a large dataset", framework.LimitsReplicaFault)
			fx.logBigdata("a replica deleted", start, perPrimaryMiB)
			fx.finish()
			fx.expectNoRedisRestarts()
		})

		It("recovers a primary that is deleted, whose replica takes over and whose replacement synchronizes", func() {
			newFixture("chaos-big-pri", 3)
			owner := fx.topology().SlotOwners()[0]

			start := time.Now()
			fx.deleteAndRecover(owner.Pod, "a primary deleted with a large dataset", framework.LimitsPrimaryFault)
			fx.logBigdata("a primary deleted", start, perPrimaryMiB)
			fx.finish()
			fx.expectNoRedisRestarts()
		})

		It("finishes a Rolling N+1 upgrade whose reserve pods synchronize a whole shard", func() {
			newFixture("chaos-big-up", 3)
			start := time.Now()
			sequence, recorder := fx.startUpgrade()
			fx.waitForSubstatus("a reserve pod synchronizing", 300*time.Millisecond, func(s string) bool {
				return s == redkeyv1beta1.SubstatusUpgradeSyncingReplicas
			})

			fx.waitRecovered("an upgrade with a large dataset")
			steps := recorder.Stop()
			expectUpgradeNeverWentBack(steps, sequence)
			logSyncTimes(steps, sequence)
			fx.expectUpgradeDone()
			fx.checkProbe("upgrade with a large dataset", start, time.Now(), framework.LimitsOperation, 0)
			fx.logBigdata("an upgrade", start, perPrimaryMiB)
			fx.finish()
			fx.expectNoRedisRestarts()
		})

		It("scales up from 3 to 4 primaries, migrating the slots with their data", func() {
			newFixture("chaos-big-su", 3)
			start := time.Now()
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
			fx.primaries = 4
			fx.ranges = nil
			fx.waitForSubstatus("the rebalance of the scale-up", 300*time.Millisecond, func(s string) bool {
				return s == redkeyv1beta1.SubstatusRebalancing
			})

			fx.waitRecovered("a scale-up with a large dataset")
			fx.checkProbe("scale-up with a large dataset", start, time.Now(), framework.LimitsOperation, 0)
			fx.logBigdata("a scale-up from 3 to 4 primaries", start, perPrimaryMiB)
			fx.finish()
			fx.expectNoRedisRestarts()
		})

		It("scales down from 4 to 3 primaries, migrating the slots with their data", func() {
			newFixture("chaos-big-sd", 4)
			start := time.Now()
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 3)).To(Succeed())
			fx.primaries = 3
			fx.ranges = nil

			fx.waitRecovered("a scale-down with a large dataset")
			fx.checkProbe("scale-down with a large dataset", start, time.Now(), framework.LimitsOperation, 0)
			fx.logBigdata("a scale-down from 4 to 3 primaries", start, perPrimaryMiB)
			fx.finish()
			fx.expectNoRedisRestarts()
		})
	})
