// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package chaos

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// Node drains with PodDisruptionBudget maxUnavailable 1 and strict anti-affinity so each Redis pod has
// its own node. They need a multi-node cluster (make test-chaos-drain) and are skipped otherwise.
//
// The drains go through the Eviction API, which enforces the PodDisruptionBudget, the way kubectl
// drain does. Each spec runs with the availability settings (cluster-aware readiness and failover on
// shutdown), where the budget must hold a second eviction until the replacement of the first pod has
// synchronized and the clients may only be redirected, and as a baseline with the TCP readiness, which
// only measures how long a replacement is Ready before the cluster is redundant and whether the budget
// lets a second eviction through meanwhile. Every spec requires recovery and no data loss. The second
// drain always targets another shard, so no spec deletes the last copy of a shard on purpose.

const (
	// drainWorkers is the number of workers the specs need: one per Redis pod and a free one where
	// the evicted pod can be scheduled.
	drainWorkers = 7
	evictTimeout = 5 * time.Minute
)

// antiAffinityOverride gives each Redis pod of the cluster its own node.
func antiAffinityOverride() *redkeyv1beta1.PartialStatefulSet {
	return &redkeyv1beta1.PartialStatefulSet{
		Spec: &redkeyv1beta1.PartialStatefulSetSpec{
			Template: &redkeyv1beta1.PartialPodTemplateSpec{
				Spec: redkeyv1beta1.PartialPodSpec{
					Affinity: &corev1.Affinity{
						PodAntiAffinity: &corev1.PodAntiAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
								LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
									"redkey.inditex.dev/cluster":   clusterName,
									"redkey.inditex.dev/component": "redis",
								}},
								TopologyKey: "kubernetes.io/hostname",
							}},
						},
					},
				},
			},
		},
	}
}

var _ = Describe(
	"Chaos with replicas: node drains (3 primaries, 1 replica, PodDisruptionBudget maxUnavailable 1)",
	Label("chaos", "replicated", "drain"), drainSpecs(false, true))

var _ = Describe(
	"Chaos with replicas: node drains with the TCP readiness, as a baseline (3 primaries, 1 replica)",
	Label("chaos", "replicated", "drain"), drainSpecs(false, false))

var _ = Describe(
	"Chaos with replicas, larger datasets: node drains (3 primaries, 1 replica, PodDisruptionBudget maxUnavailable 1)",
	Label("bigdata", "replicated", "drain"), drainSpecs(true, true))

