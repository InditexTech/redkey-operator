// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// A scale-down drains the primary of a shard that sits on a removed ordinal, and its replica, on a kept one, stays as a
// pod. In a cluster of 4 primaries with one replica each, shard {3, 7} has pod 7 as its primary (after a failover) and
// pod 3 as its replica, and shard {2, 6} keeps its primary and loses its replica. Robin points the kept replica, pod 3,
// at the primary that needs one, pod 2, before it removes anything (redkey-robin#226). Until the synchronization has
// loaded, pod 3 holds the data of pod 7, which owns no slots by then but is still a primary, with an offset from that
// stream that is higher than the one of pod 6, the real replica of shard {2, 6}. When pod 2 dies in that window the
// takeover of Robin promoted pod 3, and pod 6 synchronized from it and flushed its copy: the shard was lost
// (redkey-robin#235, a soak with replicas on Kind: 95 of 300 control keys in its first round).
//
// The spec raises the offset of pod 7 on purpose, so that it does not depend on the traffic, and kills pod 2 as soon as
// pod 3 follows it. The pod that takes shard {2, 6} over must be pod 6, and every control key must be served.
var _ = Describe("Chaos with replicas: scale-down 4 to 3 primaries while a kept primary dies after the replica of "+
	"a drained primary was pointed at it (ephemeral, 1 replica)",
	Label("chaos", "replicated", "abrupt", "scale-down"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		It("takes the shard over with its real replica and keeps every control key", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-sdr-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 4, 1, false))
			fx.startLoad()
			redisCLI := func(pod, command string) string {
				GinkgoHelper()
				stdout, stderr, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, framework.RedisContainer, command)
				Expect(err).NotTo(HaveOccurred(), "%s on %s: %s", command, pod, stderr)
				return stdout
			}
			offsetOf := func(pod string) int64 {
				GinkgoHelper()
				m := regexp.MustCompile(`master_repl_offset:(\d+)`).FindStringSubmatch(redisCLI(pod, "redis-cli info replication"))
				Expect(m).NotTo(BeNil(), "no master_repl_offset on %s", pod)
				offset, err := strconv.ParseInt(m[1], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				return offset
			}

			// The cluster is built in the canonical layout: primaries 0 to 3 and their replicas 4 to 7. The shrink keeps
			// the ordinals below 6: shard {2, 6} keeps its primary and loses its replica, and shard {3, 7} is drained.
			kept, keptReplica := clusterName+"-2", clusterName+"-6"
			drainedPrimary, drainedReplica := clusterName+"-7", clusterName+"-3"
			t := fx.topology()
			owner, found := t.Pod(kept)
			Expect(found).To(BeTrue(), "%s", t)
			Expect(t.ReplicasOf(owner.Myself.ID)).To(HaveLen(1), "%s", t)
			Expect(t.ReplicasOf(owner.Myself.ID)[0].Pod).To(Equal(keptReplica), "the replica of %s: %s", kept, t)

			By(fmt.Sprintf("moving the primary of the shard of %s to %s, on a removed ordinal", drainedReplica, drainedPrimary))
			redisCLI(drainedPrimary, "redis-cli cluster failover")
			var primary7 e2e.RedisPodState
			Eventually(func(g Gomega) {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				var ok bool
				primary7, ok = t.Pod(drainedPrimary)
				g.Expect(ok).To(BeTrue())
				g.Expect(primary7.IsSlotOwner()).To(BeTrue(), "%s does not own slots yet: %s", drainedPrimary, t)
				replicas := t.ReplicasOf(primary7.Myself.ID)
				g.Expect(replicas).To(HaveLen(1))
				g.Expect(replicas[0].Pod).To(Equal(drainedReplica))
			}, 2*time.Minute, time.Second).Should(Succeed(), "the coordinated failover did not complete")

			By(fmt.Sprintf("raising the replication offset of %s above the one of %s", drainedPrimary, kept))
			slots7 := framework.ExpandSlotRanges(primary7.Myself.OwnedSlots())
			var boostKey string
			for i := 0; boostKey == ""; i++ {
				if key := fmt.Sprintf("boost-%d", i); slices.Contains(slots7, framework.KeySlot(key)) {
					boostKey = key
				}
			}
			const margin = 8 << 20
			for i := 0; offsetOf(drainedPrimary) < offsetOf(kept)+margin; i++ {
				Expect(i).To(BeNumerically("<", 200), "the offset of %s did not pass the one of %s", drainedPrimary, kept)
				redisCLI(drainedPrimary, fmt.Sprintf(
					"redis-cli eval \"for i=1,100000 do redis.call('INCR', KEYS[1]) end return 1\" 1 %s", boostKey))
			}
			Eventually(func() int64 { return offsetOf(drainedReplica) - offsetOf(keptReplica) }, time.Minute, time.Second).
				Should(BeNumerically(">", margin/2), "%s has not copied the stream of %s yet", drainedReplica, drainedPrimary)
			GinkgoWriter.Printf("Offsets: %s (drained primary) %d, %s (kept primary) %d, %s (its replica) %d\n",
				drainedPrimary, offsetOf(drainedPrimary), kept, offsetOf(kept), keptReplica, offsetOf(keptReplica))

			start := time.Now()
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 3)).To(Succeed())
			fx.primaries = 3
			fx.ranges = nil

			By(fmt.Sprintf("waiting for %s to follow %s, and killing %s", drainedReplica, kept, kept))
			Eventually(func(g Gomega) {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				p, ok := t.Pod(drainedReplica)
				g.Expect(ok).To(BeTrue())
				g.Expect(p.Myself.MasterID).To(Equal(owner.Myself.ID), "%s does not follow %s yet", drainedReplica, kept)
			}, 3*time.Minute, 100*time.Millisecond).Should(Succeed())
			fx.inject(faultPlan{victims: []string{kept}, abrupt: framework.AbruptKill})

			fx.waitRecovered("a scale-down from 4 to 3 primaries with the primary of a kept shard killed after the " +
				"replica of a drained primary was pointed at it")
			fx.checkProbe("a scale-down with the primary of a kept shard killed", start, time.Now(),
				framework.LimitsOperation, 1)
			fx.finish()
		})
	})
