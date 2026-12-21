// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

var _ = Describe("Cleanup of Superseded Configs", func() {
	const namespace = "default"

	ctx := context.Background()

	defineKeepLastAppliedContext := func(description, clusterName, firstPhase string) {
		Context(description, Ordered, func() {
			namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

			BeforeAll(func() {
				configs := setupThreeConfigs(ctx, clusterName, namespace)

				configs[0].Status.ConfigPhase = firstPhase
				updateConfigStatus(ctx, &configs[0])
				configs[1].Status.ConfigPhase = redisv1.ConfigPhaseApplied
				updateConfigStatus(ctx, &configs[1])
			})

			AfterAll(func() {
				deleteCluster(ctx, clusterName, namespace)
			})

			It("should keep the last Applied config and newer ones", func() {
				reconcileCluster(ctx, namespacedName)

				configs := listConfigs(ctx, clusterName, namespace)
				Expect(configs).To(HaveLen(2))
				Expect(configs[0].Spec.Sequence).To(Equal(2))
				Expect(configs[1].Spec.Sequence).To(Equal(3))
			})
		})
	}

	Context("When only one config exists", Ordered, func() {
		const clusterName = "cleanup-single"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := newTestCluster(clusterName, namespace)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			// Create initial config via reconcile
			reconcileCluster(ctx, namespacedName)
			// Set the config as Applied (simulating Robin)
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[0])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should not delete when only one config exists", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			Expect(configs[0].Spec.Sequence).To(Equal(1))
		})
	})

	defineKeepLastAppliedContext("When leading configs are Applied", "cleanup-applied", redisv1.ConfigPhaseApplied)

	Context("When no Applied config exists", Ordered, func() {
		const clusterName = "cleanup-superseded"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := newTestCluster(clusterName, namespace)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Create 3 configs
			reconcileCluster(ctx, namespacedName)
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 5
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 7
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)

			// Set phases: [Superseded, Superseded, InProgress]
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(3))
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseSuperseded
			updateConfigStatus(ctx, &configs[0])
			configs[1].Status.ConfigPhase = redisv1.ConfigPhaseSuperseded
			updateConfigStatus(ctx, &configs[1])
			configs[2].Status.ConfigPhase = redisv1.ConfigPhaseInProgress
			updateConfigStatus(ctx, &configs[2])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should not delete any config", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(3))
			Expect(configs[0].Spec.Sequence).To(Equal(1))
			Expect(configs[0].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseSuperseded))
			Expect(configs[1].Spec.Sequence).To(Equal(2))
			Expect(configs[1].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseSuperseded))
			Expect(configs[2].Spec.Sequence).To(Equal(3))
			Expect(configs[2].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseInProgress))
		})
	})

	Context("When a later Applied exists after a non-terminal config", Ordered, func() {
		const clusterName = "cleanup-stops"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := newTestCluster(clusterName, namespace)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Create 3 configs
			reconcileCluster(ctx, namespacedName)
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 5
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 7
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)

			// Set phases: [Applied, Pending, Applied]
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(3))
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[0])
			// configs[1] stays Pending
			configs[2].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[2])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should delete everything older than the last Applied config", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			Expect(configs[0].Spec.Sequence).To(Equal(3))
		})
	})

	Context("When all configs are terminal", Ordered, func() {
		const clusterName = "cleanup-preserve-last"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := newTestCluster(clusterName, namespace)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Create 2 configs
			reconcileCluster(ctx, namespacedName)
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 5
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)

			// Set phases: [Applied, Applied]
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(2))
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[0])
			configs[1].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[1])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should never delete the last config even if terminal", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			Expect(configs[0].Spec.Sequence).To(Equal(2))
		})
	})

	defineKeepLastAppliedContext(
		"When leading configs are a mix of Applied and Superseded",
		"cleanup-mix",
		redisv1.ConfigPhaseSuperseded,
	)

	Context("When first config is Pending", Ordered, func() {
		const clusterName = "cleanup-noop-pending"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := newTestCluster(clusterName, namespace)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Create 2 configs
			reconcileCluster(ctx, namespacedName)
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 5
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)

			// Set phases: [Pending, Applied]
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(2))
			// configs[0] stays Pending
			configs[1].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[1])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should delete the Pending config because it is older than the last Applied", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			Expect(configs[0].Spec.Sequence).To(Equal(2))
		})
	})

	Context("When first config is InProgress", Ordered, func() {
		const clusterName = "cleanup-noop-inprogress"
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}

		BeforeAll(func() {
			cluster := &redisv1.Redkey{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: namespace,
				},
				Spec: redisv1.RedkeySpec{
					Ephemeral: true,
					Primaries: 3,
					Robin:     redisv1.RobinSpec{Image: "redkey-robin:latest"},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Create 2 configs
			reconcileCluster(ctx, namespacedName)
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries = 5
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)

			// Set phases: [InProgress, Applied]
			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(2))
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseInProgress
			updateConfigStatus(ctx, &configs[0])
			configs[1].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			updateConfigStatus(ctx, &configs[1])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should delete the InProgress config because it is older than the last Applied", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(1))
			Expect(configs[0].Spec.Sequence).To(Equal(2))
		})
	})

	// growConfigs creates the cluster and as many configs as total, one for each change of its primaries.
	growConfigs := func(clusterName string, total int) types.NamespacedName {
		namespacedName := types.NamespacedName{Name: clusterName, Namespace: namespace}
		Expect(k8sClient.Create(ctx, newTestCluster(clusterName, namespace))).To(Succeed())
		reconcileCluster(ctx, namespacedName)
		for range total - 1 {
			var cl redisv1.Redkey
			Expect(k8sClient.Get(ctx, namespacedName, &cl)).To(Succeed())
			cl.Spec.Primaries++
			Expect(k8sClient.Update(ctx, &cl)).To(Succeed())
			reconcileCluster(ctx, namespacedName)
		}
		Expect(listConfigs(ctx, clusterName, namespace)).To(HaveLen(total))
		return namespacedName
	}

	// redkey-operator#86: the cleanup is anchored at the last Applied config, so with none, or with superseded ones
	// after it, every config was kept. The history is capped at 10.
	Context("When no Applied config exists and the history is over the cap", Ordered, func() {
		const clusterName = "cleanup-cap-no-applied"
		var namespacedName types.NamespacedName

		BeforeAll(func() {
			namespacedName = growConfigs(clusterName, 13)
			// [Superseded x12, InProgress]: a spec that Robin never converges, each change superseding the last
			configs := listConfigs(ctx, clusterName, namespace)
			for i := range 12 {
				configs[i].Status.ConfigPhase = redisv1.ConfigPhaseSuperseded
				updateConfigStatus(ctx, &configs[i])
			}
			configs[12].Status.ConfigPhase = redisv1.ConfigPhaseInProgress
			updateConfigStatus(ctx, &configs[12])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should keep the 10 newest, the one in progress included", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(10))
			Expect(configs[0].Spec.Sequence).To(Equal(4))
			Expect(configs[9].Spec.Sequence).To(Equal(13))
			Expect(configs[9].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseInProgress))
		})
	})

	Context("When superseded configs follow the last Applied one and the history is over the cap", Ordered, func() {
		const clusterName = "cleanup-cap-after-applied"
		var namespacedName types.NamespacedName

		BeforeAll(func() {
			namespacedName = growConfigs(clusterName, 13)
			// [Applied, Superseded x11, InProgress]
			configs := listConfigs(ctx, clusterName, namespace)
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			configs[0].Status.Status = redisv1.ClusterStatusReady
			updateConfigStatus(ctx, &configs[0])
			for i := 1; i < 12; i++ {
				configs[i].Status.ConfigPhase = redisv1.ConfigPhaseSuperseded
				updateConfigStatus(ctx, &configs[i])
			}
			configs[12].Status.ConfigPhase = redisv1.ConfigPhaseInProgress
			updateConfigStatus(ctx, &configs[12])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should delete the oldest superseded ones and keep the last Applied and the last config", func() {
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(10))
			Expect(configs[0].Spec.Sequence).To(Equal(1))
			Expect(configs[0].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseApplied))
			Expect(configs[1].Spec.Sequence).To(Equal(5))
			Expect(configs[9].Spec.Sequence).To(Equal(13))
		})
	})

	// Robin applies the first config that is Pending or InProgress, one after another: the one in progress is not the
	// last, and deleting it would abandon the operation that it is running.
	Context("When the configs that are over the cap are not finished", Ordered, func() {
		const clusterName = "cleanup-cap-not-finished"
		var namespacedName types.NamespacedName

		BeforeAll(func() {
			namespacedName = growConfigs(clusterName, 13)
			// [Applied, InProgress, Pending x11]: an upgrade that cannot start, with the changes queued behind it
			configs := listConfigs(ctx, clusterName, namespace)
			configs[0].Status.ConfigPhase = redisv1.ConfigPhaseApplied
			configs[0].Status.Status = redisv1.ClusterStatusReady
			updateConfigStatus(ctx, &configs[0])
			configs[1].Status.ConfigPhase = redisv1.ConfigPhaseInProgress
			updateConfigStatus(ctx, &configs[1])
		})

		AfterAll(func() {
			deleteCluster(ctx, clusterName, namespace)
		})

		It("should delete none of them", func() {
			reconcileCluster(ctx, namespacedName)
			reconcileCluster(ctx, namespacedName)

			configs := listConfigs(ctx, clusterName, namespace)
			Expect(configs).To(HaveLen(13))
			Expect(configs[1].Spec.Sequence).To(Equal(2))
			Expect(configs[1].Status.ConfigPhase).To(Equal(redisv1.ConfigPhaseInProgress))
		})
	})
})
