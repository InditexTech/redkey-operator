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

// Operations that change the topology of a cluster with replicas, interrupted by faults. After each
// one the cluster must reach the topology that was requested with every replica synchronized, keep
// every control key, and serve a client.

// A scale-down keeps the lowest StatefulSet ordinals. These specs first move primaries onto the
// ordinals the shrink removes with coordinated failovers, so Robin has to fail a kept shard over to a
// surviving replica before the pods go away. No node that serves slots may go down during it.
var _ = Describe("Chaos with replicas: scale-down 4 to 3 primaries (ephemeral, 1 replica)",
	Label("chaos", "replicated", "scale-down"), func() {
		const (
			targetPrimaries = scaleDownTotal / 2
			targetTotal     = scaleDownTotal
		)
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-sd-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 4, 1, false))
			fx.startLoad()

			By("moving primaries onto the ordinals the scale-down removes")
			for _, s := range fx.topology().Pods {
				if s.Ordinal >= targetTotal && s.Myself.IsReplica() {
					fx.failover(s.Pod)
				}
			}
			fx.waitRecovered("the failovers that move primaries onto the removed ordinals")
			Expect(ownersOnRemovedOrdinals(fx)).To(HaveLen(2),
				"the spec needs primaries on the ordinals that the scale-down removes")
		})

		AfterEach(func() { fx.teardown() })

		scaleDown := func() {
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, targetPrimaries)).To(Succeed())
			fx.primaries = targetPrimaries
			fx.ranges = nil
		}

		It("scales down without taking down a node that serves slots", func() {
			probe := fx.startFailProbe()
			start := time.Now()
			scaleDown()
			fx.waitRecovered("a scale-down from 4 to 3 primaries")
			expectNoSlotOwnerDown(probe, "a scale-down")
			fx.checkProbe("scale-down", start, time.Now(), framework.LimitsReplicaFault, 0)
			fx.finish()
		})

		It("resumes after Robin restarts around the failover that moves a kept shard", Label("smoke"), func() {
			probe := fx.startFailProbe()
			start := time.Now()
			scaleDown()

			before := len(ownersOnRemovedOrdinals(fx))
			trigger := ""
			Eventually(func() bool {
				if fx.activeSubstatus() == redkeyv1beta1.SubstatusFailingOver {
					trigger = "the FailingOver substatus"
					return true
				}
				if len(ownersOnRemovedOrdinals(fx)) < before {
					trigger = "a kept shard already served by a surviving ordinal"
					return true
				}
				return false
			}, 5*time.Minute, 100*time.Millisecond).Should(BeTrue(), "the failover of a kept shard was not observed")
			GinkgoWriter.Printf("Restarting Robin after %s\n", trigger)
			fx.restartRobin()

			fx.waitRecovered("a Robin restart around the failover of a kept shard")
			expectNoSlotOwnerDown(probe, "a scale-down")
			fx.checkProbe("scale-down with a Robin restart", start, time.Now(), framework.LimitsReplicaFault, 1)
			fx.finish()
		})

		It("resumes after Robin restarts while an atomic slot migration is in progress", func() {
			probe := fx.startFailProbe()
			start := time.Now()
			fx.stallMigrations(true)
			scaleDown()

			By("waiting for an atomic slot migration in progress")
			var tasks []framework.MigrationTask
			Eventually(func() (int, error) {
				var err error
				tasks, err = framework.ActiveMigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
				return len(tasks), err
			}, 10*time.Minute, 500*time.Millisecond).Should(BeNumerically(">", 0), "no atomic slot migration started")
			GinkgoWriter.Printf("Atomic slot migrations in progress: %v\n", tasks)

			fx.restartRobin()
			By("verifying the migration outlives Robin while the new Robin retries")
			Consistently(func() (int, error) {
				active, err := framework.ActiveMigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
				return len(active), err
			}, 15*time.Second, time.Second).Should(BeNumerically(">", 0))

			fx.stallMigrations(false)
			fx.waitRecovered("a Robin restart during an atomic slot migration")
			expectNoSlotOwnerDown(probe, "a scale-down")
			fx.checkProbe("scale-down with a Robin restart during a migration", start, time.Now(),
				framework.LimitsReplicaFault, 1)
			fx.finish()
		})

		// A kept shard is served by a primary on an ordinal the shrink removes, and its replica, on a
		// surviving ordinal, has to take it over. The primary is lost abruptly as the scale-down starts.
		for _, kind := range []framework.AbruptKind{framework.AbruptKill, framework.AbruptCrash} {
			It(fmt.Sprintf("scales down when %s hits a kept shard that is being moved", abruptDesc(kind, true)),
				Label("abrupt"), func() {
					start := time.Now()
					victims := ownersOnRemovedOrdinals(fx)
					Expect(victims).NotTo(BeEmpty())
					scaleDown()

					// The pod is on an ordinal the shrink removes: it is not replaced, so there is nothing
					// to wait for but the recovery of the cluster.
					fx.inject(faultPlan{victims: []string{victims[0]}, abrupt: kind})
					fx.waitRecovered(abruptDesc(kind, true) + " during a scale-down from 4 to 3 primaries")
					limits := framework.LimitsOperation
					if kind == framework.AbruptCrash {
						// The pod is recreated, which costs a failover, and the scale-down goes on after it.
						limits = abruptLimits(kind, true).WithRecovery(framework.RecoveryScaleDownWithCrash)
					}
					fx.checkProbe("scale-down with "+abruptDesc(kind, true), start, time.Now(), limits, 1)
					fx.finish()
				})
		}
	})

