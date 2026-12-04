// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	"github.com/inditextech/redkey-operator/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The Rolling N+1 upgrade picks the victim, its replicas and the destination by StatefulSet
// ordinal: primaries at 0..P-1 and the replicas of primary p at P+p*R+r. A failover (node drain,
// eviction, a preStop failover hook...) promotes the replica, and nothing restores that layout
// afterwards. These specs swap the roles of the shard of ordinal 0 with a coordinated
// CLUSTER FAILOVER, as a planned failover would, and then require the upgrade to keep every key.
// The last variants disrupt a shard the upgrade has not processed yet and one it has already
// upgraded, during the upgrade. Deleting a primary pod before its turn, as a node drain would,
// recreates it with the new template, so the upgrade does not recycle it. On the ephemeral cluster
// both disruptions delete the primary pod (it rejoins as an empty primary with a new node ID after
// its replica took over); on the persistent one the first deletes the pod (it may keep its role)
// and the second is a coordinated CLUSTER FAILOVER (the old primary rejoins as a replica).
// In every variant the upgrade must keep every key and finish with the primaries back on
// ordinals 0..P-1.
// See https://github.com/InditexTech/redkey-robin/issues/92.
//
// Each variant has its own ordered container, so a failure does not skip the other variants or
// the rest of the upgrade suite.

var _ = Describe("Rolling N+1 upgrade after a failover swapped the roles (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		swappedRolesUpgradeSpecs("upgrade-swapped-ephemeral", false)
	})

var _ = Describe("Rolling N+1 upgrade after a failover swapped the roles (persistent, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		swappedRolesUpgradeSpecs("upgrade-swapped-persistent", true)
	})

var _ = Describe("Rolling N+1 upgrade with a pod deletion and a failover during the upgrade "+
	"(persistent, with replicas)", Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
	midUpgradeFailoverSpecs("upgrade-midfailover-persistent", true)
})

var _ = Describe("Rolling N+1 upgrade with primary pods deleted during the upgrade (ephemeral, with replicas)",
	Ordered, Label("upgrade", "upgrade-swapped-roles"), func() {
		midUpgradeFailoverSpecs("upgrade-midfailover-ephemeral", false)
	})

// expectRedisRoles asserts that each pod reports the given role ("master" or "slave").
func expectRedisRoles(g Gomega, namespace string, roles map[string]string) {
	for pod, want := range roles {
		out, _, err := framework.ExecInPod(namespace, pod, "redis-cli role")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])).To(Equal(want), "role of %s", pod)
	}
}

// myselfNode returns the node's own entry of its CLUSTER NODES.
func myselfNode(g Gomega, namespace, podName string) framework.ClusterNode {
	nodes, err := framework.GetClusterNodes(namespace, podName)
	g.Expect(err).NotTo(HaveOccurred())
	for _, n := range nodes {
		if strings.Contains(n.Flags, "myself") {
			return n
		}
	}
	g.Expect(nodes).To(ContainElement(HaveField("Flags", ContainSubstring("myself"))),
		"CLUSTER NODES of %s has no myself entry", podName)
	return framework.ClusterNode{}
}

// expectCanonicalLayout asserts the ordinal layout the Rolling N+1 upgrade relies on: ordinals
// 0..P-1 are primaries serving slots and ordinal P+p*R+r replicates ordinal p.
func expectCanonicalLayout(g Gomega, namespace, clusterName string, primaries, replicasPerPrimary int) {
	pod := func(o int) string { return fmt.Sprintf("%s-%d", clusterName, o) }
	for p := range primaries {
		primary := myselfNode(g, namespace, pod(p))
		g.Expect(primary.IsReplica()).To(BeFalse(), "%s should be a primary", pod(p))
		g.Expect(primary.Slots).NotTo(BeEmpty(), "%s should serve slots", pod(p))
		for r := range replicasPerPrimary {
			o := primaries + p*replicasPerPrimary + r
			replica := myselfNode(g, namespace, pod(o))
			g.Expect(replica.IsReplica()).To(BeTrue(), "%s should be a replica", pod(o))
			g.Expect(replica.MasterID).To(Equal(primary.ID), "%s should replicate %s", pod(o), pod(p))
		}
	}
}

