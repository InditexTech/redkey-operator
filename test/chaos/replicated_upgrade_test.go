// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// The Rolling N+1 upgrade moves one shard at a time to a reserve of pods that already run the new
// template, and resumes from a record in a ConfigMap. The E2E suite covers a primary deleted during
// the transfer and Robin restarted while the reserve syncs and while the old pods are recycled; these
// specs add what it does not: the reserve itself lost while it synchronizes, and Robin restarted in
// the final handover of the shard served by the extra pods. After each one the upgrade must finish
// without going back, keep every control key and slot range, and leave no record behind.

// upgradeImage returns the image the upgrade specs move the cluster to.
func upgradeImage() string {
	if image := os.Getenv("REDIS_IMAGE_UPGRADE"); image != "" {
		return image
	}
	return "redis:8.10-alpine"
}

// startUpgrade changes the Redis image to the one the specs upgrade to and returns the sequence of the
// config that applies it, with a recorder of the status changes.
func (fx *replicatedFixture) startUpgrade() (int, *e2e.UpgradeRecorder) {
	return fx.startUpgradeTo(upgradeImage())
}

// startUpgradeTo is startUpgrade to the given image.
func (fx *replicatedFixture) startUpgradeTo(image string) (int, *e2e.UpgradeRecorder) {
	return fx.startUpgradeWith(image, nil)
}

// startUpgradeWith is startUpgradeTo with another change to the Redkey, made in the same update.
func (fx *replicatedFixture) startUpgradeWith(
	image string, mutate func(*redkeyv1beta1.Redkey),
) (int, *e2e.UpgradeRecorder) {
	configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
	Expect(err).NotTo(HaveOccurred())
	previous := 0
	for i := range configs {
		previous = max(previous, configs[i].Spec.Sequence)
	}

	recorder := e2e.StartUpgradeRecorder(k8sClient, fx.ns(), clusterName, 250*time.Millisecond)
	By(fmt.Sprintf("updating the Redis image to %s", image))
	Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
		c.Spec.Image = image
		if mutate != nil {
			mutate(c)
		}
	})).To(Succeed())

	var sequence int
	Eventually(func() int {
		configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
		if err != nil || len(configs) == 0 {
			return previous
		}
		sequence = configs[len(configs)-1].Spec.Sequence
		return sequence
	}, time.Minute, time.Second).Should(BeNumerically(">", previous), "the operator did not create the upgrade config")
	return sequence, recorder
}

// expectUpgradeNeverWentBack requires that, while the upgrade of the given config worked on shards,
// the partition (the shards still to upgrade) never increased and the extra pods were added only
// before the first shard.
func expectUpgradeNeverWentBack(steps []e2e.UpgradeStep, sequence int) {
	last := -1
	shardStarted := false
	for _, s := range steps {
		GinkgoWriter.Printf("Upgrade step: %s\n", s)
		if s.Sequence != sequence || s.Status != redkeyv1beta1.ClusterStatusUpgrading {
			continue
		}
		if s.Substatus == redkeyv1beta1.SubstatusUpgradeScalingUp {
			Expect(shardStarted).To(BeFalse(), "the upgrade added the extra pods again at %s", s)
		}
		switch s.Substatus {
		case redkeyv1beta1.SubstatusUpgradeSyncingReplicas, redkeyv1beta1.SubstatusFailingOver,
			redkeyv1beta1.SubstatusUpgradeRollingUpdate:
			shardStarted = true
			if last >= 0 {
				Expect(s.Partition).To(BeNumerically("<=", last), "the upgrade went back at %s", s)
			}
			last = s.Partition
		}
	}
	Expect(shardStarted).To(BeTrue(), "no shard step was recorded")
}

