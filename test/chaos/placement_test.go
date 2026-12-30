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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

// The placement of the replicas needs the multi-node cluster of the drains (make test-chaos-drain). The Redis pods
// are kept on three workers, two on each, so that every replica can be put on another node than its primary and, with
// four primaries, one of the three nodes holds the majority of them.
var _ = Describe(
	"Chaos with replicas: replicas on another node than their primary (3 primaries, 1 replica, 3 nodes)",
	Label("chaos", "replicated", "drain"), func() {
		var fx *replicatedFixture
		var nodes []string

		BeforeEach(func() {
			workers, err := framework.WorkerNodes(ctx, k8sClientset)
			Expect(err).NotTo(HaveOccurred())
			nodes = nil
			for _, w := range workers {
				if !w.Spec.Unschedulable && len(nodes) < 3 {
					nodes = append(nodes, w.Labels[corev1.LabelHostname])
				}
			}
			if len(nodes) < 3 {
				Skip(fmt.Sprintf("the placement spec needs 3 schedulable workers and the cluster has %d "+
					"(use make test-chaos-drain)", len(nodes)))
			}
			opts := framework.ReplicatedClusterOptions(clusterName, "", 3, 1, false)
			opts.StatefulSetOverride = spreadOnNodesOverride(nodes)
			fx = newReplicatedFixture(fmt.Sprintf("chaos-rep-pl-%d", GinkgoParallelProcess()), opts)
		})

		AfterEach(func() {
			fx.teardown()
		})

		// sharedShards returns the shards whose primary and replica run on the same node.
		sharedShards := func() []string {
			t := fx.topology()
			var shared []string
			for _, owner := range t.SlotOwners() {
				primaryNode, err := framework.PodNode(ctx, k8sClientset, fx.ns(), owner.Pod)
				Expect(err).NotTo(HaveOccurred())
				for _, replica := range t.ReplicasOf(owner.Myself.ID) {
					replicaNode, err := framework.PodNode(ctx, k8sClientset, fx.ns(), replica.Pod)
					Expect(err).NotTo(HaveOccurred())
					if replicaNode == primaryNode {
						shared = append(shared, fmt.Sprintf("%s and %s on %s", owner.Pod, replica.Pod, primaryNode))
					}
				}
			}
			return shared
		}
		placement := func() (metav1.ConditionStatus, string) {
			rk, err := framework.GetRedkey(ctx, k8sClient, fx.ns(), clusterName)
			if err != nil {
				return "", err.Error()
			}
			c := meta.FindStatusCondition(rk.Status.Conditions, redkeyv1beta1.ConditionNodePlacement)
			if c == nil {
				return "", ""
			}
			return c.Status, c.Message
		}

		It("places them apart when the cluster is created and scaled up, and reports the primary majority", func() {
			Expect(sharedShards()).To(BeEmpty(), "a shard has both copies on one node after the cluster was created")
			Eventually(func() metav1.ConditionStatus {
				status, _ := placement()
				return status
			}, recoveryTimeout, time.Second).Should(Equal(metav1.ConditionTrue))

			By("scaling up to 4 primaries")
			Expect(framework.ScaleCluster(ctx, k8sClient, fx.ns(), clusterName, 4)).To(Succeed())
			fx.primaries, fx.ranges = 4, nil
			fx.waitRecovered("a scale-up")
			Expect(sharedShards()).To(BeEmpty(), "a shard has both copies on one node after the scale-up")
			Eventually(func(g Gomega) {
				status, message := placement()
				g.Expect(status).To(Equal(metav1.ConditionFalse))
				g.Expect(message).To(ContainSubstring("of the 4 primaries"))
			}, recoveryTimeout, time.Second).Should(Succeed())
		})
	})

// spreadOnNodesOverride keeps the Redis pods on the given nodes, as many on each as possible.
func spreadOnNodesOverride(nodes []string) *redkeyv1beta1.PartialStatefulSet {
	return &redkeyv1beta1.PartialStatefulSet{Spec: &redkeyv1beta1.PartialStatefulSetSpec{
		Template: &redkeyv1beta1.PartialPodTemplateSpec{Spec: redkeyv1beta1.PartialPodSpec{
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: nodes,
					}}}},
				},
			}},
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.DoNotSchedule,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
					"redkey.inditex.dev/cluster":   clusterName,
					"redkey.inditex.dev/component": "redis",
				}},
			}},
		}},
	}}
}