// createReplicatedCluster creates a 3x1 cluster, optionally persistent, and inserts keyCount keys.
func createReplicatedCluster(ctx context.Context, clusterName, namespace string, persistent bool, keyCount int) {
	opts := framework.DefaultClusterOptions(clusterName, namespace)
	if persistent {
		opts = opts.WithPVC("100Mi").WithPersistence()
	}
	opts.Primaries = 3
	opts.ReplicasPerPrimary = 1
	opts.PurgeKeysOnRebalance = new(false)

	_, err := framework.CreateRedkey(ctx, k8sClient, opts)
	Expect(err).NotTo(HaveOccurred())
	waitForScaledCluster(ctx, clusterName, namespace, 6)

	By("inserting keys that must survive the upgrade")
	Expect(framework.InsertKeys(namespace, clusterName+"-0", keyCount)).To(Succeed())
	Expect(countPrimaryKeys(ctx, clusterName, namespace)).To(BeNumerically(">=", keyCount))
}

// triggerImageUpgrade changes the Redis image and waits for the operator to create the new config.
func triggerImageUpgrade(ctx context.Context, key types.NamespacedName) {
	newImage := getRedisUpgradeImage()
	prevMaxSeq := maxConfigSequence(ctx, key.Name, key.Namespace)

	By(fmt.Sprintf("updating cluster image to %s", newImage))
	updateClusterTopology(ctx, key, func(c *redkeyv1beta1.Redkey) {
		c.Spec.Image = newImage
	})
	Eventually(func() int { return maxConfigSequence(ctx, key.Name, key.Namespace) },
		30*time.Second, time.Second).Should(BeNumerically(">", prevMaxSeq),
		"a new config should be created after the image update")
}