// expectUpgradeDone requires that the upgrade left no record behind.
func (fx *replicatedFixture) expectUpgradeDone() {
	By("verifying the upgrade left no record behind")
	Eventually(func(g Gomega) {
		record, err := e2e.GetUpgradeRecord(ctx, k8sClient, fx.ns(), clusterName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(record).To(BeNil(), "the upgrade record must be deleted when the upgrade finishes")
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
}

var _ = Describe("Chaos with replicas: Rolling N+1 upgrade (3 primaries, 1 replica)",
	Label("chaos", "replicated", "upgrade"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		// reserveFault hits a reserve pod while it synchronizes, with a fault of the given kind (empty:
		// a deletion with the grace period), or the primary of the shard it is synchronizing from, and
		// requires the upgrade to finish.
		reserveFault := func(abrupt framework.AbruptKind, primary bool) {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-up-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
			if abrupt == framework.AbruptPartition && !fx.partitionPossible() {
				Skip("the pods cannot be partitioned in this cluster")
			}
			fx.startLoad()
			const regularTotal = 6
			start := time.Now()
			sequence, recorder := fx.startUpgrade()

			By("waiting for a reserve pod to synchronize")
			var reserve string
			Eventually(func() bool {
				if fx.activeSubstatus() != redkeyv1beta1.SubstatusUpgradeSyncingReplicas {
					return false
				}
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				if err != nil {
					return false
				}
				for _, s := range t.Pods {
					if s.Ordinal >= regularTotal && s.Myself.IsReplica() && !s.MasterLinkUp {
						reserve = s.Pod
						return true
					}
				}
				return false
			}, 10*time.Minute, 300*time.Millisecond).Should(BeTrue(), "no reserve pod was seen synchronizing")

			victim := reserve
			what := "a reserve pod deleted"
			switch {
			case primary:
				t := fx.topology()
				state, ok := t.Pod(reserve)
				Expect(ok).To(BeTrue(), "%s is not part of the topology", reserve)
				for _, p := range t.Pods {
					if p.Myself.ID == state.Myself.MasterID {
						victim = p.Pod
					}
				}
				Expect(victim).NotTo(Equal(reserve), "the primary of %s was not found", reserve)
				what = abruptDesc(abrupt, true) + " (the shard a reserve pod synchronizes from)"
			case abrupt != "":
				what = abruptDesc(abrupt, false) + " (a reserve pod)"
			}
			By(fmt.Sprintf("%s while it synchronizes: %s", what, victim))
			fx.awaitFaults(fx.inject(faultPlan{victims: []string{victim}, abrupt: abrupt}))

			fx.waitRecovered("the upgrade with " + what + " while it synchronized")
			expectUpgradeNeverWentBack(recorder.Stop(), sequence)
			fx.expectUpgradeDone()
			limits := framework.LimitsReplicaFault.WithRecovery(framework.LimitsReserveFault.Recovery)
			switch {
			case primary && abrupt == framework.AbruptPartition:
				// A partition fails the writes of a partition, which LimitsOperation does not allow for (9 to 17
				// in run 50189954209, with an allowance of 16), and the recovery is the one of the upgrade (#208).
				limits = framework.LimitsPartitionedPrimary.WithRecovery(framework.LimitsOperation.Recovery)
			case primary:
				limits = framework.LimitsOperation
			case abrupt != "":
				limits = framework.LimitsReserveFault
			}
			fx.checkProbe("upgrade with "+what, start, time.Now(), limits, 1)
			fx.finish()
		}

		It("finishes when a reserve pod is deleted while it synchronizes (ephemeral)",
			Label("smoke"), func() { reserveFault("", false) })

		for _, kind := range []framework.AbruptKind{
			framework.AbruptKill, framework.AbruptCrash, framework.AbruptOOM, framework.AbruptPartition,
		} {
			It(fmt.Sprintf("finishes after %s while it synchronizes (ephemeral)", abruptDesc(kind, false)+" (a reserve pod)"),
				Label("abrupt"), func() { reserveFault(kind, false) })
		}

		// The primary of the shard that is being handed over is the one the reserve pod copies.
		for _, kind := range []framework.AbruptKind{framework.AbruptKill, framework.AbruptPartition} {
			It(fmt.Sprintf("finishes after %s while the reserve pod synchronizes from it (ephemeral)", abruptDesc(kind, true)),
				Label("abrupt"), func() { reserveFault(kind, true) })
		}

		// The Redis of the old primary of a shard hangs right after the coordinated failover that hands the shard to
		// the reserve pod, as in run 50189908213: the only thing left to do with that pod is to recycle it, and the
		// upgrade must not wait for it (redkey-robin#146) nor for the liveness probe to restart it (redkey-robin#147).
		It("finishes when the old primary of a shard hangs right after its coordinated failover (ephemeral)",
			Label("hang"), func() {
				fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-up-%d", GinkgoParallelProcess()),
					framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
				fx.startLoad()
				start := time.Now()
				sequence, recorder := fx.startUpgrade()

				By("arming a hang in the primary that the first shard step hands over")
				var victim string
				Eventually(func() bool {
					rec, err := e2e.GetUpgradeRecord(ctx, k8sClient, fx.ns(), clusterName)
					if err != nil || rec == nil || rec.Final || rec.Phase != "Transfer" {
						return false
					}
					for _, o := range rec.Source {
						pod := fmt.Sprintf("%s-%d", clusterName, o)
						out, _, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, framework.RedisContainer, "redis-cli role | head -n 1")
						if err == nil && strings.TrimSpace(out) == "master" {
							victim = pod
							return true
						}
					}
					return false
				}, 10*time.Minute, 300*time.Millisecond).Should(BeTrue(), "no shard step was seen before its failover")
				f := injected{pod: victim, abrupt: framework.AbruptHang, guarded: true}
				var err error
				f.uid, err = framework.PodUID(ctx, k8sClientset, fx.ns(), victim)
				Expect(err).NotTo(HaveOccurred())
				Expect(framework.HangRedisWhenReplica(ctx, fx.ns(), victim)).To(Succeed())

				By(fmt.Sprintf("waiting for %s to hang after the failover", victim))
				Eventually(func() bool {
					return !framework.RedisAnswers(ctx, fx.ns(), victim)
				}, 10*time.Minute, 200*time.Millisecond).Should(BeTrue(), "%s never stopped answering", victim)
				fx.markFault()
				uid, err := framework.PodUID(ctx, k8sClientset, fx.ns(), victim)
				Expect(err).NotTo(HaveOccurred())
				Expect(uid).To(Equal(f.uid), "%s was replaced before it hung: the hang came too late", victim)
				GinkgoWriter.Printf("HANG %s: the old primary of the shard stopped answering after the failover\n", victim)

				fx.awaitFaults([]injected{f})
				fx.waitRecovered("the upgrade with the old primary of a shard hung after its failover")
				expectUpgradeNeverWentBack(recorder.Stop(), sequence)
				fx.expectUpgradeDone()
				fx.checkProbe("upgrade with the old primary hung after its failover", start, time.Now(),
					framework.LimitsOperation, 1)
				fx.finish()
			})

		It("finishes when Robin restarts during the final handover of the extra pods (persistent)", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-upp-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, true))
			fx.startLoad()
			start := time.Now()
			sequence, recorder := fx.startUpgrade()

			fx.waitForSubstatus("the final handover of the extra pods", 300*time.Millisecond, func(s string) bool {
				return s == redkeyv1beta1.SubstatusUpgradeReleasingExtraNodes
			})
			before, err := e2e.GetUpgradeRecord(ctx, k8sClient, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			Expect(before).NotTo(BeNil(), "Robin has not recorded the final step")
			GinkgoWriter.Printf("Upgrade record before the restart: %s\n", before)

			fx.restartRobin()
			after, err := e2e.GetUpgradeRecord(ctx, k8sClient, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("Upgrade record after the restart: %v\n", after)
			if after != nil {
				Expect(after.ConfigUID).To(Equal(before.ConfigUID), "the record must still belong to the same upgrade")
				Expect(after.Final).To(BeTrue(), "the restarted Robin must resume the final step, not an earlier one")
			}

			fx.waitRecovered("the upgrade with Robin restarted in the final handover")
			expectUpgradeNeverWentBack(recorder.Stop(), sequence)
			fx.expectUpgradeDone()
			fx.checkProbe("upgrade with Robin restarted", start, time.Now(), framework.LimitsReplicaFault, 1)
			fx.finish()
		})
	})
