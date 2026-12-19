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
)

// A scale-up of an ephemeral cluster without replicas. The primary that is lost takes its data with it,
// by design; the data of the shards that were not hit must survive, whatever Robin does to recover.
var _ = Describe("Chaos without replicas: scale-up 3 to 4 primaries (ephemeral)",
	Label("chaos", "scale-up"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-nr-su-%d", GinkgoParallelProcess()),
				framework.NoReplicasClusterOptions(clusterName, "", 3, false))
			fx.startLoad()
		})

		AfterEach(func() { fx.teardown() })

		// Pod 0 is the first one Robin asks for the membership of the cluster. Lost while the rebalance runs,
		// it comes back empty, is given the slots of the lost primary and does not know the other nodes until
		// the gossip reaches it: the nodes that are alive must not be taken for new ones and reset with it.
		It("keeps the shards it does not lose when pod 0 is deleted during the rebalance", func() {
			pod := clusterName + "-0"
			victim, ok := fx.topology().Pod(pod)
			Expect(ok).To(BeTrue(), "%s is not part of the topology", pod)
			plan := faultPlan{
				desc: "pod 0", victims: []string{pod}, limits: framework.LimitsNoReplicaLostPrimary,
				loss: &lossInfo{id: victim.Myself.ID, slots: victim.Myself.OwnedSlots()},
			}

			fx.beginWindow()
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
			fx.primaries = 4
			fx.ranges = nil
			fx.waitForSubstatus("the rebalance of the scale-up", 100*time.Millisecond, func(substatus string) bool {
				return substatus == redkeyv1beta1.SubstatusRebalancing
			})

			By("deleting pod 0 while the slots are being moved")
			fx.inject(plan)
			fx.noteLoss(plan)

			fx.waitRecovered("pod 0 deleted during the rebalance of a scale-up")
			fx.finish()
		})
	})

// A scale-down of a persistent cluster without replicas whose drained primary is deleted in the middle of its drain,
// as a node drain does (run 50189982234, redkey-robin#144 and #153). While its pod is being deleted Robin does not
// count it, and it completed the scale-down because the pods that answered were as many as the target, with the
// primary still owning slots: the StatefulSet was shrunk and those slots were never served again. The import that the
// drain had started on a kept node stayed for hours. The pod is held Terminating for longer than Robin takes to decide,
// so the spec does not depend on how fast it goes.
var _ = Describe("Chaos without replicas: scale-down 4 to 3 primaries (persistent)",
	Label("chaos", "scale-down", "persistent"), func() {
		const (
			targetPrimaries = 3
			victim          = clusterName + "-3"
			// holdFor is how long the drained primary stays Terminating: a few cycles of Robin.
			holdFor = 90 * time.Second
		)
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-nr-sd-%d", GinkgoParallelProcess()),
				framework.NoReplicasClusterOptions(clusterName, "", 4, true))
			fx.startLoad()
		})

		AfterEach(func() { fx.teardown() })

		deletedDuringTheDrain := func(withRobin bool) {
			start := time.Now()
			fx.stallMigrations(true)
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, targetPrimaries)).To(Succeed())
			fx.primaries = targetPrimaries
			fx.ranges = nil

			By("waiting for the drain of " + victim)
			Eventually(func() (int, error) {
				tasks, err := framework.ActiveMigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
				return len(tasks), err
			}, 10*time.Minute, 500*time.Millisecond).Should(BeNumerically(">", 0), "no atomic slot migration started")

			By(fmt.Sprintf("deleting %s and holding it Terminating for %s", victim, holdFor))
			fx.markFault()
			_, release, err := framework.HoldPodTerminating(ctx, k8sClientset, fx.ns(), victim)
			DeferCleanup(release)
			Expect(err).NotTo(HaveOccurred())
			if withRobin {
				Expect(framework.DeleteRobinPods(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			}
			fx.stallMigrations(false)

			By("verifying the scale-down does not complete while the drained primary owns slots")
			Consistently(func() (int32, error) {
				return framework.GetStatefulSetReplicas(ctx, k8sClient, fx.ns(), clusterName)
			}, holdFor, 2*time.Second).Should(Equal(int32(4)),
				"the StatefulSet was shrunk while the drained primary still owned slots")

			By(fmt.Sprintf("letting %s come back on its volume", victim))
			Expect(release()).To(Succeed())
			what := "the drained primary deleted during the drain"
			if withRobin {
				what = "Robin and " + what
			}
			fx.waitRecovered(what)
			Expect(framework.GetStatefulSetReplicas(ctx, k8sClient, fx.ns(), clusterName)).To(Equal(int32(3)))

			By("verifying that no atomic slot migration is left")
			Eventually(func() ([]framework.MigrationTask, error) {
				return framework.ActiveMigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
			}, 3*time.Minute, 2*time.Second).Should(BeEmpty(), "a migration task of the drain was left behind")

			fx.checkProbe("scale-down with "+what, start, time.Now(), framework.LimitsNoReplicaOperation, 1)
			fx.expectAckedWrites()
			fx.finish()
		}

		It("waits for the drained primary deleted during the drain", func() { deletedDuringTheDrain(false) })
		It("waits for the drained primary deleted with Robin during the drain", func() { deletedDuringTheDrain(true) })
	})
