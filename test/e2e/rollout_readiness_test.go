// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/e2e/framework"
)

// The Ready condition of a Redkey confirms its desired generation only once the configuration that carries it has been
// applied (redkey-operator#253). It used to be published from the configuration that was applied before it as soon as
// the new one existed, until Robin started it: a consumer that waits for Ready saw a change as applied that Robin had
// not begun.
var _ = Describe("Rollout readiness", Ordered, Label("upgrade", "readiness"), func() {
	const clusterName = "rollout-readiness"

	var (
		suiteCtx context.Context
		ctx      context.Context
		ns       *corev1.Namespace
	)

	framework.SetupSpecContexts(&suiteCtx, &ctx, 30*time.Minute)

	BeforeAll(func() {
		var err error
		ns, err = framework.CreateNamespace(suiteCtx, k8sClient, "e2e-readiness")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if ns != nil {
			_ = framework.DeleteRedkey(suiteCtx, k8sClient, clusterName, ns.Name)
			_ = framework.DeleteNamespace(suiteCtx, k8sClient, ns)
		}
	})

	AfterEach(func() {
		framework.CollectDebugInfoOnFailure(k8sClient, ns.Name)
	})

	// carriedGeneration is the generation that a config was created for.
	carriedGeneration := func(config *redkeyv1beta1.RedkeyConfig) int64 {
		generation, err := strconv.ParseInt(config.Annotations["redkey.inditex.dev/cluster-generation"], 10, 64)
		if err != nil {
			return 0
		}
		return generation
	}

	It("creates a cluster and reaches Ready", func() {
		opts := framework.DefaultClusterOptions(clusterName, ns.Name)
		opts.Primaries = 3
		opts.ReplicasPerPrimary = 0
		opts.PurgeKeysOnRebalance = new(true) // fast upgrade: the cheapest way to have an operation that takes a while

		_, err := framework.CreateRedkey(ctx, k8sClient, opts)
		Expect(err).NotTo(HaveOccurred())
		_, err = framework.WaitForClusterReady(ctx, k8sClient, types.NamespacedName{Name: clusterName, Namespace: ns.Name},
			framework.CreationTimeout)
		Expect(err).NotTo(HaveOccurred())
	})

	It("is not Ready from the moment its spec changes until the config of the new generation is applied", func() {
		key := types.NamespacedName{Name: clusterName, Namespace: ns.Name}

		By("changing the Redis image")
		var generation int64
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cluster := &redkeyv1beta1.Redkey{}
			if err := k8sClient.Get(ctx, key, cluster); err != nil {
				return err
			}
			cluster.Spec.Image = getRedisUpgradeImage()
			if err := k8sClient.Update(ctx, cluster); err != nil {
				return err
			}
			generation = cluster.Generation
			return nil
		})).To(Succeed())

		By("watching Ready until the config of the new generation is applied")
		var sawNotReady bool
		var premature []string
		Eventually(func(g Gomega) {
			// The Redkey is read before the configs, so what the configs show is never older than what it published.
			cluster := &redkeyv1beta1.Redkey{}
			g.Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
			ready := meta.FindStatusCondition(cluster.Status.Conditions, "Ready")
			g.Expect(ready).NotTo(BeNil())

			configs := &redkeyv1beta1.RedkeyConfigList{}
			g.Expect(k8sClient.List(ctx, configs, client.InNamespace(ns.Name),
				client.MatchingLabels{"redkey.inditex.dev/cluster": clusterName})).To(Succeed())
			var highest *redkeyv1beta1.RedkeyConfig
			for i := range configs.Items {
				if highest == nil || configs.Items[i].Spec.Sequence > highest.Spec.Sequence {
					highest = &configs.Items[i]
				}
			}
			g.Expect(highest).NotTo(BeNil())

			confirmed := ready.Status == metav1.ConditionTrue && ready.ObservedGeneration >= generation
			applied := highest.Status.ConfigPhase == redkeyv1beta1.ConfigPhaseApplied && carriedGeneration(highest) >= generation
			if ready.Status == metav1.ConditionFalse && ready.ObservedGeneration >= generation {
				sawNotReady = true
			}
			if confirmed && !applied {
				premature = append(premature, fmt.Sprintf("Ready=True for generation %d while %s is %s",
					ready.ObservedGeneration, highest.Name, highest.Status.ConfigPhase))
			}
			g.Expect(confirmed && applied).To(BeTrue(), "Ready=%s (generation %d), %s is %s",
				ready.Status, ready.ObservedGeneration, highest.Name, highest.Status.ConfigPhase)
		}, framework.UpgradeTimeout, 250*time.Millisecond).Should(Succeed())

		Expect(premature).To(BeEmpty(), "Ready confirmed a generation whose config had not been applied")
		Expect(sawNotReady).To(BeTrue(), "Ready was never False for the new generation")
	})
})
