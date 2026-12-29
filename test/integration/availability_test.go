// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// The API server prunes what the CRDs do not declare, so only a real one shows that spec.availability reaches Robin.
var _ = Describe("spec.availability", func() {
	ctx := context.Background()

	create := func(name string, availability *redisv1.Availability) error {
		cluster := newTestCluster(name, "default")
		cluster.Spec.Availability = availability
		err := k8sClient.Create(ctx, cluster)
		if err == nil {
			DeferCleanup(func() { deleteCluster(ctx, name, "default") })
		}
		return err
	}
	configAvailability := func(name string) *redisv1.Availability {
		GinkgoHelper()
		reconcileCluster(ctx, types.NamespacedName{Name: name, Namespace: "default"})
		configs := listConfigs(ctx, name, "default")
		Expect(configs).To(HaveLen(1))
		return configs[0].Spec.Availability
	}

	It("reaches the RedkeyConfig", func() {
		availability := &redisv1.Availability{Readiness: redisv1.ReadinessClusterAware, FailoverOnShutdown: true}
		Expect(create("availability-set", availability)).To(Succeed())

		Expect(configAvailability("availability-set")).To(Equal(availability))
	})

	It("stays unset in the RedkeyConfig when the Redkey does not set it", func() {
		Expect(create("availability-unset", nil)).To(Succeed())

		Expect(configAvailability("availability-unset")).To(BeNil())
	})

	It("rejects an unknown readiness", func() {
		err := create("availability-invalid", &redisv1.Availability{Readiness: "http"})

		Expect(err).To(MatchError(ContainSubstring("spec.availability.readiness")))
	})
})
