// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"slices"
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

		// The new primary could still talk to the one that was cut off, because its pod did not exist when the partition
		// was applied: it got slots, did not vote the other one failed, and nobody took its shard over (#311).
		It("fails over a primary that is cut off while the new pods start", Label("abrupt"), func() {
			if !fx.partitionPossible() {
				Skip("the pods cannot be partitioned in this cluster")
			}
			t := fx.topology()
			owner := t.SlotOwners()[0]
			shard := owner.SlotRange()
			successor := linkedReplica(t, owner)
			peers, err := framework.RedisPeerIPs(ctx, k8sClientset, fx.ns(), clusterName, owner.Pod)
			Expect(err).NotTo(HaveOccurred())

			start := time.Now()
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
			fx.primaries = 4
			fx.ranges = nil
			By("waiting for the new pods")
			Eventually(func() ([]string, error) {
				return framework.RedisPeerIPs(ctx, k8sClientset, fx.ns(), clusterName, owner.Pod)
			}).WithTimeout(2 * time.Minute).WithPolling(100 * time.Millisecond).Should(HaveLen(len(peers) + 2))

			By(fmt.Sprintf("cutting %s off by the addresses known before the scale-up; %s must take over", owner.Pod, successor))
			fx.markFault()
			h, err := framework.PartitionPod(ctx, k8sClientset, fx.ns(), owner.Pod, framework.GetK6Image(), peers,
				fx.partitionDuration())
			Expect(err).NotTo(HaveOccurred())
			applied := time.Now()
			Eventually(func() bool {
				pod, found := fx.topology().Pod(successor)
				return found && pod.IsSlotOwner()
			}).WithTimeout(fx.partitionDuration()).WithPolling(500*time.Millisecond).Should(BeTrue(),
				"no replica took the shard [%s] over while its primary was cut off", shard)
			GinkgoWriter.Printf("PARTITION %s: %s took over %s after it was applied\n", owner.Pod, successor,
				time.Since(applied).Round(time.Second))
			Expect(h.Wait(ctx, fx.partitionDuration()+time.Minute)).To(Succeed())

			fx.waitRecovered("a primary cut off while the new pods of a scale-up start")
			fx.checkProbe("scale-up with a primary cut off", start, time.Now(),
				abruptLimits(framework.AbruptPartition, true), 1)
			fx.finish()
		})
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

