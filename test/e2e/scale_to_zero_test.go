// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/e2e/framework"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// waitForScaledToZero waits until the cluster has Phase=Ready, 0 replicas, no Redis pods,
// no StatefulSet, and no Robin deployment.
func waitForScaledToZero(ctx context.Context, clusterName, clusterNs string) {
	key := types.NamespacedName{Name: clusterName, Namespace: clusterNs}

	By("waiting for the cluster to reach Ready with 0 replicas")
	Eventually(func(g Gomega) {
		cluster := &redkeyv1beta1.Redkey{}
		g.Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		g.Expect(cluster.Status.Phase).To(Equal(redkeyv1beta1.PhaseReady))
		g.Expect(cluster.Status.Replicas).To(Equal(int32(0)))
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

	By("verifying no Redis pods exist")
	Eventually(func(g Gomega) {
		pods := &corev1.PodList{}
		g.Expect(k8sClient.List(ctx, pods,
			client.InNamespace(clusterNs),
			client.MatchingLabels(framework.RedisPodLabels(clusterName)),
		)).To(Succeed())
		g.Expect(pods.Items).To(BeEmpty())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

	By("verifying StatefulSet is gone")
	Eventually(func() bool {
		var sts appsv1.StatefulSet
		err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: clusterNs}, &sts)
		return errors.IsNotFound(err)
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(BeTrue())

	By("verifying Robin deployment is gone")
	Eventually(func() bool {
		var deploy appsv1.Deployment
		err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-robin", Namespace: clusterNs}, &deploy)
		return errors.IsNotFound(err)
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(BeTrue())

	By("verifying no RedkeyConfigs remain")
	Eventually(func(g Gomega) {
		configs := &redkeyv1beta1.RedkeyConfigList{}
		g.Expect(k8sClient.List(ctx, configs,
			client.InNamespace(clusterNs),
			client.MatchingLabels{"redkey.inditex.dev/cluster": clusterName},
		)).To(Succeed())
		g.Expect(configs.Items).To(BeEmpty())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// waitForScaledToZeroConditions verifies the lifecycle and health conditions after scaling to zero.
func waitForScaledToZeroConditions(ctx context.Context, clusterName, clusterNs string) {
	key := types.NamespacedName{Name: clusterName, Namespace: clusterNs}
	expected := map[string]metav1.ConditionStatus{
		"Ready":         metav1.ConditionTrue,
		"ConfigPending": metav1.ConditionFalse,
		"Error":         metav1.ConditionFalse,
		"Progressing":   metav1.ConditionTrue,
	}
	for _, condType := range healthConditionTypes {
		expected[condType] = metav1.ConditionUnknown
	}

	By("verifying lifecycle conditions and Unknown health conditions with ScaledToZero reason")
	Eventually(func(g Gomega) {
		cluster := &redkeyv1beta1.Redkey{}
		g.Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		for condType, status := range expected {
			cond := meta.FindStatusCondition(cluster.Status.Conditions, condType)
			g.Expect(cond).NotTo(BeNil(), condType)
			g.Expect(cond.Status).To(Equal(status), condType)
			g.Expect(cond.Reason).To(Equal("ScaledToZero"), condType)
		}
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

var healthConditionTypes = []string{
	redkeyv1beta1.ConditionHealthy,
	redkeyv1beta1.ConditionMembershipHealthy,
	redkeyv1beta1.ConditionSlotsCovered,
	redkeyv1beta1.ConditionSlotsBalanced,
	redkeyv1beta1.ConditionReplicasBalanced,
	redkeyv1beta1.ConditionReplicasLinked,
	redkeyv1beta1.ConditionClusterCheckPassing,
}

// waitForConditionStatus waits until the Redkey reports condType with the given status.
func waitForConditionStatus(
	ctx context.Context, key types.NamespacedName, condType string, status metav1.ConditionStatus,
) {
	By(fmt.Sprintf("waiting for condition %s=%s", condType, status))
	Eventually(func(g Gomega) {
		cluster := &redkeyv1beta1.Redkey{}
		g.Expect(k8sClient.Get(ctx, key, cluster)).To(Succeed())
		g.Expect(meta.IsStatusConditionPresentAndEqual(cluster.Status.Conditions, condType, status)).To(BeTrue())
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

var metricLabelPattern = regexp.MustCompile(`(\w+)="([^"]*)"`)

// operatorConditionMetrics scrapes the operator /metrics endpoint through the API server service
// proxy and returns the redkey_status_condition samples of one Redkey, keyed by
// "condition/status/reason".
func operatorConditionMetrics(ctx context.Context, g Gomega, clusterNs, clusterName string) map[string]float64 {
	clientset, _, err := framework.GetClientSet()
	g.Expect(err).NotTo(HaveOccurred())
	raw, err := clientset.CoreV1().Services(namespace).
		ProxyGet("http", metricsServiceName, "8080", "/metrics", nil).DoRaw(ctx)
	g.Expect(err).NotTo(HaveOccurred())

	series := map[string]float64{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if !strings.HasPrefix(line, "redkey_status_condition{") {
			continue
		}
		end := strings.LastIndex(line, "}")
		labels := map[string]string{}
		for _, m := range metricLabelPattern.FindAllStringSubmatch(line[:end], -1) {
			labels[m[1]] = m[2]
		}
		if labels["namespace"] != clusterNs || labels["name"] != clusterName {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(line[end+1:]), 64)
		g.Expect(err).NotTo(HaveOccurred())
		series[labels["condition"]+"/"+labels["status"]+"/"+labels["reason"]] = value
	}
	return series
}

var _ = Describe("Scale to Zero", Ordered, Label("scale-to-zero"), func() {
	var (
		suiteCtx  context.Context
		ctx       context.Context
		ns        *corev1.Namespace
		clusterNs string
	)

	framework.SetupSpecContexts(&suiteCtx, &ctx, 15*time.Minute)

	BeforeAll(func() {
		By("creating a test namespace")
		var err error
		ns, err = framework.CreateNamespace(suiteCtx, k8sClient, "e2e-scale-zero")
		Expect(err).NotTo(HaveOccurred())
		clusterNs = ns.Name
		_, _ = fmt.Fprintf(GinkgoWriter, "Using namespace: %s\n", clusterNs)
	})

	AfterAll(func() {
		By("cleaning up the test namespace")
		if ns != nil {
			_ = framework.DeleteNamespace(suiteCtx, k8sClient, ns)
		}
	})

	AfterEach(func() {
		framework.CollectDebugInfoOnFailure(k8sClient, clusterNs)
	})

	// --- Creation with 0 primaries: operator creates nothing (total no-op) ---

	Context("Creation with 0 primaries - ephemeral", func() {
		const clusterName = "create-zero-ephemeral"

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries and stays empty", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs)
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
			waitForScaledToZeroConditions(ctx, clusterName, clusterNs)
		})
	})

	Context("Creation with 0 primaries - ephemeral with replicas", func() {
		const clusterName = "create-zero-ephemeral-rep"

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries (replicas configured) and stays empty", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithReplicas(1)
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})
	})

	Context("Creation with 0 primaries - storage with deletePVC=true", func() {
		const clusterName = "create-zero-storage-del"

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries (storage mode, deletePVC=true) and stays empty", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})
	})

	Context("Creation with 0 primaries - storage with deletePVC=false", func() {
		const clusterName = "create-zero-storage-keep"

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries (storage mode, deletePVC=false) and stays empty", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 0
			// Override deletePVC to false
			cluster := opts.BuildRedkey()
			cluster.Spec.DeletePVC = new(false)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})
	})

	// --- Scale from 0 to >0: operator creates everything from scratch ---

	Context("Scale 0→3 - ephemeral", func() {
		const clusterName = "zero-to-three-ephemeral"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs)
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})

		It("scales up from 0 to 3 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})
	})

	Context("Scale 0→3 - ephemeral with replicas", func() {
		const clusterName = "zero-to-three-eph-rep"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries and configured replicas", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithReplicas(1)
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})

		It("scales up from 0 to 3 primaries with replicas", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			// 3 primaries + 3 replicas = 6 nodes
			waitForScaledCluster(ctx, clusterName, clusterNs, 6)
		})
	})

	Context("Scale 0→3 - storage with deletePVC=true", func() {
		const clusterName = "zero-to-three-stor-del"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries (storage, deletePVC=true)", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})

		It("scales up from 0 to 3 primaries with storage", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})
	})

	Context("Scale 0→3 - storage with deletePVC=false", func() {
		const clusterName = "zero-to-three-stor-keep"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries (storage, deletePVC=false)", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 0
			cluster := opts.BuildRedkey()
			cluster.Spec.DeletePVC = new(false)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})

		It("scales up from 0 to 3 primaries with storage (PVCs preserved)", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})
	})

	// --- Scale from >0 to 0: Robin deletes its objects, operator cleans up ---

	Context("Scale 3→0 - ephemeral", func() {
		const clusterName = "three-to-zero-ephemeral"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary ephemeral cluster", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs)
			opts.Primaries = 3

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})

		It("scales down to 0 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)
			waitForScaledToZeroConditions(ctx, clusterName, clusterNs)
		})
	})

	Context("Scale 3→0 - ephemeral with replicas", func() {
		const clusterName = "three-to-zero-eph-rep"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary/1-replica ephemeral cluster", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithReplicas(1)
			opts.Primaries = 3

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledCluster(ctx, clusterName, clusterNs, 6)
		})

		It("scales down to 0 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})
	})

	Context("Scale 3→0 - storage with deletePVC=true", func() {
		const clusterName = "three-to-zero-stor-del"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary cluster with persistent storage", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 3

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})

		It("scales down to 0 primaries and deletes PVCs", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)

			By("verifying PVCs are deleted")
			Eventually(func(g Gomega) {
				pvcs := &corev1.PersistentVolumeClaimList{}
				g.Expect(k8sClient.List(ctx, pvcs,
					client.InNamespace(clusterNs),
					client.MatchingLabels(framework.RedisPodLabels(clusterName)),
				)).To(Succeed())
				g.Expect(pvcs.Items).To(BeEmpty())
			}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		})
	})

	Context("Scale 3→0 - storage with deletePVC=false", func() {
		const clusterName = "three-to-zero-stor-keep"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary cluster with persistent storage (deletePVC=false)", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi")
			opts.Primaries = 3
			cluster := opts.BuildRedkey()
			cluster.Spec.DeletePVC = new(false)
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			waitForScaledCluster(ctx, clusterName, clusterNs, 3)
		})

		It("scales down to 0 primaries but preserves PVCs", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)

			By("verifying PVCs are preserved")
			pvcs := &corev1.PersistentVolumeClaimList{}
			Expect(k8sClient.List(ctx, pvcs,
				client.InNamespace(clusterNs),
				client.MatchingLabels(framework.RedisPodLabels(clusterName)),
			)).To(Succeed())
			Expect(pvcs.Items).NotTo(BeEmpty(), "PVCs should be preserved when deletePVC=false")
		})
	})

	Context("Scale 3→0 - replicas with storage", func() {
		const clusterName = "three-to-zero-rep-stor"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary/1-replica cluster with storage", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs).WithPVC("100Mi").WithReplicas(1)
			opts.Primaries = 3

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledCluster(ctx, clusterName, clusterNs, 6)
		})

		It("scales down to 0 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})
	})

	// --- Full cycle tests ---

	Context("Full cycle: 0→3→0", func() {
		const clusterName = "cycle-zero-three-zero"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a cluster with 0 primaries", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs)
			opts.Primaries = 0

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			waitForScaledToZero(ctx, clusterName, clusterNs)
		})

		It("scales up from 0 to 3 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			podNames := waitForScaledCluster(ctx, clusterName, clusterNs, 3)

			By("inserting keys to verify cluster is functional")
			Expect(framework.InsertKeys(clusterNs, podNames[0], 20)).To(Succeed())
		})

		It("scales back down from 3 to 0 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)
			waitForScaledToZeroConditions(ctx, clusterName, clusterNs)

			By("verifying the operator exports the scale-to-zero conditions")
			Eventually(func(g Gomega) {
				series := operatorConditionMetrics(ctx, g, clusterNs, clusterName)
				g.Expect(series).To(HaveKeyWithValue("Ready/true/ScaledToZero", 1.0))
				g.Expect(series).To(HaveKeyWithValue("Healthy/unknown/ScaledToZero", 1.0))
				g.Expect(series).To(HaveKeyWithValue("Healthy/false/ScaledToZero", 0.0))
			}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		})

		It("removes the condition series once the Redkey is deleted", func() {
			Expect(framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(operatorConditionMetrics(ctx, g, clusterNs, clusterName)).To(BeEmpty())
			}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
		})
	})

	Context("Full cycle: 3→0→3", func() {
		const clusterName = "cycle-three-zero-three"
		key := func() types.NamespacedName {
			return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
		}

		AfterAll(func() {
			_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
		})

		It("creates a 3-primary cluster", func() {
			opts := framework.DefaultClusterOptions(clusterName, clusterNs)
			opts.Primaries = 3

			_, err := framework.CreateRedkey(ctx, k8sClient, opts)
			Expect(err).NotTo(HaveOccurred())

			podNames := waitForScaledCluster(ctx, clusterName, clusterNs, 3)

			By("inserting keys")
			Expect(framework.InsertKeys(clusterNs, podNames[0], 30)).To(Succeed())

			// A real positive health observation from Robin, which the shutdown must replace.
			waitForConditionStatus(ctx, key(), redkeyv1beta1.ConditionHealthy, metav1.ConditionTrue)
		})

		It("scales down from 3 to 0 primaries", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 0
			})

			waitForScaledToZero(ctx, clusterName, clusterNs)
			waitForScaledToZeroConditions(ctx, clusterName, clusterNs)
		})

		It("scales back up from 0 to 3 primaries (fresh cluster)", func() {
			updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
				c.Spec.Primaries = 3
			})

			podNames := waitForScaledCluster(ctx, clusterName, clusterNs, 3)

			By("verifying normal reconciliation replaced the scale-to-zero conditions")
			cluster := &redkeyv1beta1.Redkey{}
			Expect(k8sClient.Get(ctx, key(), cluster)).To(Succeed())
			ready := meta.FindStatusCondition(cluster.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal("StatusAggregated"))
			waitForConditionStatus(ctx, key(), redkeyv1beta1.ConditionHealthy, metav1.ConditionTrue)

			By("verifying cluster is functional after re-creation")
			Expect(framework.InsertKeys(clusterNs, podNames[0], 10)).To(Succeed())
			size, err := framework.GetDBSize(clusterNs, podNames)
			Expect(err).NotTo(HaveOccurred())
			// Data from before scale-to-zero is gone (ephemeral) — only new 10 keys
			Expect(size).To(Equal(10))
		})
	})

	// --- Full cycle N→0→N on persistent clusters ---
	//
	// With deletePVC=false the cluster is restored from the PVCs retained at zero: every pod
	// remounts its volume and Redis reloads the persisted nodes.conf and dataset, so the restored
	// cluster must come back healthy with all its data. With deletePVC=true the PVCs are deleted at
	// zero and the cluster comes back empty.
	storageZeroCycleContext := func(
		description, clusterName string, replicasPerPrimary int32, deletePVC bool, keyCount int,
	) {
		Context(description, func() {
			totalNodes := 3 * (1 + int(replicasPerPrimary))
			key := func() types.NamespacedName {
				return types.NamespacedName{Name: clusterName, Namespace: clusterNs}
			}
			listPVCs := func() []corev1.PersistentVolumeClaim {
				pvcs := &corev1.PersistentVolumeClaimList{}
				Expect(k8sClient.List(ctx, pvcs,
					client.InNamespace(clusterNs),
					client.MatchingLabels(framework.RedisPodLabels(clusterName)),
				)).To(Succeed())
				return pvcs.Items
			}

			AfterAll(func() {
				_ = framework.DeleteRedkey(ctx, k8sClient, clusterName, clusterNs)
			})

			It("creates a 3-primary storage cluster and inserts data", func() {
				opts := framework.DefaultClusterOptions(clusterName, clusterNs).
					WithPVC("100Mi").WithReplicas(replicasPerPrimary).WithDeletePVC(deletePVC).WithPersistence()
				opts.Primaries = 3
				_, err := framework.CreateRedkey(ctx, k8sClient, opts)
				Expect(err).NotTo(HaveOccurred())

				podNames := waitForScaledCluster(ctx, clusterName, clusterNs, totalNodes)
				Expect(framework.InsertKeys(clusterNs, podNames[0], keyCount)).To(Succeed())
			})

			It("scales down to 0 primaries", func() {
				updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
					c.Spec.Primaries = 0
				})
				waitForScaledToZero(ctx, clusterName, clusterNs)

				if deletePVC {
					By("waiting for the PVCs to be deleted")
					Eventually(listPVCs, framework.HealthTimeout, framework.DefaultPollInterval).Should(BeEmpty())
				} else {
					By("verifying every ordinal's PVC is retained")
					Expect(listPVCs()).To(HaveLen(totalNodes))
				}
			})

			It("scales back up to 3 primaries", func() {
				updateClusterTopology(ctx, key(), func(c *redkeyv1beta1.Redkey) {
					c.Spec.Primaries = 3
					c.Spec.ReplicasPerPrimary = replicasPerPrimary
				})
				podNames := waitForScaledCluster(ctx, clusterName, clusterNs, totalNodes)

				size, err := framework.GetDBSize(clusterNs, podNames)
				Expect(err).NotTo(HaveOccurred())
				if deletePVC {
					Expect(size).To(Equal(0), "PVCs were deleted at zero: the cluster must come back empty")
				} else {
					Expect(size).To(BeNumerically(">=", keyCount), "the cluster must be restored with its persisted data")
				}

				By("verifying the cluster accepts writes")
				Expect(framework.InsertKeys(clusterNs, podNames[0], 10)).To(Succeed())
			})
		})
	}

	storageZeroCycleContext("Full cycle: 3→0→3 - storage with deletePVC=false (data restored)",
		"cycle-zero-stor-keep", 0, false, 40)

	storageZeroCycleContext("Full cycle: 3/1→0→3/1 - storage with deletePVC=false (data restored)",
		"cycle-zero-stor-keep-rep", 1, false, 40)

	storageZeroCycleContext("Full cycle: 3→0→3 - storage with deletePVC=true (fresh cluster)",
		"cycle-zero-stor-delete", 0, true, 40)
})
