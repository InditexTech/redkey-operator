// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"math/rand"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// Faults on a cluster with replicas that is Ready. Each spec keeps one valid copy of every shard at
// any time: it waits for the redundancy to be restored before risking another copy of the same
// shard. After every fault the cluster must be Ready and Healthy with the expected roles, every
// control key must be served by the primaries and held by the replicas, and a client must be able to
// write and read. The writes acknowledged during the fault are not required to survive an abrupt
// loss: Redis replicates asynchronously, and the control keys are written and replicated before it.

var _ = Describe("Chaos with replicas: faults on a Ready ephemeral cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "ready"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
		})

		AfterEach(func() { fx.teardown() })

		It("recovers a shard when its replica and then its primary are deleted under load", Label("smoke"), func() {
			fx.startLoad()
			t := fx.topology()
			owner := t.SlotOwners()[0]
			shard := owner.SlotRange()
			ownerUID := fx.podUID(owner.Pod)

			replica := t.ReplicasOf(owner.Myself.ID)[0]
			fx.deleteAndRecover(replica.Pod, "replica "+replica.Pod, framework.LimitsReplicaFault)
			Expect(fx.podUID(owner.Pod)).To(Equal(ownerUID), "deleting a replica must not touch its primary")
			t = fx.topology()
			current, found := t.OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			Expect(current.Pod).To(Equal(owner.Pod), "deleting a replica must not move the shard")
			successor := t.ReplicasOf(current.Myself.ID)[0].Pod
			fx.deleteAndRecover(current.Pod, "primary "+current.Pod, framework.LimitsPrimaryFault)
			taken, found := fx.topology().OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			Expect(taken.Pod).To(Equal(successor), "the replica must take over the shard of the deleted primary")

			fx.finish()
		})

		// The operator is stopped too: it would scale the Robin Deployment back up at once.
		It("heals a primary lost while Robin and the operator are down", func() {
			fx.startLoad()
			t := fx.topology()
			owner := t.SlotOwners()[1]
			shard := owner.SlotRange()
			successor := t.ReplicasOf(owner.Myself.ID)[0].Pod

			By("stopping the operator and Robin")
			start := time.Now()
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

			By(fmt.Sprintf("deleting the primary %s with Robin down", owner.Pod))
			uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), owner.Pod, uid, podReplaceBudget)).To(Succeed())

			By("verifying Redis alone promoted the replica")
			Eventually(func(g Gomega) {
				s, ok := fx.topology().Pod(successor)
				g.Expect(ok).To(BeTrue())
				g.Expect(s.IsSlotOwner()).To(BeTrue(), "%s has not taken over the shard yet", successor)
			}, recoveryTimeout, recoveryPoll).Should(Succeed())

			By("starting Robin and the operator again")
			Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
			fx.waitRecovered("a primary lost while Robin was down")
			fx.checkProbe("primary lost while Robin was down", start, time.Now(), framework.LimitsPrimaryFault, 1)

			taken, found := fx.topology().OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			Expect(taken.Pod).To(Equal(successor))
			fx.finish()
		})

		// With the restart guard, a container restarted in place does not start Redis again: while Robin is
		// down the pod stays as it is and the replica, which keeps its data, is promoted by Redis alone.
		It("keeps the data when the container of a primary crashes while Robin and the operator are down", func() {
			fx.startLoad()
			t := fx.topology()
			owner := t.SlotOwners()[1]
			shard := owner.SlotRange()
			successor := t.ReplicasOf(owner.Myself.ID)[0].Pod

			By("stopping the operator and Robin")
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

			By(fmt.Sprintf("crashing the container of the primary %s with Robin down", owner.Pod))
			uid, err := framework.PodUID(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			guarded, err := framework.RestartGuarded(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(guarded).To(BeTrue(), "the pod must carry the restart guard")
			Expect(framework.CrashRedis(ctx, fx.ns(), owner.Pod)).To(Succeed())

			By("verifying Redis alone promoted the replica")
			// The topology reads every pod, and the crashed one has no Redis: ask the replica.
			Eventually(func(g Gomega) {
				out, _, err := e2e.ExecInPodContext(ctx, fx.ns(), successor, "", "redis-cli cluster nodes | grep myself")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("master"), "%s has not taken over the shard yet", successor)
				for _, slots := range strings.Split(shard, ",") {
					g.Expect(out).To(ContainSubstring(slots))
				}
			}, recoveryTimeout, recoveryPoll).Should(Succeed())

			By("verifying the crashed pod is left as it is, without Redis, while Robin is down")
			Consistently(func(g Gomega) {
				now, err := framework.PodUID(ctx, k8sClientset, fx.ns(), owner.Pod)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(now).To(Equal(uid), "the pod was recreated with Robin down")
				restarts, err := framework.RedisRestarts(ctx, k8sClientset, fx.ns(), owner.Pod)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(restarts).To(BeNumerically(">", 0))
			}, 45*time.Second, 5*time.Second).Should(Succeed())

			By("starting Robin and the operator again: the pod is recreated")
			Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), owner.Pod, uid, podReplaceBudget)).To(Succeed())
			fx.waitRecovered("a primary container crashed while Robin was down")

			taken, found := fx.topology().OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			Expect(taken.Pod).To(Equal(successor))
			fx.finish()
		})

		It("recovers from mixed faults on Redis, Robin and the operator under load", func() {
			fx.startLoad()
			seed := chaosSeed + 10
			rng := rand.New(rand.NewSource(seed))
			// Every kind of fault occurs once, in a seeded random order, before any repeats.
			iterations := max(chaosIterations, faultKinds)
			order := rng.Perm(faultKinds)
			GinkgoWriter.Printf("Mixed faults: seed=%d, iterations=%d, order of kinds=%v\n", seed, iterations, order)

			for i := 1; i <= iterations; i++ {
				plan := planFault(rng, fx.topology(), order[(i-1)%faultKinds])
				GinkgoWriter.Printf("=== Mixed faults %d/%d: %s %v ===\n", i, iterations, plan.desc, plan.victims)
				start := time.Now()
				fx.awaitFaults(fx.inject(plan))
				fx.waitRecovered(plan.desc)
				fx.checkProbe(plan.desc, start, time.Now(), plan.limits, len(plan.victims))
			}
			fx.finish()
		})
	})

