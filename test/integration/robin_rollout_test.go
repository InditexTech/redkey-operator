// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	redisv1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

// A configuration created while the previous Robin runs is applied by it and not by the one it is for
// (redkey-operator#307). There is no Deployment controller here: the tests write the status of the rollout and the
// pods.
var _ = Describe("A spec change while the previous Robin runs", func() {
	const namespace = "default"
	var (
		ctx   = context.Background()
		name  string
		key   types.NamespacedName
		count int
	)

	robinPod := func(podName, hash string) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace, Labels: map[string]string{
				clusterLabel: name, "redkey.inditex.dev/component": "robin", appsv1.DefaultDeploymentUniqueLabelKey: hash,
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "robin", Image: "robin"}}},
		}
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
		return pod
	}
	rollout := func(replicas, updated int32) {
		GinkgoHelper()
		var d appsv1.Deployment
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-robin", Namespace: namespace}, &d)).To(Succeed())
		d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas = d.Generation, replicas, updated
		Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
	}
	change := func(mutate func(*redisv1.Redkey)) {
		GinkgoHelper()
		var c redisv1.Redkey
		Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
		mutate(&c)
		Expect(k8sClient.Update(ctx, &c)).To(Succeed())
	}
	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		res, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	redkey := func() redisv1.Redkey {
		GinkgoHelper()
		var c redisv1.Redkey
		Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
		return c
	}
	expectWaiting := func() {
		GinkgoHelper()
		c := redkey()
		pending := meta.FindStatusCondition(c.Status.Conditions, "ConfigPending")
		Expect(pending).NotTo(BeNil())
		Expect(pending.Status).To(Equal(metav1.ConditionTrue))
		Expect(pending.Reason).To(Equal("WaitingForRobin"))
		Expect(pending.Message).To(ContainSubstring("the previous Robin is still running"))
		Expect(meta.IsStatusConditionFalse(c.Status.Conditions, "Ready")).To(BeTrue())
		Expect(c.Status.Phase).To(Equal("Configuring"))
		Expect(c.Status.ObservedGeneration).To(BeNumerically("<", c.Generation))
	}

	BeforeEach(func() {
		count++
		name = fmt.Sprintf("robin-rollout-%d", count)
		key = types.NamespacedName{Name: name, Namespace: namespace}
		setupAppliedReadyCluster(ctx, name, namespace)
		DeferCleanup(func() {
			c := redkey()
			c.Finalizers = nil
			Expect(k8sClient.Update(ctx, &c)).To(Succeed())
			_ = k8sClient.Delete(ctx, &c)
		})
		rollout(1, 1)
		Expect(k8sClient.Create(ctx, robinPod(name+"-old", "a"))).To(Succeed())
	})

	It("waits for it to be gone and creates one config, for the last change", func() {
		change(func(c *redisv1.Redkey) { c.Spec.Robin.Image, c.Spec.Image = "redkey-robin:new", "redis:new" })
		Expect(reconcileOnce().RequeueAfter).To(BeNumerically(">", 0))
		Expect(listConfigs(ctx, name, namespace)).To(HaveLen(1), "the rollout has not begun")
		expectWaiting()

		rollout(2, 1)
		Expect(k8sClient.Create(ctx, robinPod(name+"-new", "b"))).To(Succeed())
		change(func(c *redisv1.Redkey) { c.Spec.Image = "redis:newer" })
		reconcileOnce()
		Expect(listConfigs(ctx, name, namespace)).To(HaveLen(1))
		expectWaiting()

		rollout(1, 1)
		old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-old", Namespace: namespace}}
		Expect(k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0))).To(Succeed())
		reconcileOnce()
		configs := listConfigs(ctx, name, namespace)
		Expect(configs).To(HaveLen(2))
		Expect(configs[1].Spec.Image).To(Equal("redis:newer"))
		c := redkey()
		Expect(c.Status.ObservedGeneration).To(Equal(c.Generation))
		Expect(meta.FindStatusCondition(c.Status.Conditions, "ConfigPending").Reason).NotTo(Equal("WaitingForRobin"))
	})

	It("waits for it to scale to zero too", func() {
		change(func(c *redisv1.Redkey) { c.Spec.Robin.Image, c.Spec.Primaries = "redkey-robin:new", 0 })
		Expect(reconcileOnce().RequeueAfter).To(BeNumerically(">", 0))
		Expect(listConfigs(ctx, name, namespace)).To(HaveLen(1))
		expectWaiting()

		rollout(1, 1)
		reconcileOnce()
		configs := listConfigs(ctx, name, namespace)
		Expect(configs).To(HaveLen(2))
		Expect(configs[1].Spec.Primaries).To(BeZero())
	})

	It("does not wait when the change is not of Robin", func() {
		change(func(c *redisv1.Redkey) { c.Spec.Image = "redis:new" })
		reconcileOnce()
		Expect(listConfigs(ctx, name, namespace)).To(HaveLen(2))
	})
})
