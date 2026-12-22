// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// When the primary of a shard dies and Robin promotes one of its replicas with CLUSTER FAILOVER TAKEOVER, it has to
// pick a replica that holds the data of that shard. A replica of another shard that was pointed at the dead primary a
// moment ago looks synchronized (it was connected, to the other primary) and keeps the replication offset of the
// stream of the other shard, which can be higher than the real replicas': Robin promoted it, the real replicas
// resynchronized from it and flushed their copy, and the shard was served with the data of another one
// (redkey-robin#211, run 51038707146: 107 control keys, in round 45 of the 4 h soak with replicas).
//
// The spec builds that state without racing Robin: with the operator and Robin stopped, a replica of the shard with the
// highest offset (raised on purpose) is pointed at the primary of the shard that dies, whose pod is then killed.
// The pod that takes the shard over must be one of its real replicas.
var _ = Describe("Chaos with replicas: takeover of a dead primary with a replica of another shard pointed at it "+
	"(ephemeral, 3 primaries, 2 replicas)",
	Label("chaos", "replicated", "abrupt", "r2"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		It("promotes a replica that holds the data of the dead primary, not one of another shard", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-tk2-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 2, false))
			fx.logOnly = true // the window is built by stopping Robin: only the data is judged
			fx.startLoad()
			redisCLI := func(pod, command string) string {
				GinkgoHelper()
				stdout, stderr, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, framework.RedisContainer, command)
				Expect(err).NotTo(HaveOccurred(), "%s on %s: %s", command, pod, stderr)
				return stdout
			}
			info := func(pod string) string { return redisCLI(pod, "redis-cli info replication") }
			field := func(info, name string) string {
				m := regexp.MustCompile(name + `:(\S+)`).FindStringSubmatch(info)
				if m == nil {
					return ""
				}
				return m[1]
			}
			offsetOf := func(pod string) int64 {
				GinkgoHelper()
				raw := field(info(pod), "master_repl_offset")
				Expect(raw).NotTo(BeEmpty(), "no master_repl_offset on %s", pod)
				offset, err := strconv.ParseInt(raw, 10, 64)
				Expect(err).NotTo(HaveOccurred())
				return offset
			}

			t := fx.topology()
			owners := t.SlotOwners()
			Expect(owners).To(HaveLen(3), "%s", t)
			// The shard that dies is the one that is the furthest behind, and the one that lends a replica the furthest
			// ahead: the replica that is pointed at the dead primary keeps the offset of the stream of its own shard.
			slices.SortFunc(owners, func(a, b e2e.RedisPodState) int { return int(offsetOf(a.Pod) - offsetOf(b.Pod)) })
			dying, lender := owners[0], owners[2]
			survivors := t.ReplicasOf(dying.Myself.ID)
			lent := t.ReplicasOf(lender.Myself.ID)
			Expect(survivors).To(HaveLen(2), "%s", t)
			Expect(lent).To(HaveLen(2), "%s", t)
			moved := lent[0]
			realReplicas := []string{survivors[0].Pod, survivors[1].Pod}
			By(fmt.Sprintf("the primary %s of [%s] dies with %v as its real replicas; %s, a replica of [%s], is the pod "+
				"that will be pointed at it", dying.Pod, dying.SlotRange(), realReplicas, moved.Pod, lender.SlotRange()))

			By("raising the replication offset of the shard that lends the replica above the one of the shard that dies")
			lenderSlots := framework.ExpandSlotRanges(lender.Myself.OwnedSlots())
			var boostKey string
			for i := 0; boostKey == ""; i++ {
				if key := fmt.Sprintf("boost-%d", i); slices.Contains(lenderSlots, framework.KeySlot(key)) {
					boostKey = key
				}
			}
			const margin = 4 << 20
			for i := 0; offsetOf(lender.Pod) < offsetOf(dying.Pod)+margin; i++ {
				Expect(i).To(BeNumerically("<", 100), "the offset of %s did not pass the one of %s", lender.Pod, dying.Pod)
				redisCLI(lender.Pod, fmt.Sprintf(
					"redis-cli eval \"for i=1,100000 do redis.call('INCR', KEYS[1]) end return 1\" 1 %s", boostKey))
			}
			Eventually(func() int64 { return offsetOf(moved.Pod) - offsetOf(survivors[0].Pod) }, time.Minute, time.Second).
				Should(BeNumerically(">", margin/2), "%s has not copied the stream of %s yet", moved.Pod, lender.Pod)
			for _, pod := range realReplicas {
				Expect(field(info(pod), "master_link_status")).To(Equal("up"), "%s is not synchronized", pod)
			}
			lenderReplID := field(info(lender.Pod), "master_replid")
			GinkgoWriter.Printf("Offsets: %s (shard that dies) %d, %s (lends the replica) %d; %s holds the stream %s\n",
				dying.Pod, offsetOf(dying.Pod), lender.Pod, offsetOf(lender.Pod), moved.Pod, lenderReplID)

			By("stopping the operator and Robin, and letting the replicas stay replicas")
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			flagged := append([]string{moved.Pod}, realReplicas...)
			for _, pod := range flagged {
				redisCLI(pod, "redis-cli config set cluster-replica-no-failover yes")
			}

			start := time.Now()
			By(fmt.Sprintf("killing %s and pointing %s at it", dying.Pod, moved.Pod))
			_, err := framework.KillPod(ctx, k8sClientset, fx.ns(), dying.Pod)
			Expect(err).NotTo(HaveOccurred())
			redisCLI(moved.Pod, "redis-cli cluster replicate "+dying.Myself.ID)
			// The state of the bug, checked so that the spec fails on its own set-up if Redis does not behave like that: the
			// replica was connected (to its own primary), so it looks synchronized, and it still holds the stream of
			// the other shard.
			var movedInfo string
			Eventually(func() string {
				movedInfo = info(moved.Pod)
				return field(movedInfo, "master_link_status") + "/" + field(movedInfo, "master_link_down_since_seconds")
			}, 30*time.Second, 500*time.Millisecond).Should(MatchRegexp(`^down/\d+$`), "INFO replication of %s: %s",
				moved.Pod, strings.ReplaceAll(movedInfo, "\r\n", " | "))
			GinkgoWriter.Printf("INFO replication of %s: %s\n", moved.Pod, strings.ReplaceAll(movedInfo, "\r\n", " | "))
			Expect(field(movedInfo, "master_replid")).To(Equal(lenderReplID),
				"%s must still hold the data stream of %s", moved.Pod, lender.Pod)
			Expect(field(movedInfo, "master_sync_in_progress")).To(Equal("0"))

			By("starting the operator and then Robin")
			Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

			By("waiting for Robin to promote a replica of the dead primary")
			var promoted string
			Eventually(func() string {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				if err != nil {
					return ""
				}
				if owner, found := t.OwnerOf(dying.SlotRange()); found && owner.Pod != dying.Pod {
					promoted = owner.Pod
				}
				return promoted
			}, 5*time.Minute, time.Second).ShouldNot(BeEmpty(), "no pod took over [%s]", dying.SlotRange())
			Expect(realReplicas).To(ContainElement(promoted), "Robin promoted %s, which holds the data of [%s], "+
				"and not one of the replicas of the dead primary, %v", promoted, lender.SlotRange(), realReplicas)

			// The flag that the spec set is not part of the topology that the recovery checks.
			for _, pod := range flagged {
				redisCLI(pod, "redis-cli config set cluster-replica-no-failover no")
			}

			fx.waitRecovered("a primary that died with a replica of another shard pointed at it")
			fx.checkProbe("a dead primary with a replica of another shard pointed at it", start, time.Now(),
				framework.LimitsOperation, 1)
			fx.finish()
		})
	})
