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
				loss: &lossInfo{id: victim.Myself.ID, slots: victim.Myself.OwnedSlots(), peer: clusterName + "-1"},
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