// waitForUpgradeStep waits until the active config is upgrading and match accepts its substatus
// and partition.
func waitForUpgradeStep(
	ctx context.Context, clusterName, namespace string, match func(substatus string, partition int) bool,
) {
	Eventually(func(g Gomega) {
		configs, err := framework.ListConfigs(ctx, k8sClient, clusterName, namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(configs).NotTo(BeEmpty())
		active := configs[len(configs)-1].Status
		g.Expect(active.Status).To(Equal(redkeyv1beta1.ClusterStatusUpgrading))
		g.Expect(match(active.Substatus.Status, active.Substatus.UpgradingPartition)).To(BeTrue(),
			"substatus %q, partition %d", active.Substatus.Status, active.Substatus.UpgradingPartition)
	}, framework.UpgradeTimeout, time.Second).Should(Succeed())
}

// failoverReplica runs a coordinated CLUSTER FAILOVER on a replica, as a planned failover would,
// and waits until it is a primary.
func failoverReplica(namespace, podName string) {
	By(fmt.Sprintf("running CLUSTER FAILOVER on %s", podName))
	Eventually(func(g Gomega) {
		out, _, err := framework.ExecInPod(namespace, podName, "redis-cli cluster failover")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
	Eventually(func(g Gomega) { expectRedisRoles(g, namespace, map[string]string{podName: "master"}) },
		30*time.Second, time.Second).Should(Succeed())
}

// countPrimaryKeys returns the keys held by the primaries among all current Redis pods, including
// the extra pods of an upgrade that has not finished.
func countPrimaryKeys(ctx context.Context, clusterName, namespace string) int {
	var dbSize int
	Eventually(func() error {
		podNames, err := framework.GetRedisPodNames(ctx, k8sClient, clusterName, namespace, 0)
		if err != nil {
			return err
		}
		dbSize, err = framework.GetDBSize(namespace, podNames)
		return err
	}, 2*time.Minute, framework.DefaultPollInterval).Should(Succeed())
	return dbSize
}

// maxConfigSequence returns the highest RedkeyConfig sequence of the cluster.
func maxConfigSequence(ctx context.Context, clusterName, namespace string) int {
	configs, err := framework.ListConfigs(ctx, k8sClient, clusterName, namespace)
	Expect(err).NotTo(HaveOccurred())
	maxSeq := 0
	for i := range configs {
		maxSeq = max(maxSeq, configs[i].Spec.Sequence)
	}
	return maxSeq
}

// upgradeSpecContext holds the namespace and contexts shared by the specs of an Ordered container.
type upgradeSpecContext struct {
	suiteCtx  context.Context
	ctx       context.Context
	ns        *corev1.Namespace
	clusterNs string
}

// setupUpgradeSpecContext registers the namespace lifecycle of an Ordered container.
func setupUpgradeSpecContext(clusterName string) *upgradeSpecContext {
	sc := &upgradeSpecContext{}
	framework.SetupSpecContexts(&sc.suiteCtx, &sc.ctx, 30*time.Minute)

	BeforeAll(func() {
		var err error
		sc.ns, err = framework.CreateNamespace(sc.suiteCtx, k8sClient, "e2e-upgrade-swapped")
		Expect(err).NotTo(HaveOccurred())
		sc.clusterNs = sc.ns.Name
	})

	AfterAll(func() {
		if sc.ns != nil {
			_ = framework.DeleteRedkey(sc.suiteCtx, k8sClient, clusterName, sc.clusterNs)
			_ = framework.DeleteNamespace(sc.suiteCtx, k8sClient, sc.ns)
		}
	})

	AfterEach(func() {
		framework.CollectDebugInfoOnFailure(k8sClient, sc.clusterNs)
	})
	return sc
}

// expectUpgradeKeepsDataAndLayout waits for the upgrade to finish and checks that no key was lost
// and that the primaries are back on ordinals 0..P-1.
func expectUpgradeKeepsDataAndLayout(ctx context.Context, clusterName, namespace string, keyCount int) {
	By("waiting for the rolling upgrade to finish")
	_, upgradeErr := framework.WaitForActiveConfigApplied(ctx, k8sClient, clusterName, namespace,
		framework.UpgradeTimeout)

	// Count the keys even if the upgrade did not finish, so a stalled upgrade still reports
	// whether data was lost.
	dbSize := countPrimaryKeys(ctx, clusterName, namespace)
	_, _ = fmt.Fprintf(GinkgoWriter, "Keys after rolling upgrade (%s): %d of %d, upgrade error: %v\n",
		clusterName, dbSize, keyCount, upgradeErr)
	Expect(dbSize).To(BeNumerically(">=", keyCount),
		"Rolling N+1 upgrade must preserve all data after a failover swapped the roles")
	Expect(upgradeErr).NotTo(HaveOccurred(), "the rolling upgrade did not finish")
	waitForScaledCluster(ctx, clusterName, namespace, 6)

	By("verifying the primaries are back on ordinals 0..P-1")
	Eventually(func(g Gomega) { expectCanonicalLayout(g, namespace, clusterName, 3, 1) },
		framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// swappedRolesUpgradeSpecs registers the specs of one variant inside an Ordered container.
func swappedRolesUpgradeSpecs(clusterName string, persistent bool) {
	const keyCount = 60
	ordinal0 := clusterName + "-0"
	replicaOfOrdinal0 := clusterName + "-3" // P + 0*R + 0
	swapped := map[string]string{replicaOfOrdinal0: "master", ordinal0: "slave"}

	sc := setupUpgradeSpecContext(clusterName)

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, persistent, keyCount)
	})

	It("swaps the roles of the shard of ordinal 0 with a coordinated failover", func() {
		By(fmt.Sprintf("verifying the ordinal layout: %s replicates %s", replicaOfOrdinal0, ordinal0))
		Eventually(func(g Gomega) { expectCanonicalLayout(g, sc.clusterNs, clusterName, 3, 1) },
			framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

		failoverReplica(sc.clusterNs, replicaOfOrdinal0)
		Eventually(func(g Gomega) { expectRedisRoles(g, sc.clusterNs, swapped) },
			framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

		By("waiting for the Redkey to report Healthy with the swapped roles")
		Eventually(func(g Gomega) {
			rk := &redkeyv1beta1.Redkey{}
			g.Expect(k8sClient.Get(sc.ctx, types.NamespacedName{Name: clusterName, Namespace: sc.clusterNs}, rk)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(rk.Status.Conditions, redkeyv1beta1.ConditionHealthy)).To(BeTrue())
		}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())

		By("verifying the roles stay swapped over several Robin reconcile cycles")
		Consistently(func(g Gomega) { expectRedisRoles(g, sc.clusterNs, swapped) },
			30*time.Second, 5*time.Second).Should(Succeed())
	})

	It("upgrades the Redis image preserving all data and restoring the layout", func() {
		triggerImageUpgrade(sc.ctx, types.NamespacedName{Name: clusterName, Namespace: sc.clusterNs})
		expectUpgradeKeepsDataAndLayout(sc.ctx, clusterName, sc.clusterNs, keyCount)
	})
}

// deletePrimaryPod deletes a primary pod, as a node drain would, and waits until its replica took
// over the shard.
func deletePrimaryPod(ctx context.Context, namespace, podName, replicaPod string) {
	By(fmt.Sprintf("deleting the primary pod %s", podName))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace}}
	Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
	Eventually(func(g Gomega) { expectRedisRoles(g, namespace, map[string]string{replicaPod: "master"}) },
		framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// recreatePod deletes a pod, as a node drain would, and waits until the StatefulSet recreated it and
// it is Ready. It does not wait for a failover: a persistent pod that comes back before
// cluster-node-timeout keeps its role.
func recreatePod(ctx context.Context, namespace, podName string) {
	By(fmt.Sprintf("deleting the pod %s", podName))
	key := types.NamespacedName{Name: podName, Namespace: namespace}
	old := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, key, old)).To(Succeed())
	Expect(k8sClient.Delete(ctx, old)).To(Succeed())
	Eventually(func(g Gomega) {
		pod := &corev1.Pod{}
		g.Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		g.Expect(pod.UID).NotTo(Equal(old.UID), "%s not recreated yet", podName)
		ready := false
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		g.Expect(ready).To(BeTrue(), "%s not Ready yet", podName)
	}, framework.HealthTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// midUpgradeFailoverSpecs registers the specs of a variant that disrupts shards during the upgrade,
// on a 3x1 cluster. The upgrade processes partitions 2, 1 and 0 in that order:
//   - while it works on partition 2 or 1, pod 0 (not processed yet) is deleted, so it comes back
//     with the new template and is not recycled. On the ephemeral cluster ordinal 3 takes over
//     shard 0, so ordinal 0 must get it back before its own reshard;
//   - once it works on partition 0, ordinal 5 (the replica of the already upgraded ordinal 2,
//     which by then serves the slots of partition 1) takes over, so ordinal 2 must get them back
//     before the final replica rebalance.
func midUpgradeFailoverSpecs(clusterName string, persistent bool) {
	const keyCount = 60
	isMigrating := func(substatus string) bool {
		return substatus == redkeyv1beta1.SubstatusUpgradeResharding ||
			substatus == redkeyv1beta1.SubstatusUpgradeRollingUpdate
	}

	sc := setupUpgradeSpecContext(clusterName)

	disruptShard0 := func() {
		if persistent {
			recreatePod(sc.ctx, sc.clusterNs, clusterName+"-0")
		} else {
			deletePrimaryPod(sc.ctx, sc.clusterNs, clusterName+"-0", clusterName+"-3")
		}
	}
	disruptShard2 := func() {
		if persistent {
			failoverReplica(sc.clusterNs, clusterName+"-5")
		} else {
			deletePrimaryPod(sc.ctx, sc.clusterNs, clusterName+"-2", clusterName+"-5")
		}
	}

	It("creates the cluster and inserts data", func() {
		createReplicatedCluster(sc.ctx, clusterName, sc.clusterNs, persistent, keyCount)
	})

	It("upgrades the Redis image with disruptions during the upgrade, preserving all data", func() {
		triggerImageUpgrade(sc.ctx, types.NamespacedName{Name: clusterName, Namespace: sc.clusterNs})

		By("disrupting the shard of ordinal 0 before the upgrade reaches it")
		waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(substatus string, partition int) bool {
			return isMigrating(substatus) && partition >= 1
		})
		disruptShard0()

		By("disrupting the shard of ordinal 2 after the upgrade processed it")
		waitForUpgradeStep(sc.ctx, clusterName, sc.clusterNs, func(substatus string, partition int) bool {
			return isMigrating(substatus) && partition == 0
		})
		disruptShard2()

		expectUpgradeKeepsDataAndLayout(sc.ctx, clusterName, sc.clusterNs, keyCount)
	})
}