var _ = Describe("Chaos with replicas: faults on a Ready persistent cluster (3 primaries, 1 replica)",
	Label("chaos", "replicated", "ready", "persistent"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-p-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, true))
		})

		AfterEach(func() { fx.teardown() })

		It("recovers a primary and a replica recreated on their volumes", Label("smoke"), func() {
			fx.startLoad()
			t := fx.topology()
			owner := t.SlotOwners()[0]
			shard := owner.SlotRange()

			// The recreated primary may come back before Redis starts a failover, so the spec does not
			// require a promotion: it requires the node to keep its volume and the shard its data.
			volume, err := framework.PVCUID(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			fx.deleteAndRecover(owner.Pod, "persistent primary "+owner.Pod, framework.LimitsPrimaryFault)
			again, err := framework.PVCUID(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(volume), "the recreated primary must keep its PersistentVolumeClaim")

			t = fx.topology()
			current, found := t.OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			replica := t.ReplicasOf(current.Myself.ID)[0]
			volume, err = framework.PVCUID(ctx, k8sClientset, fx.ns(), replica.Pod)
			Expect(err).NotTo(HaveOccurred())
			fx.deleteAndRecover(replica.Pod, "persistent replica "+replica.Pod, framework.LimitsReplicaFault)
			again, err = framework.PVCUID(ctx, k8sClientset, fx.ns(), replica.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(volume), "the recreated replica must keep its PersistentVolumeClaim")

			fx.finish()
		})
	})

var _ = Describe("Chaos with replicas: overlapping faults on one shard (ephemeral, 3 primaries, 2 replicas)",
	Label("chaos", "replicated", "ready", "r2"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-r2-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 2, false))
		})

		AfterEach(func() { fx.teardown() })

		It("keeps the shard on the synchronized copy when a replica and then the primary are deleted", func() {
			fx.startLoad()
			t := fx.topology()
			owner := t.SlotOwners()[0]
			shard := owner.SlotRange()
			replicas := t.ReplicasOf(owner.Myself.ID)
			Expect(replicas).To(HaveLen(2))
			lost, kept := replicas[0], replicas[1]

			By(fmt.Sprintf("deleting the replica %s, and then the primary %s before the replica is back", lost.Pod, owner.Pod))
			start := time.Now()
			lostUID, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), lost.Pod)
			Expect(err).NotTo(HaveOccurred())

			// The faults must overlap: the other replica is a synchronized copy and the deleted one has
			// not recovered its data. A recreated replica needs seconds to start and synchronize.
			t = fx.topology()
			k, ok := t.Pod(kept.Pod)
			Expect(ok).To(BeTrue())
			Expect(k.MasterLinkUp).To(BeTrue(), "the surviving replica must be synchronized before the second fault")
			if l, ok := t.Pod(lost.Pod); ok {
				Expect(l.MasterLinkUp).To(BeFalse(), "the first replica recovered before the second fault: no overlap")
			}
			ownerUID, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())

			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), lost.Pod, lostUID, podReplaceBudget)).To(Succeed())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), owner.Pod, ownerUID, podReplaceBudget)).To(Succeed())
			fx.waitRecovered("a replica and the primary of the same shard")
			fx.checkProbe("a replica and the primary of the same shard", start, time.Now(),
				framework.LimitsOverlappingFaults, 2)

			taken, found := fx.topology().OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves slots [%s]", shard)
			Expect(taken.Pod).To(Equal(kept.Pod), "the synchronized replica must take over the shard")
			fx.finish()
		})
	})

// indexOfPod returns the index of the pod in the list, or 0 if it is not there.
func indexOfPod(pods []e2e.RedisPodState, name string) int {
	for i, p := range pods {
		if p.Pod == name {
			return i
		}
	}
	return 0
}