var _ = Describe(
	"Chaos with replicas: a drain blocked by a shard that cannot synchronize (3 primaries, 1 replica)",
	Label("chaos", "replicated", "drain"), func() {
		var fx *replicatedFixture

		BeforeEach(func() {
			opts := framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false).WithAvailability()
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-wo-%d", GinkgoParallelProcess()), opts)
			fx.startLoad()
		})

		AfterEach(func() {
			fx.teardown()
		})

		It("holds an eviction while the shard is degraded and lets it through with readiness tcp", func() {
			owners := fx.topology().SlotOwners()
			stuck, other := owners[0], owners[1]
			replica := fx.topology().ReplicasOf(stuck.Myself.ID)[0]
			redisCLI := func(pod, command string) string {
				GinkgoHelper()
				out, _, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, "", "redis-cli "+command)
				Expect(err).NotTo(HaveOccurred())
				return out
			}
			uids := func() map[string]string {
				pods := map[string]string{}
				for _, s := range fx.topology().Pods {
					if s.Pod != other.Pod {
						pods[s.Pod] = fx.podUID(s.Pod)
					}
				}
				return pods
			}
			start := time.Now()

			// A primary that waits this long before it sends a full synchronization keeps its new replica without data.
			By(fmt.Sprintf("evicting %s, the replica of %s, which delays its synchronization", replica.Pod, stuck.Pod))
			Expect(redisCLI(stuck.Pod, "config set repl-diskless-sync-delay 600")).To(HavePrefix("OK"))
			uid := types.UID(fx.podUID(replica.Pod))
			blocked, err := framework.EvictPod(ctx, k8sClientset, fx.ns(), replica.Pod, evictTimeout)
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).To(BeZero(), "the budget must allow the first eviction of a healthy cluster")
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), replica.Pod, uid, podReplaceBudget)).To(Succeed())
			Eventually(func() string {
				return redisCLI(replica.Pod, "info replication")
			}, recoveryTimeout, time.Second).Should(And(
				ContainSubstring("role:slave"), ContainSubstring("master_link_status:down")))

			By(fmt.Sprintf("evicting %s, the primary of another shard, which the budget must hold", other.Pod))
			_, err = framework.EvictPod(ctx, k8sClientset, fx.ns(), other.Pod, 30*time.Second)
			Expect(apierrors.IsTooManyRequests(err)).To(BeTrue(), "the eviction was not held by the budget: %v", err)

			By("switching the readiness to tcp")
			before := uids()
			Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(r *redkeyv1beta1.Redkey) {
				r.Spec.Availability.Readiness = redkeyv1beta1.ReadinessTCP
			})).To(Succeed())
			otherUID := types.UID(fx.podUID(other.Pod))
			blocked, err = framework.EvictPod(ctx, k8sClientset, fx.ns(), other.Pod, evictTimeout)
			Expect(err).NotTo(HaveOccurred(), "the drain did not go on with readiness tcp")
			GinkgoWriter.Printf("WAYOUT: with readiness tcp the eviction was accepted after %s\n", blocked.Round(time.Second))
			Expect(uids()).To(Equal(before), "the change of readiness must restart no pod")

			Expect(redisCLI(stuck.Pod, "config set repl-diskless-sync-delay 5")).To(HavePrefix("OK"))
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), other.Pod, otherUID, podReplaceBudget)).
				To(Succeed())
			fx.waitRecovered("a drain that was blocked")
			fx.checkClient("drain that was blocked", start, time.Now(), framework.LimitsPlannedHandover, 2)
			fx.finish()
		})
	})