// scaleDownTotal is the number of Redis pods the scale-down specs scale down to: 3 primaries with one
// replica each.
const scaleDownTotal = 6

// ownersOnRemovedOrdinals returns the slot owners on the ordinals the scale-down removes.
func ownersOnRemovedOrdinals(fx *replicatedFixture) []string {
	var pods []string
	for _, owner := range fx.topology().SlotOwners() {
		if owner.Ordinal >= scaleDownTotal {
			pods = append(pods, owner.Pod)
		}
	}
	return pods
}

// A scale-up moves slots to the new primary with atomic slot migration. The faults hit while the
// migrations are held in progress: a replica, and the source primary of a migration. Redis fails the
// source over to its replica and the migration completes against it.
var _ = Describe("Chaos with replicas: scale-up 3 to 4 primaries (ephemeral, 1 replica)",
	Label("chaos", "replicated", "scale-up"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-su-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
			fx.startLoad()
		})

		AfterEach(func() { fx.teardown() })

		// scaleUpAndWaitForMigration scales up with every migration held in progress and returns the
		// topology and the tasks seen.
		scaleUpAndWaitForMigration := func() (*e2e.Topology, []framework.MigrationTask) {
			fx.stallMigrations(true)
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
			fx.primaries = 4
			fx.ranges = nil

			By("waiting for an atomic slot migration in progress")
			var tasks []framework.MigrationTask
			Eventually(func() (int, error) {
				var err error
				tasks, err = framework.ActiveMigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
				return len(tasks), err
			}, 10*time.Minute, 500*time.Millisecond).Should(BeNumerically(">", 0), "no atomic slot migration started")
			GinkgoWriter.Printf("Atomic slot migrations in progress: %v\n", tasks)
			return fx.topology(), tasks
		}

		// sourcePod returns the pod of the node that is the source of a task.
		sourcePod := func(t *e2e.Topology, tasks []framework.MigrationTask) e2e.RedisPodState {
			for _, task := range tasks {
				for _, s := range t.Pods {
					if s.Myself.ID == task.Source && s.Myself.IsPrimary() {
						return s
					}
				}
			}
			Fail(fmt.Sprintf("no primary is the source of a migration in progress: %v", tasks))
			return e2e.RedisPodState{}
		}

		It("recovers a replica deleted during the rebalance", func() {
			start := time.Now()
			t, tasks := scaleUpAndWaitForMigration()
			source := sourcePod(t, tasks)
			replica := t.ReplicasOf(source.Myself.ID)[0].Pod

			By(fmt.Sprintf("deleting the replica %s of the migration source %s", replica, source.Pod))
			uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), replica)
			Expect(err).NotTo(HaveOccurred())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), replica, uid, podReplaceBudget)).To(Succeed())

			fx.stallMigrations(false)
			fx.waitRecovered("a replica deleted during the rebalance of a scale-up")
			fx.checkProbe("scale-up with a replica deleted", start, time.Now(), framework.LimitsReplicaFault, 1)
			fx.finish()
		})

		It("recovers a migration source deleted during the rebalance", Label("smoke"), func() {
			start := time.Now()
			t, tasks := scaleUpAndWaitForMigration()
			source := sourcePod(t, tasks)
			successor := t.ReplicasOf(source.Myself.ID)[0].Pod

			By(fmt.Sprintf("deleting the migration source %s; %s must take over", source.Pod, successor))
			uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), source.Pod)
			Expect(err).NotTo(HaveOccurred())
			// The surviving nodes still hold the other migrations: let them continue. The replica that
			// takes the shard over never had the stall, so the orphaned migration completes against it.
			fx.stallMigrations(false)
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), source.Pod, uid, podReplaceBudget)).To(Succeed())

			fx.waitRecovered("a migration source deleted during the rebalance of a scale-up")
			fx.checkProbe("scale-up with a migration source deleted", start, time.Now(), framework.LimitsPrimaryFault, 1)
			fx.finish()
		})

		// The same fault, but abrupt: the source gets no chance to shut down, or is cut off from the
		// cluster while it still serves clients.
		for _, kind := range []framework.AbruptKind{
			framework.AbruptCrash, framework.AbruptKill, framework.AbruptOOM, framework.AbruptPartition,
		} {
			It(fmt.Sprintf("recovers from %s on a migration source during the rebalance", abruptDesc(kind, true)),
				Label("abrupt"), func() {
					if kind == framework.AbruptPartition && !fx.partitionPossible() {
						Skip("the pods cannot be partitioned in this cluster")
					}
					start := time.Now()
					t, tasks := scaleUpAndWaitForMigration()
					source := sourcePod(t, tasks)
					successor := t.ReplicasOf(source.Myself.ID)[0].Pod

					By(fmt.Sprintf("%s: %s, and %s must take over", abruptDesc(kind, true), source.Pod, successor))
					faults := fx.inject(faultPlan{victims: []string{source.Pod}, abrupt: kind})
					// The surviving nodes still hold the other migrations: let them continue.
					fx.stallMigrations(false)
					fx.awaitFaults(faults)

					fx.waitRecovered(abruptDesc(kind, true) + " on a migration source during the rebalance of a scale-up")
					fx.checkProbe("scale-up with "+abruptDesc(kind, true)+" on a migration source", start, time.Now(),
						abruptLimits(kind, true), 1)
					fx.finish()
				})
		}
	})

