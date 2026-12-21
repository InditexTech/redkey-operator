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

	"github.com/inditextech/redkey-operator/test/chaos/framework"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// Robin promotes a surplus replica to an empty primary with a CLUSTER RESET SOFT and a CLUSTER MEET in two steps. A
// node that was reset keeps its ID and knows only itself, while the rest of the cluster keeps listing it, so no view
// says that it is cut off: it answers the pings of its peers but ignores what they say, since it does not know them. If
// Robin stops between the two steps nothing meets the node again, and the cluster stays split in two views for as long
// as it lives: redis-cli refuses to rebalance or fix it with "Nodes don't agree about configuration!" in every cycle
// (redkey-robin#203, run 50814209152: a scale-up of the soak stayed in Configuring for 22 minutes). The soak found it
// by chance, with Robin killed 28 ms after the reset.
//
// The spec builds that state without racing Robin: with the operator and Robin stopped, a replica is reset (soft) and
// not met, which leaves it isolated, and then Robin is started again. It must meet the node again and the cluster must
// converge to its topology, ephemeral or persistent.
var _ = Describe("Chaos with replicas: a node that was reset while the rest of the cluster still lists it",
	Label("chaos", "replicated", "abrupt"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		// metAgainTimeout is what Robin has to start, run a cycle and meet the node.
		const metAgainTimeout = 3 * time.Minute

		for _, persistent := range []bool{false, true} {
			name := "is met again by Robin (ephemeral)"
			var labels []any
			if persistent {
				name, labels = "is met again by Robin (persistent)", append(labels, Label("persistent"))
			}
			It(name, append(labels, func() {
				fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-iso-%d", GinkgoParallelProcess()),
					framework.ReplicatedClusterOptions(clusterName, "", 3, 1, persistent))
				// The window is built by stopping Robin and leaving the node isolated for as long as it is down, which a
				// client that asks it for the slots notices: only the data and the convergence are judged.
				fx.logOnly = true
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
				replicas := t.ReplicasOf(owners[0].Myself.ID)
				Expect(replicas).To(HaveLen(1), "%s", t)
				victim, total := replicas[0], fx.primaries*(1+fx.replicas)
				By(fmt.Sprintf("%s, the replica of %s [%s], is the node that will be reset", victim.Pod, owners[0].Pod,
					owners[0].SlotRange()))

				By("stopping the operator and Robin")
				Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
				Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

				start := time.Now()
				By("resetting " + victim.Pod + " (soft, so that it keeps its ID) and not meeting it")
				fx.markFault()
				redisCLI(victim.Pod, "redis-cli cluster reset soft")

				By("checking that the node knows only itself while the rest of the cluster lists it")
				Eventually(func(g Gomega) {
					t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
					g.Expect(err).NotTo(HaveOccurred())
					s, found := t.Pod(victim.Pod)
					g.Expect(found).To(BeTrue(), "%s is not running", victim.Pod)
					g.Expect(s.Nodes).To(HaveLen(1), "%s must list only itself: %s", victim.Pod, t)
					for _, p := range t.Pods {
						if p.Pod == victim.Pod {
							continue
						}
						g.Expect(slices.ContainsFunc(p.Nodes, func(n e2e.ClusterNode) bool { return n.ID == victim.Myself.ID })).
							To(BeTrue(), "%s must still list %s: %s", p.Pod, victim.Pod, t)
					}
				}, time.Minute, time.Second).Should(Succeed(), "the state of the isolated node was not built")

				By("starting the operator and then Robin")
				Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
				Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

				By("waiting for Robin to meet the node again")
				Eventually(func(g Gomega) {
					t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
					g.Expect(err).NotTo(HaveOccurred())
					s, found := t.Pod(victim.Pod)
					g.Expect(found).To(BeTrue(), "%s is not running", victim.Pod)
					g.Expect(s.Nodes).To(HaveLen(total), "%s still lists only the nodes it knows: %s", victim.Pod, t)
				}, metAgainTimeout, time.Second).Should(Succeed(),
					"Robin never met %s again, which the rest of the cluster still lists", victim.Pod)

				fx.waitRecovered("a replica that was reset while the rest of the cluster still listed it")
				fx.checkProbe("a replica reset while the cluster still lists it", start, time.Now(),
					framework.LimitsReplicaFault, 1)
				fx.finish()
			})...)
		}
	})
