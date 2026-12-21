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

// When the primary of a shard dies and Redis does not elect its replica by itself (the Rolling N+1 upgrade sets
// `cluster-replica-no-failover`, and Redis spaces the elections of a shard), Robin promotes the replica that holds
// the most up-to-date copy with CLUSTER FAILOVER TAKEOVER. A pod that was pointed at the primary just before it died
// has never connected to it, so it copied nothing, but it looked like a synchronized replica and, as a former primary
// of another shard, it kept an offset higher than the real replica's: Robin promoted it, the real replica
// resynchronized from it and the shard was lost (redkey-robin#200, run 50688103446: 95 control keys, in the soak, in
// the second step of an upgrade under faults).
//
// The spec builds that state without racing the upgrade: with the operator and Robin stopped, a replica of another
// shard (with the highest offset, which is raised on purpose) is reset to an empty primary and pointed at the primary
// of the shard that is about to die, whose pod is then killed. Robin must promote the real replica.
var _ = Describe("Chaos with replicas: takeover of a dead primary (ephemeral, 3 primaries)",
	Label("chaos", "replicated", "abrupt"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		// crc16 is the CRC16 of the Redis Cluster key hash (XMODEM).
		crc16 := func(data string) int {
			crc := 0
			for i := 0; i < len(data); i++ {
				crc ^= int(data[i]) << 8
				for range 8 {
					if crc&0x8000 != 0 {
						crc = (crc << 1) ^ 0x1021
					} else {
						crc <<= 1
					}
					crc &= 0xFFFF
				}
			}
			return crc
		}
		inRanges := func(slot int, ranges []string) bool {
			for _, r := range ranges {
				lo, hi, found := strings.Cut(r, "-")
				a, _ := strconv.Atoi(lo)
				b := a
				if found {
					b, _ = strconv.Atoi(hi)
				}
				if slot >= a && slot <= b {
					return true
				}
			}
			return false
		}

		It("promotes the real replica, not a former primary that never connected to it", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-tk-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
			fx.logOnly = true // the window is built by stopping Robin: only the data is judged
			fx.startLoad()
			redisCLI := func(pod, command string) string {
				GinkgoHelper()
				stdout, stderr, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, framework.RedisContainer, command)
				Expect(err).NotTo(HaveOccurred(), "%s on %s: %s", command, pod, stderr)
				return stdout
			}

			t := fx.topology()
			owners := t.SlotOwners()
			Expect(owners).To(HaveLen(3), "%s", t)
			offsetOf := func(pod string) int64 {
				GinkgoHelper()
				m := regexp.MustCompile(`master_repl_offset:(\d+)`).FindStringSubmatch(redisCLI(pod, "redis-cli info replication"))
				Expect(m).NotTo(BeNil(), "no master_repl_offset on %s", pod)
				offset, err := strconv.ParseInt(m[1], 10, 64)
				Expect(err).NotTo(HaveOccurred())
				return offset
			}
			// The shard that dies is the one that is the furthest behind, and the one that lends a pod the furthest ahead:
			// the pod that is pointed at the dead primary keeps the offset of its own history, higher than the real replica's.
			slices.SortFunc(owners, func(a, b e2e.RedisPodState) int { return int(offsetOf(a.Pod) - offsetOf(b.Pod)) })
			dying, lender := owners[0], owners[2]
			survivors := t.ReplicasOf(dying.Myself.ID)
			lent := t.ReplicasOf(lender.Myself.ID)
			Expect(survivors).To(HaveLen(1))
			Expect(lent).To(HaveLen(1))
			replica, former := survivors[0], lent[0]
			By(fmt.Sprintf("the primary %s of [%s] dies with %s as its real replica; %s, a replica of [%s], is the pod that "+
				"will be pointed at it", dying.Pod, dying.SlotRange(), replica.Pod, former.Pod, lender.SlotRange()))

			By("raising the replication offset of the shard that lends the pod above the one of the shard that dies")
			var boostKey string
			for i := 0; boostKey == ""; i++ {
				if key := fmt.Sprintf("boost-%d", i); inRanges(crc16(key)%16384, lender.Myself.OwnedSlots()) {
					boostKey = key
				}
			}
			const margin = 4 << 20
			for i := 0; offsetOf(lender.Pod) < offsetOf(dying.Pod)+margin; i++ {
				Expect(i).To(BeNumerically("<", 100), "the offset of %s did not pass the one of %s", lender.Pod, dying.Pod)
				redisCLI(lender.Pod, fmt.Sprintf(
					"redis-cli eval \"for i=1,100000 do redis.call('INCR', KEYS[1]) end return 1\" 1 %s", boostKey))
			}
			GinkgoWriter.Printf("Offsets: %s (real replica, shard that dies) %d, %s (lends the pod) %d\n",
				dying.Pod, offsetOf(dying.Pod), lender.Pod, offsetOf(lender.Pod))

			By("stopping the operator and Robin, and letting the replicas stay replicas, as the upgrade does")
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			redisCLI(replica.Pod, "redis-cli config set cluster-replica-no-failover yes")
			redisCLI(former.Pod, "redis-cli config set cluster-replica-no-failover yes")

			By("resetting " + former.Pod + " to an empty primary and introducing it to the cluster again")
			redisCLI(former.Pod, "redis-cli cluster reset hard")
			redisCLI(former.Pod, fmt.Sprintf("redis-cli cluster meet %s 6379", replica.Myself.IP))
			Eventually(func() string {
				return redisCLI(former.Pod, "redis-cli cluster nodes")
			}, time.Minute, time.Second).Should(ContainSubstring(dying.Myself.ID),
				"%s did not learn about %s", former.Pod, dying.Pod)

			start := time.Now()
			By(fmt.Sprintf("killing %s and pointing %s at it", dying.Pod, former.Pod))
			_, err := framework.KillPod(ctx, k8sClientset, fx.ns(), dying.Pod)
			Expect(err).NotTo(HaveOccurred())
			redisCLI(former.Pod, "redis-cli cluster replicate "+dying.Myself.ID)
			info := redisCLI(former.Pod, "redis-cli info replication")
			GinkgoWriter.Printf("INFO replication of %s: %s\n", former.Pod, strings.ReplaceAll(info, "\r\n", " | "))
			Expect(info).To(ContainSubstring("role:slave"))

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
			Expect(promoted).To(Equal(replica.Pod), "Robin promoted %s, which never connected to the dead primary, "+
				"and not %s, the replica that holds its copy", promoted, replica.Pod)

			// The flag that the spec set (as the upgrade does) is not part of the topology that the recovery checks.
			redisCLI(replica.Pod, "redis-cli config set cluster-replica-no-failover no")
			redisCLI(former.Pod, "redis-cli config set cluster-replica-no-failover no")

			fx.waitRecovered("a primary that died with a former primary pointed at it")
			fx.checkProbe("a dead primary with a former primary pointed at it", start, time.Now(),
				framework.LimitsOperation, 1)
			fx.finish()
		})
	})