// A change of replicas must move no slot (redkey-robin#148). Going from two replicas per primary to one removes
// the three highest ordinals, and when the primary of a shard and both its replicas are on them, the shard has no
// pod that survives the shrink. In run 50189930533 Robin drained such a shard with a rebalance onto a surviving pod
// that had come back empty, and the rebalance also moved a slot between two kept shards. The surviving empty pod
// must take the shard by replication and a coordinated failover instead.
var _ = Describe("Chaos with replicas: replicas per primary 2 to 1 (ephemeral, 3 primaries)",
	Label("chaos", "replicated", "replicas", "r2"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		// The old primary still claims its slots while it is cut off, and Robin counted the shard twice: it took the new
		// primary for a surplus one and drained it (redkey-robin#267, run 53180440617).
		It("moves no slot while the former primary of a shard is cut off", Label("abrupt"), func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-r21c-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 2, false))
			if !fx.partitionPossible() {
				Skip("the pods cannot be partitioned in this cluster")
			}
			fx.startLoad()
			const survivors = 6 // 3 primaries with 1 replica each
			survives := func(s e2e.RedisPodState) bool { return s.Ordinal < survivors }
			t := fx.topology()
			var owner e2e.RedisPodState
			for _, o := range t.SlotOwners() {
				if survives(o) && !slices.ContainsFunc(t.ReplicasOf(o.Myself.ID), survives) {
					owner = o
				}
			}
			Expect(owner.Pod).NotTo(BeEmpty(), "no shard has both replicas on removed ordinals: %s", t)
			shard := owner.SlotRange()
			baseline, err := framework.MigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
			Expect(err).NotTo(HaveOccurred())
			peers, err := framework.RedisPeerIPs(ctx, k8sClientset, fx.ns(), clusterName, owner.Pod)
			Expect(err).NotTo(HaveOccurred())

			By("stopping the operator and Robin")
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

			// Long enough for Robin to start and plan the scale-down while the node is still cut off.
			const cutOff = 90 * time.Second
			By(fmt.Sprintf("cutting %s, the primary of [%s], off for %s", owner.Pod, shard, cutOff))
			fx.markFault()
			h, err := framework.PartitionPod(ctx, k8sClientset, fx.ns(), owner.Pod, framework.GetK6Image(), peers, cutOff)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				return slices.ContainsFunc(fx.topology().SlotOwners(), func(o e2e.RedisPodState) bool {
					return !survives(o) && o.SlotRange() == shard
				})
			}).WithTimeout(30*time.Second).WithPolling(500*time.Millisecond).Should(BeTrue(), "no replica took [%s] over", shard)

			By("changing to one replica per primary, and starting the operator and Robin")
			Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
				c.Spec.ReplicasPerPrimary = 1
			})).To(Succeed())
			fx.replicas = 1
			Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
			Eventually(func() (int, error) {
				current, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
				return len(current), err
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(BeNumerically(">", len(configs)),
				"the operator created no configuration")
			Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			Expect(h.Wait(ctx, cutOff+time.Minute)).To(Succeed())

			fx.waitRecovered("replicas 2 to 1 with the former primary of a shard cut off")
			tasks, err := framework.MigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			for _, task := range tasks {
				Expect(baseline).To(ContainElement(HaveField("ID", task.ID)), "the change of replicas migrated slots")
			}
			fx.finish()
		})

		It("hands a shard with no surviving pod to a surviving empty pod without moving slots", func() {
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-r21-%d", GinkgoParallelProcess()),
				framework.ReplicatedClusterOptions(clusterName, "", 3, 2, false))
			fx.startLoad()
			const survivors = 6 // 3 primaries with 1 replica each
			ordinal := func(pod string) int {
				var o int
				_, err := fmt.Sscanf(pod[len(clusterName)+1:], "%d", &o)
				Expect(err).NotTo(HaveOccurred())
				return o
			}

			By("finding a shard whose replicas are both on ordinals that the shrink removes")
			t := fx.topology()
			var owner e2e.RedisPodState
			var removed []e2e.RedisPodState
			for _, o := range t.SlotOwners() {
				replicas := t.ReplicasOf(o.Myself.ID)
				if ordinal(o.Pod) < survivors && len(replicas) == 2 &&
					ordinal(replicas[0].Pod) >= survivors && ordinal(replicas[1].Pod) >= survivors {
					owner, removed = o, replicas
					break
				}
			}
			Expect(removed).To(HaveLen(2), "no shard has both replicas on removed ordinals: %s", t)
			shard := owner.SlotRange()

			By(fmt.Sprintf("moving the primary of [%s] from %s to %s, on a removed ordinal",
				shard, owner.Pod, removed[0].Pod))
			_, stderr, err := e2e.ExecInPodContext(ctx, fx.ns(), removed[0].Pod, framework.RedisContainer,
				"redis-cli cluster failover")
			Expect(err).NotTo(HaveOccurred(), "CLUSTER FAILOVER on %s: %s", removed[0].Pod, stderr)
			Eventually(func(g Gomega) {
				t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				served, found := t.OwnerOf(shard)
				g.Expect(found).To(BeTrue())
				g.Expect(served.Pod).To(Equal(removed[0].Pod))
				g.Expect(t.ReplicasOf(served.Myself.ID)).To(HaveLen(2))
			}, 2*time.Minute, time.Second).Should(Succeed(), "the coordinated failover did not complete")
			baseline, err := framework.MigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())

			// With Robin down, the old primary (now a replica on a surviving ordinal) is recreated empty, as a node
			// drain or a fault would leave it, and the change of replicas is requested. When Robin comes back the
			// shard has no pod on a surviving ordinal, and the recreated pod is a surviving primary without slots.
			// The operator is stopped too, or it would start Robin again, and it is started before Robin so that the
			// first cycle of Robin finds the change pending: a Robin with nothing to apply attaches the empty pod
			// to the shard that lacks a replica, which is not the case of the run.
			By("stopping the operator and Robin")
			Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
			Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
			configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
			Expect(err).NotTo(HaveOccurred())
			start := time.Now()
			By(fmt.Sprintf("recreating %s empty", owner.Pod))
			uid, err := framework.DeletePodNamed(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), owner.Pod, uid, podReplaceBudget)).To(Succeed())
			By("changing to one replica per primary")
			Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
				c.Spec.ReplicasPerPrimary = 1
			})).To(Succeed())
			fx.replicas = 1
			By("starting the operator and waiting for the new configuration, then Robin")
			Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
			Eventually(func() int {
				current, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
				if err != nil {
					return len(configs)
				}
				return len(current)
			}, 2*time.Minute, time.Second).Should(BeNumerically(">", len(configs)), "the operator created no configuration")
			Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

			fx.waitRecovered("replicas 2 to 1 with a shard that has no surviving pod")
			served, found := fx.topology().OwnerOf(shard)
			Expect(found).To(BeTrue(), "no node serves [%s]", shard)
			Expect(ordinal(served.Pod)).To(BeNumerically("<", survivors))

			By("verifying that no slot was migrated")
			tasks, err := framework.MigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			var migrated []framework.MigrationTask
			for _, task := range tasks {
				if !slices.ContainsFunc(baseline, func(b framework.MigrationTask) bool { return b.ID == task.ID }) {
					migrated = append(migrated, task)
				}
			}
			Expect(migrated).To(BeEmpty(), "the change of replicas migrated slots")

			fx.checkProbe("replicas 2 to 1 with a shard that has no surviving pod", start, time.Now(),
				framework.LimitsOperation, 1)
			fx.finish()
		})
	})
