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

// Going from two replicas per primary to one removes the three highest ordinals. When the primary of a shard and both
// its replicas are on them, the shard has no pod that survives the shrink, and when no pod of a surviving ordinal came
// back empty there is nothing to hand it to but a replica that another shard does not need (redkey-robin#195, run
// 50646392891: Robin logged `Scale down cannot proceed without losing data` and made no progress). That replica must
// take the shard over by replication and a coordinated failover, with no slot moved.
var _ = Describe("Chaos with replicas: replicas per primary 2 to 1 with a shard on the removed ordinals (3 primaries)",
	Label("chaos", "replicated", "replicas", "r2"), func() {
		var fx *replicatedFixture

		AfterEach(func() { fx.teardown() })

		for _, persistent := range []bool{false, true} {
			kind := "ephemeral"
			var labels []any
			if persistent {
				kind = "persistent"
				labels = append(labels, Label("persistent"))
			}
			It(fmt.Sprintf("hands the shard to a surplus replica of another shard without moving slots (%s)", kind),
				append(labels, func() {
					fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-r2s-%d", GinkgoParallelProcess()),
						framework.ReplicatedClusterOptions(clusterName, "", 3, 2, persistent))
					fx.startLoad()
					const survivors = 6 // 3 primaries with 1 replica each
					redisCLI := func(pod, command string) {
						GinkgoHelper()
						_, stderr, err := e2e.ExecInPodContext(ctx, fx.ns(), pod, framework.RedisContainer, command)
						Expect(err).NotTo(HaveOccurred(), "%s on %s: %s", command, pod, stderr)
					}

					By("finding a shard whose replicas are both on ordinals that the shrink removes")
					t := fx.topology()
					var owner e2e.RedisPodState
					var removed []e2e.RedisPodState
					for _, o := range t.SlotOwners() {
						replicas := t.ReplicasOf(o.Myself.ID)
						if o.Ordinal < survivors && len(replicas) == 2 &&
							replicas[0].Ordinal >= survivors && replicas[1].Ordinal >= survivors {
							owner, removed = o, replicas
							break
						}
					}
					Expect(removed).To(HaveLen(2), "no shard has both replicas on removed ordinals: %s", t)
					shard := owner.SlotRange()

					By(fmt.Sprintf("moving the primary of [%s] from %s to %s, on a removed ordinal",
						shard, owner.Pod, removed[0].Pod))
					redisCLI(removed[0].Pod, "redis-cli cluster failover")
					var served e2e.RedisPodState
					Eventually(func(g Gomega) {
						t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
						g.Expect(err).NotTo(HaveOccurred())
						var found bool
						served, found = t.OwnerOf(shard)
						g.Expect(found).To(BeTrue())
						g.Expect(served.Pod).To(Equal(removed[0].Pod))
						g.Expect(t.ReplicasOf(served.Myself.ID)).To(HaveLen(2))
					}, 2*time.Minute, time.Second).Should(Succeed(), "the coordinated failover did not complete")

					// The third removed ordinal is a replica of another shard: it joins the shard of the removed
					// ordinals and the old primary takes its place, so that the shard is served by removed ordinals
					// only and no pod is empty. Robin and the operator are stopped meanwhile (the operator would
					// restore Robin): the replicas of the shards are uneven between the two commands, and Robin
					// would spread them again.
					By("stopping the operator and Robin")
					Expect(framework.ScaleOperatorDown(ctx, k8sClientset, fx.ns())).To(Succeed())
					Expect(framework.ScaleRobinDown(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())
					t = fx.topology()
					var third e2e.RedisPodState
					for _, s := range t.Pods {
						if s.Ordinal >= survivors && s.Pod != removed[0].Pod && s.Pod != removed[1].Pod {
							third = s
						}
					}
					Expect(third.Pod).NotTo(BeEmpty(), "no third pod on a removed ordinal: %s", t)
					By(fmt.Sprintf("moving %s to the shard of %s and %s to the shard it leaves",
						third.Pod, served.Pod, owner.Pod))
					redisCLI(third.Pod, "redis-cli cluster replicate "+served.Myself.ID)
					redisCLI(owner.Pod, "redis-cli cluster replicate "+third.Myself.MasterID)
					Eventually(func(g Gomega) {
						t, err := e2e.GetTopology(ctx, k8sClient, fx.ns(), clusterName)
						g.Expect(err).NotTo(HaveOccurred())
						primary, found := t.OwnerOf(shard)
						g.Expect(found).To(BeTrue())
						members := []string{primary.Pod}
						for _, r := range t.ReplicasOf(primary.Myself.ID) {
							members = append(members, r.Pod)
						}
						g.Expect(members).To(HaveLen(3))
						for _, pod := range members {
							p, ok := t.Pod(pod)
							g.Expect(ok).To(BeTrue())
							g.Expect(p.Ordinal).To(BeNumerically(">=", survivors), "the shard is served by %v", members)
						}
					}, 3*time.Minute, time.Second).Should(Succeed(), "the shard was not moved onto the removed ordinals")
					baseline, err := framework.MigrationTasks(ctx, k8sClientset, fx.ns(), clusterName)
					Expect(err).NotTo(HaveOccurred())

					configs, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
					Expect(err).NotTo(HaveOccurred())
					previous := 0
					for i := range configs {
						previous = max(previous, configs[i].Spec.Sequence)
					}
					start := time.Now()
					By("changing to one replica per primary")
					Expect(framework.UpdateRedkey(ctx, k8sClient, fx.ns(), clusterName, func(c *redkeyv1beta1.Redkey) {
						c.Spec.ReplicasPerPrimary = 1
					})).To(Succeed())
					fx.replicas = 1
					By("starting the operator and waiting for the new configuration, then Robin")
					Expect(framework.ScaleOperatorUp(ctx, k8sClientset, fx.ns())).To(Succeed())
					// The operator restores Robin as soon as it starts, so the superseded configuration can be gone
					// by the time this looks: it is the sequence that says whether the new one exists.
					Eventually(func() int {
						current, err := e2e.ListConfigs(ctx, k8sClient, clusterName, fx.ns())
						if err != nil || len(current) == 0 {
							return previous
						}
						return current[len(current)-1].Spec.Sequence
					}, 2*time.Minute, time.Second).Should(BeNumerically(">", previous),
						"the operator created no configuration")
					Expect(framework.ScaleRobinUp(ctx, k8sClientset, fx.ns(), clusterName)).To(Succeed())

					fx.waitRecovered("replicas 2 to 1 with a shard on the removed ordinals")
					now, found := fx.topology().OwnerOf(shard)
					Expect(found).To(BeTrue(), "no node serves [%s]", shard)
					Expect(now.Ordinal).To(BeNumerically("<", survivors), "[%s] is served by %s", shard, now.Pod)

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

					fx.checkProbe("replicas 2 to 1 with a shard on the removed ordinals", start, time.Now(),
						framework.LimitsOperation, 0)
					fx.finish()
				})...)
		}
	})