// Changing the replicas per primary adds or removes pods without moving slots. Robin is restarted
// while the new replicas synchronize; when the number goes back down every shard must keep one
// synchronized replica, not just the right number of pods.
var _ = Describe("Chaos with replicas: replicas per primary 1 to 2 to 1 (ephemeral, 3 primaries)",
	Label("chaos", "replicated", "replicas"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-rp-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false))
			fx.startLoad()
		})

		AfterEach(func() { fx.teardown() })

		setReplicas := func(n int32) {
			Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
				c.Spec.ReplicasPerPrimary = n
			})).To(Succeed())
			fx.replicas = int(n)
		}

		// Robin read the cluster membership from ordinal 0 and attached the replicas by position, so a
		// primary on ordinal 0 recreated empty while replicas were being added made it treat the whole
		// cluster as new and point replicas that held data at the empty node: most control keys were
		// lost. Roles must come from the live topology.
		deleteOrdinalZeroPrimary := func(when string, reached func() bool) {
			t := fx.topology()
			pod, found := t.Pod(clusterName + "-0")
			Expect(found).To(BeTrue())
			Expect(pod.IsSlotOwner()).To(BeTrue(), "the spec needs a primary on ordinal 0")

			start := time.Now()
			setReplicas(2)
			By(fmt.Sprintf("waiting until %s", when))
			Eventually(reached).WithTimeout(5*time.Minute).WithPolling(100*time.Millisecond).Should(BeTrue(),
				"%s was not observed", when)

			By("deleting the primary on ordinal 0")
			uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), pod.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), pod.Pod, uid, podReplaceBudget)).To(Succeed())
			fx.waitRecovered("the primary of ordinal 0 deleted while replicas are added")
			fx.checkProbe("replicas added with the primary of ordinal 0 deleted", start, time.Now(),
				framework.LimitsPrimaryFault, 1)
			fx.finish()
		}

		It("keeps every key when the primary of ordinal 0 is deleted while the new replica pods start",
			Label("smoke"), func() {
				deleteOrdinalZeroPrimary("the operation is under way", func() bool { return fx.activeSubstatus() != "" })
			})

		It("keeps every key when the primary of ordinal 0 is deleted once the new replica pods are up", func() {
			deleteOrdinalZeroPrimary("the new replica pods are up", func() bool {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				return err == nil && len(t.Pods) >= 9
			})
		})

		It("keeps a synchronized replica per shard when Robin restarts during the synchronization", func() {
			start := time.Now()
			setReplicas(2)

			By("waiting for a new replica to be synchronizing")
			Eventually(func() bool {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				if err != nil || len(t.Pods) != 9 {
					return false
				}
				for _, s := range t.Pods {
					if s.Myself.IsReplica() && !s.MasterLinkUp {
						return true
					}
				}
				return false
			}, 5*time.Minute, 300*time.Millisecond).Should(BeTrue(), "no replica was seen synchronizing")
			fx.restartRobin()
			fx.waitRecovered("a Robin restart while the new replicas synchronize")

			setReplicas(1)
			fx.waitRecovered("going back to one replica per primary")
			fx.checkProbe("replicas 1 to 2 to 1", start, time.Now(), framework.LimitsReplicaFault, 1)
			fx.finish()
		})
	})