// drainSpecs returns the node-drain specs, with the availability settings or, as a baseline, without them. With
// bigdata the cluster holds CHAOS_BIGDATA_MIB MiB per primary (see replicated_bigdata_test.go): the replacement of a
// drained pod then synchronizes a whole shard, which the second drain has to wait for. Those specs log what the client
// saw instead of comparing it with the limits, log how long each took (BIGDATA) and require that no Redis container
// was restarted.
func drainSpecs(bigdata, available bool) func() {
	return func() {
		var fx *replicatedFixture
		var nodeOf map[string]string
		var perPrimaryMiB int
		var restore func()
		limits := framework.LimitsPrimaryFault
		label := "DRAIN baseline"
		if available {
			limits = framework.LimitsPlannedHandover
			label = "DRAIN"
		}

		BeforeEach(func() {
			workers, err := framework.WorkerNodes(ctx, k8sClientset)
			Expect(err).NotTo(HaveOccurred())
			schedulable := 0
			for _, w := range workers {
				if !w.Spec.Unschedulable {
					schedulable++
				}
			}
			if schedulable < drainWorkers {
				Skip(fmt.Sprintf("the drain specs need %d schedulable workers and the cluster has %d (use make test-chaos-drain)",
					drainWorkers, schedulable))
			}

			name := fmt.Sprintf("chaos-rep-dr-%d", GinkgoParallelProcess())
			if !available {
				name = fmt.Sprintf("chaos-rep-drb-%d", GinkgoParallelProcess())
			}
			opts := framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false)
			if bigdata {
				perPrimaryMiB = framework.BigdataMiB()
				restore = scaleTimeoutsForDataset(perPrimaryMiB)
				name = fmt.Sprintf("chaos-big-dr-%d", GinkgoParallelProcess())
				opts = framework.BigdataClusterOptions(clusterName, "", 3, 1, perPrimaryMiB)
			}
			if available {
				opts = opts.WithAvailability()
			} else {
				opts.Availability = nil
				opts.Pdb = redkeyv1beta1.Pdb{Enabled: true, PdbSizeUnavailable: intstr.FromInt32(1)}
			}
			opts.StatefulSetOverride = antiAffinityOverride()
			if bigdata {
				fx = newReplicatedFixtureWithBallast(name, opts,
					framework.BigdataBallastKeys(perPrimaryMiB, ballastSize), ballastSize)
				fx.logOnly = true
			} else {
				fx = newReplicatedFixture(name, opts)
			}
			fx.startLoad()

			By("verifying each Redis pod has its own node and the budget exists")
			nodeOf = map[string]string{}
			used := map[string]bool{}
			for _, s := range fx.topology().Pods {
				node, err := framework.PodNode(ctx, k8sClientset, fx.ns(), s.Pod)
				Expect(err).NotTo(HaveOccurred())
				Expect(used[node]).To(BeFalse(), "two Redis pods on node %s", node)
				used[node] = true
				nodeOf[s.Pod] = node
			}
			pdb, err := framework.PodDisruptionBudget(ctx, k8sClientset, fx.ns(), clusterName)
			Expect(err).NotTo(HaveOccurred())
			Expect(pdb.Spec.MaxUnavailable).NotTo(BeNil())
			Expect(pdb.Spec.MaxUnavailable.IntValue()).To(Equal(1))
		})

		AfterEach(func() {
			// The teardown fails a spec whose end-of-spec invariants do not hold; the nodes are restored anyway.
			if restore != nil {
				defer restore()
			}
			fx.teardown()
		})

		// bigdataDone logs how long a window took with the dataset and requires that no Redis container was
		// restarted: the dataset, with the fork of a synchronization, must fit the memory of the nodes.
		bigdataDone := func(what string, start time.Time) {
			GinkgoHelper()
			if bigdata {
				fx.logBigdata(what, start, perPrimaryMiB)
				fx.expectNoRedisRestarts()
			}
		}

		// cordon cordons a node for the spec and uncordons it when the spec ends.
		cordon := func(node string) {
			Expect(framework.SetNodeUnschedulable(ctx, k8sClientset, node, true)).To(Succeed())
			DeferCleanup(func() { _ = framework.SetNodeUnschedulable(ctx, k8sClientset, node, false) })
		}

		// redundant reports whether the cluster is back to its roles with every replica linked and
		// holding the control keys.
		redundant := func() bool {
			t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
			if err != nil || t.Verify(fx.primaries, fx.replicas) != nil {
				return false
			}
			gaps, err := framework.ReplicaControlKeyGaps(ctx, k8sClient, fx.ns(), clusterName)
			return err == nil && len(gaps) == 0
		}

		It("measures the drain of the node of a primary", func() {
			owner := fx.topology().SlotOwners()[0]
			node := nodeOf[owner.Pod]
			start := time.Now()

			By(fmt.Sprintf("draining node %s, which runs the primary %s", node, owner.Pod))
			cordon(node)
			uid, err := framework.PodUID(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			blocked, err := framework.EvictPod(ctx, k8sClientset, fx.ns(), owner.Pod, evictTimeout)
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).To(BeZero(), "the budget must allow the first eviction of a healthy cluster")

			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), owner.Pod, uid, podReplaceBudget)).To(Succeed())
			Expect(framework.WaitPodReady(ctx, k8sClientset, fx.ns(), owner.Pod, recoveryTimeout)).To(Succeed())
			ready := time.Since(start)
			if available {
				Expect(framework.ReplicaSynced(ctx, fx.ns(), owner.Pod)).To(Succeed(),
					"the replacement was Ready before it had synchronized")
			}
			moved, err := framework.PodNode(ctx, k8sClientset, fx.ns(), owner.Pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(moved).NotTo(Equal(node), "the evicted pod must be rescheduled on another node")

			Eventually(redundant, recoveryTimeout, time.Second).Should(BeTrue(), "the cluster did not become redundant again")
			restored := time.Since(start)
			GinkgoWriter.Printf("%s primary: replacement Ready after %s, roles and replica copies restored after %s\n",
				label, ready.Round(time.Second), restored.Round(time.Second))

			fx.waitRecovered("the drain of the node of a primary")
			fx.checkProbe("drain of the node of a primary", start, time.Now(), limits, 1)
			fx.finish()
			bigdataDone("a drain of the node of a primary", start)
		})

		It("measures a second drain right after the first, on another shard", func() {
			owners := fx.topology().SlotOwners()
			first, second := owners[0], owners[1]
			firstNode, secondNode := nodeOf[first.Pod], nodeOf[second.Pod]
			start := time.Now()

			By(fmt.Sprintf("draining node %s, which runs the primary %s", firstNode, first.Pod))
			cordon(firstNode)
			firstUID, err := framework.PodUID(ctx, k8sClientset, fx.ns(), first.Pod)
			Expect(err).NotTo(HaveOccurred())
			blocked, err := framework.EvictPod(ctx, k8sClientset, fx.ns(), first.Pod, evictTimeout)
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).To(BeZero(), "the budget must allow the first eviction of a healthy cluster")
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), first.Pod, firstUID, podReplaceBudget)).To(Succeed())
			if !available {
				Expect(framework.WaitPodReady(ctx, k8sClientset, fx.ns(), first.Pod, recoveryTimeout)).To(Succeed())
			}
			ready := time.Since(start)

			// The first node comes back, as it does when it has been upgraded, so the second evicted pod
			// has somewhere to go. The second drain starts before the first replacement has synchronized: as
			// soon as its Redis answers, or as soon as it is Ready in the baseline.
			Expect(framework.SetNodeUnschedulable(ctx, k8sClientset, firstNode, false)).To(Succeed())
			redundantAtSecond := redundant()
			By(fmt.Sprintf("draining node %s, which runs the primary %s of another shard; the first shard is redundant: %t",
				secondNode, second.Pod, redundantAtSecond))
			cordon(secondNode)
			secondUID, err := framework.PodUID(ctx, k8sClientset, fx.ns(), second.Pod)
			Expect(err).NotTo(HaveOccurred())
			secondStart := time.Now()
			blocked, err = framework.EvictPod(ctx, k8sClientset, fx.ns(), second.Pod, evictTimeout)
			Expect(err).NotTo(HaveOccurred(), "the second eviction was never allowed")
			switch {
			case available:
				GinkgoWriter.Printf("DRAIN second eviction: the budget blocked it for %s\n", blocked.Round(time.Second))
				Expect(framework.ReplicaSynced(ctx, fx.ns(), first.Pod)).To(Succeed(),
					"the second eviction was accepted before the first replacement had synchronized")
			case blocked > 0:
				GinkgoWriter.Printf("%s second eviction: the budget blocked it for %s\n", label, blocked.Round(time.Second))
			case redundantAtSecond:
				GinkgoWriter.Printf("%s second eviction: accepted at once, and the first shard was already redundant\n", label)
			default:
				GinkgoWriter.Printf("%s second eviction: GAP, accepted %s after the first replacement was Ready while "+
					"the first shard was not yet redundant\n", label, time.Since(start)-ready)
			}
			Expect(framework.WaitPodReplaced(ctx, k8sClientset, fx.ns(), second.Pod, secondUID, podReplaceBudget)).To(Succeed())

			Eventually(redundant, recoveryTimeout, time.Second).Should(BeTrue(), "the cluster did not become redundant again")
			GinkgoWriter.Printf("%s two drains: redundant again %s after the first eviction, %s after the second\n",
				label, time.Since(start).Round(time.Second), time.Since(secondStart).Round(time.Second))

			fx.waitRecovered("two consecutive node drains")
			fx.checkProbe("two consecutive node drains", start, time.Now(), limits, 2)
			fx.finish()
			bigdataDone("two consecutive node drains", start)
		})
	}
}
