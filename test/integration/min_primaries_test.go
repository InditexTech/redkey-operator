// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1 "k8s.io/api/autoscaling/v1"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// Redis replaces a lost primary with its replica only if a majority of the primaries votes for it, and the lost one
// counts for the majority: with 1 or 2 primaries nobody can. The rule is in the CRD, so that every way of changing the
// topology goes through it (redkey-operator#290).
var _ = Describe("Minimum of primaries of a cluster with replicas (CEL)", func() {
	const rejected = "needs at least 3 primaries"
	ctx := context.Background()

	create := func(name, mode string, primaries, replicas int32) (*redisv1.Redkey, error) {
		rk := &redisv1.Redkey{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: redisv1.RedkeySpec{
				Mode: mode, Primaries: primaries, ReplicasPerPrimary: replicas, Ephemeral: true,
				Robin: redisv1.RobinSpec{Image: "redkey-robin:latest"},
			},
		}
		err := k8sClient.Create(ctx, rk)
		if err == nil {
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, rk))).To(Succeed()) })
		}
		return rk, err
	}
	update := func(rk *redisv1.Redkey, primaries, replicas int32) error {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rk), rk)).To(Succeed())
		rk.Spec.Primaries, rk.Spec.ReplicasPerPrimary = primaries, replicas
		return k8sClient.Update(ctx, rk)
	}
	scale := func(rk *redisv1.Redkey, primaries int32) error {
		return k8sClient.SubResource("scale").Update(ctx, rk,
			client.WithSubResourceBody(&autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: primaries}}))
	}

	DescribeTable("creating a Redkey", func(name, mode string, primaries, replicas int, accepted bool) {
		_, err := create(name, mode, int32(primaries), int32(replicas))
		if accepted {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring(rejected)))
	},
		Entry("1 primary with replicas is rejected", "minprim-1-1", redisv1.ModeCluster, 1, 1, false),
		Entry("2 primaries with replicas are rejected", "minprim-2-2", redisv1.ModeCluster, 2, 2, false),
		Entry("the default mode is a cluster too", "minprim-default", "", 2, 1, false),
		Entry("3 primaries with replicas are accepted", "minprim-3-1", redisv1.ModeCluster, 3, 1, true),
		Entry("a cluster with replicas can be created scaled to zero", "minprim-0-1", redisv1.ModeCluster, 0, 1, true),
		Entry("1 primary without replicas is accepted", "minprim-1-0", redisv1.ModeCluster, 1, 0, true),
		Entry("2 primaries without replicas are accepted", "minprim-2-0", redisv1.ModeCluster, 2, 0, true),
		Entry("a standalone is accepted", "minprim-standalone", redisv1.ModeStandalone, 1, 0, true),
	)

	It("rejects lowering the primaries of a cluster with replicas below 3, and lets it go to zero and back", func() {
		rk, err := create("minprim-scale", redisv1.ModeCluster, 3, 1)
		Expect(err).NotTo(HaveOccurred())

		Expect(update(rk, 2, 1)).To(MatchError(ContainSubstring(rejected)))
		Expect(scale(rk, 2)).To(MatchError(ContainSubstring(rejected)), "the scale subresource goes through the rule")
		Expect(scale(rk, 1)).To(MatchError(ContainSubstring(rejected)))
		Expect(scale(rk, 0)).To(Succeed())
		Expect(scale(rk, 3)).To(Succeed())
	})

	It("rejects adding replicas to fewer than 3 primaries, and accepts both changes at once", func() {
		rk, err := create("minprim-replicas", redisv1.ModeCluster, 1, 0)
		Expect(err).NotTo(HaveOccurred())

		Expect(update(rk, 1, 1)).To(MatchError(ContainSubstring(rejected)))
		Expect(update(rk, 3, 1)).To(Succeed())
		Expect(update(rk, 2, 0)).To(Succeed(), "removing the replicas in the same change allows fewer primaries")
	})
})
