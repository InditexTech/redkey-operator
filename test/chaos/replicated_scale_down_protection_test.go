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

// A scale-down removes the replicas on the pods that the shrink deletes, and some of them are the only replica of a
// kept primary: in a cluster of 4 primaries with one replica each, shard {2, 6} keeps its primary and loses its
// replica, and the drained primary, pod 3, stays as a pod to take its place. Until that pod is attached and has
// synced, the primary has no copy, and an ephemeral primary that is lost then takes its slots with it
// (redkey-robin#224, run 51421631852: 103 control keys, in round 47 of the 4 h soak with replicas).
//
// The spec loses the primary of that shard when Robin starts to remove the nodes, which is when the soak lost it.
var _ = Describe("Chaos with replicas: scale-down 4 to 3 primaries while a kept primary that loses its replica "+
	"is killed (ephemeral, 1 replica)",
	Label("chaos", "replicated", "abrupt", "scale-down"), func() {
		const targetPrimaries = scaleDownTotal / 2

		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		It("keeps every control key", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-sdp-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 4, 1, false))
			fx.startLoad()

			// The cluster is built in the canonical layout: primaries 0 to 3 and their replicas 4 to 7. The shrink keeps the
			// ordinals below 6, so the shard of pod 2 loses its replica, pod 6.
			victim := clusterName + "-2"
			t := fx.topology()
			var owner string
			for _, o := range t.SlotOwners() {
				if o.Pod == victim {
					owner = o.Myself.ID
				}
			}
			Expect(owner).NotTo(BeEmpty(), "%s must own slots: %s", victim, t)
			replicaOrdinals := make([]int, 0, 1)
			for _, r := range t.ReplicasOf(owner) {
				replicaOrdinals = append(replicaOrdinals, r.Ordinal)
			}
			Expect(replicaOrdinals).To(ConsistOf(6), "the replica of %s must sit on a removed ordinal: %s", victim, t)

			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, targetPrimaries)).To(Succeed())
			fx.primaries = targetPrimaries
			fx.ranges = nil

			fx.waitForSubstatus("the removal of the nodes", 100*time.Millisecond, func(s string) bool {
				return s == redkeyv1beta1.SubstatusRemovingNodes
			})
			fx.inject(faultPlan{victims: []string{victim}, abrupt: framework.AbruptKill})

			fx.waitRecovered("a scale-down from 4 to 3 primaries with the primary of a kept shard killed as its " +
				"replica is removed")
			fx.finish()
		})
	})
